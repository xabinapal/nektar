package controller

import (
	"context"
	"fmt"
	"reflect"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	"github.com/dvzrio/nektar/internal/allocator"
	"github.com/dvzrio/nektar/internal/awsclient"
)

const peersPerAttachment = 4

// Each pass changes at most one external resource. Re-read all ownership
// records directly from the API server after each change or leader switch.
func (r *reconciler) sync(ctx context.Context, g *api.NektarGateway) error {
	var leases api.NektarAddressLeaseList
	if err := r.reader.List(ctx, &leases); err != nil {
		return err
	}
	owned := make(map[types.UID]*api.NektarAddressLease)
	occupied := make(map[types.UID]bool)
	for i := range leases.Items {
		l := &leases.Items[i]
		if l.Spec.GatewayRef == gatewayRef(g) {
			if owned[l.Spec.NodeRef.UID] != nil {
				return awsclient.ErrConflict
			}
			owned[l.Spec.NodeRef.UID] = l
			g.Status.LastAssignmentGeneration = max(g.Status.LastAssignmentGeneration, l.Spec.AssignmentGeneration)
		} else {
			occupied[l.Spec.NodeRef.UID] = true
		}
	}
	deleting := g.DeletionTimestamp != nil
	if deleting && len(owned) == 0 && len(g.Status.Attachments) == 0 {
		return nil
	}
	inv, err := r.cloud.Inspect(ctx, g)
	if err != nil {
		return err
	}
	found, err := r.cloud.Attachments(inv, g)
	if err != nil {
		return err
	}
	// Recover any ambiguous create before planning further changes.
	counts := make(map[string]int)
	for i, ref := range g.Status.Attachments {
		a := found[ref.Token]
		if ref.ID == "" {
			if a == nil {
				return errUncertain
			}
			g.Status.Attachments[i].ID = aws.ToString(a.TransitGatewayAttachmentId)
			return errPending
		}
		counts[ref.ID] = 0
	}
	for _, l := range owned {
		id := l.Spec.ConnectAttachmentID
		if _, ok := counts[id]; !ok || l.Spec.Scope != inv.Scope {
			return awsclient.ErrConflict
		}
		counts[id]++
	}
	// Finish a committed retirement even if demand has already returned.
	for i, ref := range g.Status.Attachments {
		if ref.Retiring {
			if counts[ref.ID] != 0 {
				return awsclient.ErrConflict
			}
			return r.removeAttachment(ctx, g, inv, found, i)
		}
	}

	if !deleting {
		if err := r.routing(ctx, g, found); err != nil {
			return err
		}
	}

	// A rollback can select a node whose host or peer is already disappearing.
	// Finish that generation before allocating a new one.
	for _, l := range owned {
		if l.Status.Draining {
			return r.removeLease(ctx, g, inv, l)
		}
	}

	var nodes []*corev1.Node
	if !deleting {
		if inv.ASN == int64(g.Spec.BGP.LocalASN) {
			return fmt.Errorf("eBGP requires different ASNs")
		}
		var list corev1.NodeList
		if err := r.reader.List(ctx, &list, r.agentNodes); err != nil {
			return err
		}
		services, err := r.services(ctx, g)
		if err != nil {
			return err
		}
		nodes, err = selectNodes(g, list.Items, owned, occupied, services)
		if err != nil {
			return err
		}
		addresses := make([]string, len(nodes))
		for i, n := range nodes {
			addresses[i] = internalIP(n)
		}
		if err := inv.CheckRoutes(g.Spec, addresses); err != nil {
			return fmt.Errorf("%w: %w", errRoutes, err)
		}
		if err := r.cloud.VerifyNodes(ctx, inv, addresses); err != nil {
			return err
		}
	}
	// Only explicit changes in intent (or Gateway deletion) retire a node.
	// Keep the Agent label until its host removal has been acknowledged.
	for i := range leases.Items {
		l := &leases.Items[i]
		if l.Spec.GatewayRef == gatewayRef(g) && !slices.ContainsFunc(nodes, func(n *corev1.Node) bool { return n.UID == l.Spec.NodeRef.UID }) {
			return r.removeLease(ctx, g, inv, l)
		}
	}
	if deleting {
		return r.removeAttachment(ctx, g, inv, found, 0)
	}

	next, err := nextLease(g, nodes, owned, leases.Items, inv)
	if err != nil {
		return err
	}
	// Balance new peers without migrating established tunnels. Check both
	// reserved and observed capacity, including peers we do not own.
	free, least, target := 0, peersPerAttachment, ""
	for i, ref := range g.Status.Attachments {
		a := found[ref.Token]
		if counts[ref.ID] == 0 && (next == nil || (a != nil && (a.State == "deleting" || a.State == "deleted"))) {
			return r.removeAttachment(ctx, g, inv, found, i)
		}
		if a == nil {
			return errUncertain
		}
		if a.State == "pending" {
			return errPending
		}
		if a.State != "available" {
			return fmt.Errorf("attachment is %s", a.State)
		}
		used := max(counts[ref.ID], inv.Count(ref.ID))
		free += max(0, peersPerAttachment-used)
		if used < least {
			least, target = used, ref.ID
		}
	}
	if free < len(nodes)-len(owned) {
		return r.addAttachment(ctx, g)
	}
	for _, n := range nodes {
		if l := owned[n.UID]; l != nil {
			if l.DeletionTimestamp != nil || !controllerutil.ContainsFinalizer(l, finalizer) {
				return awsclient.ErrConflict
			}
			if err := r.peer(ctx, g, inv, l, n); err != nil {
				return err
			}
		}
	}
	if next == nil {
		return nil
	}
	next.Spec.ConnectAttachmentID = target
	controllerutil.AddFinalizer(next, finalizer)
	if err := r.Create(ctx, next); err != nil {
		return err
	}
	g.Status.LastAssignmentGeneration = next.Spec.AssignmentGeneration
	return errPending
}

// Check the whole pool before creating a billable attachment. Commit only
// the next reservation so concurrent Gateways race on the Kubernetes name.
func nextLease(g *api.NektarGateway, nodes []*corev1.Node, owned map[types.UID]*api.NektarAddressLease, leases []api.NektarAddressLease, inv *awsclient.Inventory) (*api.NektarAddressLease, error) {
	if len(nodes) == len(owned) {
		return nil, nil
	}
	blocks, err := inv.Networks()
	if err != nil {
		return nil, err
	}
	var next *api.NektarAddressLease
	for _, n := range nodes {
		if owned[n.UID] != nil {
			continue
		}
		l, err := allocator.Next(inv.Cluster, g.Spec.AWS.InsidePool, api.AddressLeaseSpec{
			Scope: inv.Scope, GatewayRef: gatewayRef(g), NodeRef: api.NodeReference{Name: n.Name, UID: n.UID},
			AssignmentGeneration: g.Status.LastAssignmentGeneration + 1, LocalASN: g.Spec.BGP.LocalASN,
			ApplianceOuterAddress: internalIP(n),
		}, leases, blocks)
		if err != nil {
			return nil, err
		}
		if next == nil {
			next = l
		}
		blocks = append(blocks, l.Spec.InsideCIDR)
	}
	return next, nil
}

func (r *reconciler) addAttachment(ctx context.Context, g *api.NektarGateway) error {
	token := string(uuid.NewUUID())
	i := len(g.Status.Attachments)
	g.Status.Attachments = append(g.Status.Attachments, api.AttachmentStatus{Token: token})
	if err := r.Status().Update(ctx, g); err != nil {
		// The error status writer must not persist intent for an unsent call.
		g.Status.Attachments = g.Status.Attachments[:i]
		return err
	}
	id, err := r.cloud.CreateAttachment(ctx, g, token)
	if awsclient.Rejected(err) {
		g.Status.Attachments = g.Status.Attachments[:i]
	} else {
		g.Status.Attachments[i].ID = id
	}
	if save := r.Status().Update(ctx, g); save != nil {
		return save
	}
	if err != nil {
		return err
	}
	return errPending
}

func (r *reconciler) peer(ctx context.Context, g *api.NektarGateway, inv *awsclient.Inventory, l *api.NektarAddressLease, n *corev1.Node) error {
	p, err := r.cloud.Peer(inv, g, l)
	if err != nil {
		return err
	}
	if p == nil {
		if l.Status.Creating || l.Status.ConnectPeerID != "" {
			return errUncertain
		}
		// A different cluster may have won the race after we reserved
		// the subnet. Only abandon an unbound, unambiguous reservation.
		blocks, err := inv.Networks()
		if err != nil {
			return err
		}
		if slices.Contains(blocks, l.Spec.InsideCIDR) {
			return r.removeLease(ctx, g, inv, l)
		}
		if inv.Count(l.Spec.ConnectAttachmentID) >= peersPerAttachment {
			return errCapacity
		}
		l.Status.Creating = true
		if err := r.Status().Update(ctx, l); err != nil {
			return err
		}
		id, err := r.cloud.CreatePeer(ctx, g, l)
		// A returned ID can still be invisible. Clear Creating on discovery.
		l.Status.Creating = !awsclient.Rejected(err)
		l.Status.ConnectPeerID = id
		if save := r.Status().Update(ctx, l); save != nil {
			return save
		}
		if err != nil {
			return err
		}
		return errPending
	}
	if l.Status.TransitGatewayOuterAddress == "" {
		l.Status = api.AddressLeaseStatus{ConnectPeerID: aws.ToString(p.TransitGatewayConnectPeerId), TransitGatewayOuterAddress: aws.ToString(p.ConnectPeerConfiguration.TransitGatewayAddress)}
		if err := r.Status().Update(ctx, l); err != nil {
			return err
		}
		return errPending
	}
	if p.State != "available" {
		if p.State == "pending" {
			return errPending
		}
		return fmt.Errorf("peer is %s", p.State)
	}
	spec, err := awsclient.Assignment(g, n, *p, l.Spec.AssignmentGeneration)
	if err != nil {
		return err
	}
	var t api.NektarTunnel
	key := client.ObjectKey{Name: tunnelName(l)}
	err = r.reader.Get(ctx, key, &t)
	if apierrors.IsNotFound(err) {
		t.Name = key.Name
		t.Spec = spec
		controllerutil.AddFinalizer(&t, finalizer)
		if err := r.Create(ctx, &t); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if !t.DeletionTimestamp.IsZero() {
		spec.DesiredState = t.Spec.DesiredState
	}
	if !reflect.DeepEqual(t.Spec, spec) || !controllerutil.ContainsFinalizer(&t, finalizer) {
		return awsclient.ErrConflict
	}
	if !t.DeletionTimestamp.IsZero() {
		// The Gateway can disappear before this assignment is recreated.
		return r.removeHost(ctx, l)
	}
	g.Status.Assigned++
	if current(&t, "HostObserved") {
		g.Status.Observed++
	}
	return nil
}
