package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	"github.com/dvzrio/nektar/internal/allocator"
	"github.com/dvzrio/nektar/internal/aws/tgwconnect"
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
	for i := range leases.Items {
		l := &leases.Items[i]
		if l.Spec.GatewayRef == gatewayRef(g) {
			if owned[l.Spec.NodeRef.UID] != nil {
				return tgwconnect.ErrConflict
			}
			owned[l.Spec.NodeRef.UID] = l
			g.Status.LastAssignmentGeneration = max(g.Status.LastAssignmentGeneration, l.Spec.AssignmentGeneration)
		}
	}
	deleting := g.DeletionTimestamp != nil
	if deleting && len(owned) == 0 && len(g.Status.Attachments) == 0 {
		return nil
	}
	// Withdraw revoked permissions even if inventory, placement or expansion
	// later fails. This pass never admits a new Service or a new path.
	var list corev1.NodeList
	var services []service
	if !deleting {
		if err := r.reader.List(ctx, &list, r.agentNodes); err != nil {
			return err
		}
		if err := r.observeHosts(ctx, g, list.Items, owned); err != nil {
			return err
		}
		var err error
		services, err = r.services(ctx, g)
		if errors.Is(err, errServiceSelector) {
			// A persisted invalid selector grants no publication. A list
			// failure below says nothing about the previous selection.
			if revoke := r.restrict(ctx, g, list.Items, owned, nil); revoke != nil {
				return revoke
			}
		}
		if err != nil {
			return err
		}
	}
	if err := r.restrict(ctx, g, list.Items, owned, services); err != nil {
		return err
	}

	// A watch can wake the controller before its scheduled retry. Still
	// process local revocations, but never let that wakeup bypass EC2 backoff.
	if r.backoff.IsInBackOffSinceUpdate(string(g.UID), time.Now()) {
		return errThrottled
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
			g.Status.Attachments[i].ID = a.ID
			return errPending
		}
		counts[ref.ID] = 0
	}
	for _, l := range owned {
		id := l.Spec.ConnectAttachmentID
		if _, ok := counts[id]; !ok || l.Spec.Scope != inv.Scope {
			return tgwconnect.ErrConflict
		}
		counts[id]++
	}
	// Finish a committed retirement even if demand has already returned.
	for i, ref := range g.Status.Attachments {
		if ref.Retiring {
			if counts[ref.ID] != 0 {
				return tgwconnect.ErrConflict
			}
			return r.removeAttachment(ctx, g, inv, found, i)
		}
	}

	if !deleting {
		if err := r.routing(ctx, g, found, owned); err != nil {
			return err
		}
	}

	var changed *api.NektarAddressLease
	var address string
	for i := range list.Items {
		n := &list.Items[i]
		l := owned[n.UID]
		if l != nil && l.Status.UnavailableSince != nil && time.Since(l.Status.UnavailableSince.Time) >= replacementGrace &&
			readyNode(n) && internalIP(n) != l.Spec.ApplianceOuterAddress {
			changed, address = l, internalIP(n)
			break
		}
	}

	if deleting {
		for _, l := range owned {
			return r.removeLease(ctx, g, inv, l)
		}
		return r.removeAttachment(ctx, g, inv, found, 0)
	}
	// Keep a committed drain moving, even after rollback. While blocked,
	// refresh only verified survivors. Never reuse the retiring node.
	var drain error
	for id, l := range owned {
		if l.Status.Draining {
			drain = r.removeLease(ctx, g, inv, l)
			delete(owned, id)
			list.Items = slices.DeleteFunc(list.Items, func(n corev1.Node) bool { return n.UID == id })
			break
		}
	}
	if drain == nil {
		for _, l := range owned {
			if lost, err := r.lostNode(ctx, l); err != nil {
				return err
			} else if lost {
				return r.removeLease(ctx, g, inv, l)
			}
		}
	}
	waiting := availableNodes(&list, owned)
	if inv.ASN == int64(g.Spec.BGP.LocalASN) {
		return fmt.Errorf("eBGP requires different ASNs")
	}
	occupied := occupiedNodes(list.Items, leases.Items, gatewayRef(g), inv.Scope)
	nodes, blocked := selectNodes(g, list.Items, owned, occupied, services)
	if waiting {
		blocked = errUnavailable
	}
	if drain != nil {
		blocked = drain
	}
	if blocked != nil {
		nodes = slices.DeleteFunc(nodes, func(n *corev1.Node) bool {
			l := owned[n.UID]
			return l == nil || l.Status.TransitGatewayOuterAddress == ""
		})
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

	retiring, need := nextStep(nodes, owned, services)
	free, target, err := r.balanceAttachments(ctx, g, inv, found, counts, need, blocked == nil)
	if err != nil {
		return err
	}

	// Reconcile existing reservations before asking for additional capacity.
	var configs unstructured.UnstructuredList
	var conflict error
	var rejected string
	for _, n := range nodes {
		if l := owned[n.UID]; l != nil {
			if l.DeletionTimestamp != nil || !controllerutil.ContainsFinalizer(l, finalizer) {
				return tgwconnect.ErrConflict
			}
			if err = r.peer(ctx, g, inv, l, n, services, &configs); errors.Is(err, errBGPConflict) {
				// One conflicting Cilium object must not prevent other
				// assignments from refreshing their Service selection.
				conflict, err = err, nil
			} else if tgwconnect.Rejection(err) == "CapacityBlocked" && !l.Status.Creating && l.Status.ConnectPeerID == "" {
				rejected = l.Spec.ConnectAttachmentID
				break
			} else if err != nil {
				return err
			}
		}
	}

	if drain != nil {
		return drain
	}
	var next *api.NektarAddressLease
	if blocked == nil && rejected == "" && need > 0 {
		next, err = nextLease(g, nodes, owned, leases.Items, inv, need)
		if err == nil && free < need {
			err = r.addAttachment(ctx, g)
		}
	}
	capacityBlocked := errors.Is(err, allocator.ErrExhausted) || tgwconnect.Rejection(err) == "CapacityBlocked"
	// A changed primary address invalidates the immutable peer. Use spare
	// capacity first and let other peers refresh while its cleanup waits.
	if changed != nil && (need == 0 || blocked != nil || capacityBlocked) {
		if err := r.cloud.VerifyNodes(ctx, inv, []string{address}); err != nil {
			return err
		}
		return r.removeLease(ctx, g, inv, changed)
	}
	if blocked != nil {
		return blocked
	}
	if capacityBlocked {
		if l := disruptiveCandidate(nodes, owned, rejected); l != nil {
			if conflict == nil && approved(l, "allow-disruption") {
				return r.removeLease(ctx, g, inv, l)
			}
			return fmt.Errorf("%w: no spare for %s (lease %s)", errDisruption, l.Spec.NodeRef.Name, l.Name)
		}
	}
	if err != nil {
		return err
	}
	if next == nil {
		if conflict != nil || retiring == nil {
			return conflict
		}
		if err := r.replacementReady(ctx, g, nodes, owned); err != nil {
			return err
		}
		return r.removeLease(ctx, g, inv, retiring)
	}
	next.Spec.ConnectAttachmentID = target
	controllerutil.AddFinalizer(next, finalizer)
	if err := r.Create(ctx, next); err != nil {
		return err
	}
	g.Status.LastAssignmentGeneration = next.Spec.AssignmentGeneration
	return errPending
}

// Balance new peers without migrating established tunnels. Count reserved
// slots and observed peers, including peers we do not own.
func (r *reconciler) balanceAttachments(ctx context.Context, g *api.NektarGateway, inv *tgwconnect.Inventory,
	found map[string]*tgwconnect.Attachment, counts map[string]int, need int, canRetire bool,
) (int, string, error) {
	free, least, target := 0, peersPerAttachment, ""
	for i, ref := range g.Status.Attachments {
		a := found[ref.Token]
		retiring := a != nil && (a.State == "deleting" || a.State == "deleted")
		if canRetire && counts[ref.ID] == 0 && (need == 0 || retiring) {
			return 0, "", r.removeAttachment(ctx, g, inv, found, i)
		}
		if a == nil {
			return 0, "", errUncertain
		}
		if a.State == "pending" {
			return 0, "", errPending
		}
		if a.State != "available" {
			return 0, "", fmt.Errorf("attachment is %s", a.State)
		}
		used := max(counts[ref.ID], inv.Count(ref.ID))
		free += max(0, peersPerAttachment-used)
		if used < least {
			least, target = used, ref.ID
		}
	}
	return free, target, nil
}

func disruptiveCandidate(nodes []*corev1.Node, owned map[types.UID]*api.NektarAddressLease, attachment string) *api.NektarAddressLease {
	var first *api.NektarAddressLease
	for id, l := range owned {
		// A rejected peer create can only benefit from a slot on its own
		// attachment. An unbound reservation cannot free an EC2 peer slot.
		if attachment != "" && (l.Spec.ConnectAttachmentID != attachment || l.Status.ConnectPeerID == "") {
			continue
		}
		if slices.ContainsFunc(nodes, func(n *corev1.Node) bool { return n.UID == id }) {
			continue
		}
		if approved(l, "allow-disruption") {
			return l
		}
		if first == nil || l.Name < first.Name {
			first = l
		}
	}
	return first
}

// Keep one spare during replacement. If several Local Services are moving,
// retire a peer only when its still eligible Services have a successor.
// replacementReady checks the actual sessions and route counts before drain.
func nextStep(nodes []*corev1.Node, owned map[types.UID]*api.NektarAddressLease, services []service) (*api.NektarAddressLease, int) {
	selected := make(map[types.UID]bool, len(nodes))
	missing := 0
	for _, n := range nodes {
		selected[n.UID] = true
		if owned[n.UID] == nil {
			missing++
		}
	}
	growth := len(nodes) - len(owned)
	if growth == missing { // no retiring peers
		return nil, missing
	}
	if growth < 0 && missing < len(nodes) {
		if l := retirementCandidate(nodes, owned, services, selected, missing, ""); l != nil {
			return l, 0
		}
	}
	// A hash-first choice can consume the only spare without freeing a
	// single incumbent. Prefer the first successor that unlocks a drain.
	if missing > 1 && len(services) > 0 {
		for i, n := range nodes {
			if owned[n.UID] == nil && retirementCandidate(nodes, owned, services, selected, missing-1, n.UID) != nil {
				nodes[0], nodes[i] = nodes[i], nodes[0]
				break
			}
		}
	}
	// After an approved disruptive drain, use the freed slot before
	// asking permission to retire another incumbent.
	return nil, max(1, growth)
}

func retirementCandidate(nodes []*corev1.Node, owned map[types.UID]*api.NektarAddressLease, services []service, selected map[types.UID]bool, missing int, incoming types.UID) *api.NektarAddressLease {
	// Protect Local endpoints until at least one of their new nodes is assigned.
	protected := make(map[string]bool)
	for _, s := range services {
		if missing == 0 || s.Policy != "Local" {
			continue
		}
		waiting := false
		for _, n := range nodes {
			if s.eligible(n.Name) {
				waiting = owned[n.UID] == nil && n.UID != incoming
				if !waiting {
					break
				}
			}
		}
		if waiting {
			for name := range s.local {
				protected[name] = true
			}
		}
	}
	for id, l := range owned {
		if !selected[id] && !protected[l.Spec.NodeRef.Name] {
			return l
		}
	}
	return nil
}

// Check the whole pool before creating a billable attachment. Commit only
// the next reservation so concurrent Gateways race on the Kubernetes name.
func nextLease(g *api.NektarGateway, nodes []*corev1.Node, owned map[types.UID]*api.NektarAddressLease, leases []api.NektarAddressLease, inv *tgwconnect.Inventory, need int) (*api.NektarAddressLease, error) {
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
		need--
		if need == 0 {
			break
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
	if tgwconnect.Rejected(err) {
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

func (r *reconciler) recordPeer(ctx context.Context, l *api.NektarAddressLease, p *tgwconnect.Peer) error {
	l.Status = api.AddressLeaseStatus{ConnectPeerID: p.ID, TransitGatewayOuterAddress: p.OuterAddress}
	if err := r.Status().Update(ctx, l); err != nil {
		return err
	}
	return errPending
}

func (r *reconciler) peer(ctx context.Context, g *api.NektarGateway, inv *tgwconnect.Inventory, l *api.NektarAddressLease, n *corev1.Node, services []service, configs *unstructured.UnstructuredList) error {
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
			// A foreign peer took the slot before our first write. Replan on another attachment.
			return r.removeLease(ctx, g, inv, l)
		}
		l.Status.Creating = true
		if err := r.Status().Update(ctx, l); err != nil {
			return err
		}
		id, err := r.cloud.CreatePeer(ctx, g, l)
		// A returned ID can still be invisible. Clear Creating on discovery.
		l.Status.Creating = !tgwconnect.Rejected(err)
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
		return r.recordPeer(ctx, l, p)
	}
	if p.State != "available" {
		if p.State == "pending" {
			return errPending
		}
		return fmt.Errorf("peer is %s", p.State)
	}
	spec, err := p.Assignment(g, n, l.Spec.AssignmentGeneration)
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
		return tgwconnect.ErrConflict
	}
	if !t.DeletionTimestamp.IsZero() {
		if err := r.withdraw(ctx, l, false); err != nil {
			return err
		}
		// The Gateway can disappear before this assignment is recreated.
		return r.removeHost(ctx, l, false)
	}
	g.Status.Assigned++
	if current(&t, "HostObserved") {
		g.Status.Observed++
	}
	return r.publish(ctx, g, n, l, &t, services, configs)
}
