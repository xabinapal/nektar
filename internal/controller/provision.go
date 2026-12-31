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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	"github.com/dvzrio/nektar/internal/allocator"
	"github.com/dvzrio/nektar/internal/aws/tgwconnect"
	"github.com/dvzrio/nektar/internal/cilium"
	"github.com/dvzrio/nektar/internal/services"
)

const peersPerAttachment = 4

// Each pass changes at most one external resource. Re-read all ownership
// records directly from the API server after each change or leader switch.
func (r *reconciler) sync(ctx context.Context, g *api.NektarGateway) error {
	var leases api.NektarAddressLeaseList
	if err := r.reader.List(ctx, &leases); err != nil {
		return err
	}
	var local []*api.NektarAddressLease
	for i := range leases.Items {
		l := &leases.Items[i]
		if l.Spec.GatewayRef == gatewayRef(g) {
			local = append(local, l)
			g.Status.LastAssignmentGeneration = max(g.Status.LastAssignmentGeneration, l.Spec.AssignmentGeneration)
		}
	}
	deleting := g.DeletionTimestamp != nil
	if deleting && len(local) == 0 && len(g.Status.Attachments) == 0 {
		return nil
	}
	// Withdraw revoked permissions even if inventory, placement or expansion
	// later fails. This pass never admits a new Service or a new path.
	var list corev1.NodeList
	var hosts map[types.UID]path
	var configs cilium.Selectors
	var hostErr error
	if !deleting {
		nodeErr := r.reader.List(ctx, &list, r.agentNodes)
		hosts, hostErr = r.observeHosts(ctx, g, list.Items, nodeErr, local)
	}
	snapshot, readErr := r.services(ctx, g)
	if err := r.restrict(ctx, g, leases.Items, hosts, snapshot, &configs); err != nil {
		return err
	}
	if readErr != nil {
		return readErr
	}
	if hostErr != nil {
		return hostErr
	}
	rows := snapshot.rows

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
	// An unfinished attachment blocks topology changes. Other attachments
	// still need fresh routing evidence and publication checks.
	var hold error
	counts := make(map[string]int)
	for i, ref := range g.Status.Attachments {
		a := found[ref.Token]
		if ref.ID == "" {
			if a == nil {
				hold = errUncertain
			} else {
				g.Status.Attachments[i].ID = a.ID
				hold = errPending
			}
			continue
		}
		counts[ref.ID] = 0
	}
	owned := make(map[types.UID]*api.NektarAddressLease)
	for _, l := range local {
		id := l.Spec.ConnectAttachmentID
		if _, ok := counts[id]; !ok || l.Spec.Scope != inv.Scope {
			return tgwconnect.ErrConflict
		}
		if other := owned[l.Spec.NodeRef.UID]; other != nil {
			if claimed(l) && claimed(other) {
				return tgwconnect.ErrConflict
			}
			if claimed(l) || !claimed(other) && earlier(l, other) {
				l = other
			}
			if hold != nil {
				return hold
			}
			return r.removeLease(ctx, g, inv, l)
		}
		owned[l.Spec.NodeRef.UID] = l
		counts[id]++
	}
	// Finish a committed retirement even if demand has already returned.
	for i, ref := range g.Status.Attachments {
		if ref.Retiring && hold == nil {
			if counts[ref.ID] != 0 {
				return tgwconnect.ErrConflict
			}
			hold = r.removeAttachment(ctx, g, inv, found, i)
			break
		}
	}

	if deleting {
		if hold != nil {
			return hold
		}
		for _, l := range owned {
			return r.removeLease(ctx, g, inv, l)
		}
		return r.removeAttachment(ctx, g, inv, found, 0)
	}

	routed, hold := r.routing(ctx, g, found, owned, hold)
	if hold != nil {
		for id, l := range owned {
			if !routed[l.Spec.ConnectAttachmentID] || l.Status.Draining || l.Status.ConnectPeerID == "" || l.Status.TransitGatewayOuterAddress == "" {
				delete(owned, id)
			}
		}
		if len(owned) == 0 {
			return hold
		}
	} else {
		// Finish one committed drain even after rollback. Never reuse
		// the retiring node while refreshing the surviving paths.
		for id, l := range owned {
			if l.Status.Draining || l.DeletionTimestamp != nil && !claimed(l) {
				hold = r.removeLease(ctx, g, inv, l)
				delete(owned, id)
				break
			}
		}
	}

	var changed *api.NektarAddressLease
	var changedNode *corev1.Node
	for i := range list.Items {
		n := &list.Items[i]
		l := owned[n.UID]
		if l != nil && l.Status.UnavailableSince != nil && time.Since(l.Status.UnavailableSince.Time) >= replacementGrace &&
			readyNode(n) && internalIP(n) != l.Spec.ApplianceOuterAddress {
			changed, changedNode = l, n
			break
		}
	}

	if hold == nil {
		for _, l := range owned {
			if lost, err := r.lostNode(ctx, l); err != nil {
				return err
			} else if lost {
				return r.removeLease(ctx, g, inv, l)
			}
		}
	}
	waiting := quarantine(owned)
	matches, err := matchingNodes(g, list.Items, owned)
	if err != nil {
		return err
	}
	if inv.ASN == int64(g.Spec.BGP.LocalASN) {
		return fmt.Errorf("eBGP requires different ASNs")
	}
	occupied, err := r.exclusions(ctx, g, inv, matches, owned, leases.Items, &configs)
	if err != nil {
		return err
	}
	nodes, blocked := selectNodes(g, matches, owned, occupied, rows, inv, leases.Items)
	if waiting {
		blocked = errUnavailable
	}
	if blocked != nil || hold != nil {
		nodes = slices.DeleteFunc(nodes, func(n *corev1.Node) bool {
			l := owned[n.UID]
			return l == nil || l.Status.TransitGatewayOuterAddress == ""
		})
	}
	pending, err := r.refreshPeers(ctx, g, inv, nodes, owned, routed, snapshot, &configs)
	if err != nil || hold != nil {
		return errors.Join(hold, err)
	}

	retiring, successors, need := nextStep(nodes, owned, rows)
	free, target, err := r.balanceAttachments(ctx, g, inv, found, counts, need, blocked == nil)
	if err != nil {
		return err
	}

	var rejected string
	if pending != nil {
		l := owned[pending.UID]
		err = r.peer(ctx, g, inv, l, pending, snapshot, &configs)
		if tgwconnect.Rejection(err) != "CapacityBlocked" || l.Status.Creating || l.Status.ConnectPeerID != "" {
			return err
		}
		rejected = l.Spec.ConnectAttachmentID
	}
	if blocked == nil && rejected == "" && need > 0 {
		err = r.expand(ctx, g, inv, successors, need, free, target)
	}
	capacityBlocked := errors.Is(err, allocator.ErrExhausted) || tgwconnect.Rejection(err) == "CapacityBlocked"
	// A changed primary address invalidates the immutable peer. Use spare
	// capacity first and let other peers refresh while its cleanup waits.
	if changed != nil && (need == 0 || blocked != nil || capacityBlocked) {
		address := internalIP(changedNode)
		verified, err := r.cloud.VerifyNodes(ctx, inv, map[string]string{address: changedNode.Spec.ProviderID})
		if err != nil {
			return err
		}
		if verified[address] != tgwconnect.Covered {
			return errPlacement
		}
		return r.removeLease(ctx, g, inv, changed)
	}
	if blocked != nil {
		for id, reason := range occupied {
			if l := owned[id]; l != nil && errors.Is(reason, errTransport) {
				if approved(l, "allow-disruption") {
					return r.removeLease(ctx, g, inv, l)
				}
				return fmt.Errorf("%w: %w on %s (lease %s)", errDisruption, reason, l.Spec.NodeRef.Name, l.Name)
			}
		}
		return blocked
	}
	if capacityBlocked {
		if l := disruptiveCandidate(nodes, owned, rejected); l != nil {
			if approved(l, "allow-disruption") {
				return r.removeLease(ctx, g, inv, l)
			}
			return fmt.Errorf("%w: no spare for %s (lease %s)", errDisruption, l.Spec.NodeRef.Name, l.Name)
		}
	}
	if err != nil || retiring == nil {
		return err
	}
	if claimed(retiring) {
		if err := r.replacementReady(ctx, g, nodes, owned); err != nil {
			return err
		}
	}
	return r.removeLease(ctx, g, inv, retiring)
}

// Refresh every bound path before attempting a create. A failed observation
// blocks topology changes, but only affects its own grants.
func (r *reconciler) refreshPeers(ctx context.Context, g *api.NektarGateway, inv *tgwconnect.Inventory,
	nodes []*corev1.Node, owned map[types.UID]*api.NektarAddressLease, routed map[string]bool,
	snapshot selection, configs *cilium.Selectors,
) (*corev1.Node, error) {
	var pending *corev1.Node
	var firstErr error
	for _, n := range nodes {
		l := owned[n.UID]
		if l == nil || !routed[l.Spec.ConnectAttachmentID] {
			continue
		}
		if l.DeletionTimestamp != nil || !controllerutil.ContainsFinalizer(l, finalizer) {
			return nil, tgwconnect.ErrConflict
		}
		if l.Status.ConnectPeerID == "" || l.Status.TransitGatewayOuterAddress == "" {
			if pending == nil {
				pending = n
			}
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := r.peer(ctx, g, inv, l, n, snapshot, configs); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return pending, firstErr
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

func (r *reconciler) expand(ctx context.Context, g *api.NektarGateway, inv *tgwconnect.Inventory,
	successors []*corev1.Node, need, free int, target string,
) error {
	// Publication can involve several API calls. Re-read all reservations
	// before requesting capacity or committing the next lease.
	var fresh api.NektarAddressLeaseList
	if err := r.reader.List(ctx, &fresh); err != nil {
		return err
	}
	next, err := nextLease(g, successors, fresh.Items, inv, need)
	if err != nil || next == nil {
		return err
	}
	if free < need {
		return r.addAttachment(ctx, g)
	}
	next.Spec.ConnectAttachmentID = target
	controllerutil.AddFinalizer(next, finalizer)
	if err := r.Create(ctx, next); err != nil {
		return err
	}
	g.Status.LastAssignmentGeneration = next.Spec.AssignmentGeneration
	return errPending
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
func nextStep(nodes []*corev1.Node, owned map[types.UID]*api.NektarAddressLease, rows []services.Resolved) (*api.NektarAddressLease, []*corev1.Node, int) {
	selected := make(map[types.UID]bool, len(nodes))
	var missing []*corev1.Node
	for _, n := range nodes {
		selected[n.UID] = true
		if owned[n.UID] == nil {
			missing = append(missing, n)
		}
	}
	growth := len(nodes) - len(owned)
	if growth == len(missing) { // no retiring peers
		return nil, missing, growth
	}
	// A rejected create can occupy the last slot without serving a path.
	for id, l := range owned {
		if !selected[id] && !claimed(l) {
			return l, nil, 0
		}
	}
	if growth < 0 && len(missing) < len(nodes) {
		if l := retirementCandidate(nodes, owned, rows, selected, len(missing), ""); l != nil {
			return l, nil, 0
		}
	}
	// With one spare, prefer successors that unlock a drain. Keep them
	// in placement order so a host-local /29 conflict can skip one.
	if growth <= 1 && len(missing) > 1 && len(rows) > 0 {
		var successors []*corev1.Node
		for _, n := range missing {
			if retirementCandidate(nodes, owned, rows, selected, len(missing)-1, n.UID) != nil {
				successors = append(successors, n)
			}
		}
		if len(successors) != 0 {
			return nil, successors, 1
		}
	}
	return nil, missing, max(1, growth)
}

func retirementCandidate(nodes []*corev1.Node, owned map[types.UID]*api.NektarAddressLease, rows []services.Resolved, selected map[types.UID]bool, missing int, incoming types.UID) *api.NektarAddressLease {
	// Protect Local endpoints until at least one of their new nodes is assigned.
	protected := make(map[string]bool)
	for _, s := range rows {
		if missing == 0 || s.Policy != "Local" {
			continue
		}
		waiting := false
		for _, n := range nodes {
			if s.Eligible(n.Name) {
				waiting = owned[n.UID] == nil && n.UID != incoming
				if !waiting {
					break
				}
			}
		}
		if waiting {
			for name := range s.Local {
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
func nextLease(g *api.NektarGateway, successors []*corev1.Node, leases []api.NektarAddressLease, inv *tgwconnect.Inventory, need int) (*api.NektarAddressLease, error) {
	blocks, err := inv.Networks()
	if err != nil {
		return nil, err
	}
	var holders []api.AddressLeaseSpec
	for _, n := range successors {
		want := reservation(g, n, inv)
		if err := reservationConflict(want, nil, leases, inv); err != nil {
			return nil, err
		}
		holders = append(holders, want)
		if len(holders) < need {
			continue
		}
		var next *api.NektarAddressLease
		next, err = allocator.Next(inv.Cluster, g.Spec.AWS.TransitGatewayConnect.InsidePool, holders, leases, blocks)
		if _, conflict := errors.AsType[*allocator.HostConflict](err); need != 1 || !conflict {
			return next, err
		}
		holders = holders[:0]
	}
	return nil, err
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

func (r *reconciler) peer(ctx context.Context, g *api.NektarGateway, inv *tgwconnect.Inventory, l *api.NektarAddressLease, n *corev1.Node, snapshot selection, configs *cilium.Selectors) error {
	p, err := r.cloud.Peer(inv, g, l)
	if err != nil {
		return err
	}
	if inv.ApplianceInUse(l.Spec.ApplianceOuterAddress, p) {
		if !claimed(l) && p == nil {
			return r.removeLease(ctx, g, inv, l)
		}
		if err := r.bgp.Unpublish(ctx, l); err != nil {
			return err
		}
		return errPlacement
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
		var fresh api.NektarAddressLeaseList
		if err := r.reader.List(ctx, &fresh); err != nil {
			return err
		}
		if err := reservationConflict(l.Spec, l, fresh.Items, inv); err != nil {
			return err
		}
		if err := r.bgp.CanAdd(ctx, n, &cilium.Selectors{}); err != nil {
			return err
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
	spec, err := p.Assignment(g, n, l.Spec)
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
	return r.publish(ctx, g, n, l, &t, p.Established(), snapshot, configs)
}
