package controller

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	"github.com/dvzrio/nektar/internal/allocator"
	"github.com/dvzrio/nektar/internal/aws/tgwconnect"
	"github.com/dvzrio/nektar/internal/cilium"
	"github.com/dvzrio/nektar/internal/services"
)

func internalIP(n *corev1.Node) string {
	for _, a := range n.Status.Addresses {
		if ip, err := netip.ParseAddr(a.Address); err == nil && ip.Is4() && a.Type == corev1.NodeInternalIP {
			return a.Address
		}
	}
	return ""
}

func readyNode(n *corev1.Node) bool {
	return n.DeletionTimestamp == nil && internalIP(n) != "" && slices.ContainsFunc(n.Status.Conditions, func(c corev1.NodeCondition) bool {
		return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
	})
}

func matchesHost(n *corev1.Node, l *api.NektarAddressLease) bool {
	return n.UID == l.Spec.NodeRef.UID && n.Name == l.Spec.NodeRef.Name && internalIP(n) == l.Spec.ApplianceOuterAddress && readyNode(n)
}

type path struct {
	node   *corev1.Node
	tunnel *api.NektarTunnel
}

func assigned(l *api.NektarAddressLease, t *api.NektarTunnel) bool {
	return t.Spec.GatewayRef == l.Spec.GatewayRef && t.Spec.NodeRef == l.Spec.NodeRef &&
		t.Spec.AssignmentGeneration == l.Spec.AssignmentGeneration && t.Spec.AWS.ConnectPeerID == l.Status.ConnectPeerID &&
		t.DeletionTimestamp == nil && t.Spec.DesiredState == "Present"
}

// A Ready kubelet is not proof that its Agent can maintain a tunnel.
func failedPath(l *api.NektarAddressLease, t *api.NektarTunnel) bool {
	if !assigned(l, t) {
		return false
	}
	// Allow a new assignment to converge before looking for a replacement.
	if !l.Status.Published && (t.CreationTimestamp.IsZero() || time.Since(t.CreationTimestamp.Time) < replacementGrace) {
		return false
	}
	return !current(t, "HostObserved") || !current(t, "CiliumAttached")
}

func (r *reconciler) observeHosts(ctx context.Context, g *api.NektarGateway, nodes []corev1.Node, nodeErr error, owned []*api.NektarAddressLease) (map[types.UID]path, error) {
	pending := nodeErr
	hosts := make(map[types.UID]path)
	for _, l := range owned {
		var node *corev1.Node
		if nodeErr == nil {
			if i := slices.IndexFunc(nodes, func(n corev1.Node) bool { return matchesHost(&n, l) }); i >= 0 {
				node = &nodes[i]
			}
		}
		// Independent tunnel evidence can still revoke a path when Nodes are unreadable.
		available := node != nil || nodeErr != nil
		if available && !l.Status.Draining && l.Status.ConnectPeerID != "" {
			var t api.NektarTunnel
			err := r.reader.Get(ctx, client.ObjectKey{Name: tunnelName(l)}, &t)
			if client.IgnoreNotFound(err) != nil {
				hosts[l.UID] = path{node: node}
				pending = err
				continue
			}
			available = !failedPath(l, &t)
			if available && assigned(l, &t) && readyTunnel(&t) {
				hosts[l.UID] = path{node: node, tunnel: &t}
			}
		}
		if nodeErr != nil {
			continue
		}
		if available != (l.Status.UnavailableSince == nil) {
			l.Status.UnavailableSince = nil
			if !available {
				now := metav1.Now()
				l.Status.UnavailableSince = &now
			}
			if err := r.Status().Update(ctx, l); err != nil {
				pending = err
			}
		}
		if !available {
			g.Status.UnavailableNodes = append(g.Status.UnavailableNodes, l.Spec.NodeRef.Name)
		}
	}
	slices.Sort(g.Status.UnavailableNodes)
	return hosts, pending
}

func reservation(g *api.NektarGateway, n *corev1.Node, inv *tgwconnect.Inventory) api.AddressLeaseSpec {
	return api.AddressLeaseSpec{
		Scope: inv.Scope, GatewayRef: gatewayRef(g), NodeRef: api.NodeReference{Name: n.Name, UID: n.UID},
		AssignmentGeneration: g.Status.LastAssignmentGeneration + 1, LocalASN: g.Spec.BGP.LocalASN,
		ApplianceOuterAddress: internalIP(n), VPCID: inv.VPCID, TransitGatewayCIDRs: inv.OuterCIDRs(inv.Scope), ReturnCIDRs: g.Spec.ReturnCIDRs,
	}
}

// Different TGWs can share a host, but neither a reused name nor a reused
// address can inherit another node's cloud or Linux resources.
func incompatible(a, b api.AddressLeaseSpec, inv *tgwconnect.Inventory) error {
	if a.NodeRef.UID != b.NodeRef.UID {
		if a.NodeRef.Name == b.NodeRef.Name || a.ApplianceOuterAddress == b.ApplianceOuterAddress {
			return errPlacement
		}
		return nil
	}
	left, right := strings.Split(a.Scope, "/"), strings.Split(b.Scope, "/")
	if a.NodeRef != b.NodeRef || a.ApplianceOuterAddress != b.ApplianceOuterAddress ||
		a.GatewayRef == b.GatewayRef || a.Scope == b.Scope || len(left) != 3 || len(right) != 3 ||
		left[0] != right[0] || left[1] != right[1] || a.VPCID == "" || a.VPCID != b.VPCID {
		return errPlacement
	}
	if a.InsideCIDR != "" && a.InsideCIDR == b.InsideCIDR {
		return allocator.ErrExhausted
	}
	local, err := netip.ParseAddr(a.ApplianceOuterAddress)
	if err != nil {
		return errPlacement
	}
	excluded := []netip.Prefix{netip.PrefixFrom(local, 32), netip.MustParsePrefix("169.254.0.0/16")}
	routes, err := slices.Concat(a.ReturnCIDRs, b.ReturnCIDRs).Prefixes(excluded...)
	if err != nil {
		return errRoutes
	}
	excluded = append(excluded, routes...)
	// A gateway's live blocks may contain its own reservation. Both must
	// be disjoint from the other gateway and all return networks.
	for _, s := range []api.AddressLeaseSpec{a, b} {
		held, err := s.TransitGatewayCIDRs.Prefixes(excluded...)
		if err != nil {
			return errRoutes
		}
		if inv != nil {
			blocks := inv.Underlays[s.Scope]
			if len(blocks) == 0 {
				// The final lease read found a new holder. Refresh inventory.
				return errPending
			}
			for _, block := range blocks {
				if slices.ContainsFunc(excluded, block.Overlaps) {
					return errRoutes
				}
			}
			excluded = append(excluded, blocks...)
		}
		excluded = append(excluded, held...)
	}
	return nil
}

func claimed(l *api.NektarAddressLease) bool {
	return l.Status.Creating || l.Status.ConnectPeerID != "" || l.Status.TransitGatewayOuterAddress != "" || l.Status.Published
}

func earlier(a, b *api.NektarAddressLease) bool {
	return a.CreationTimestamp.Before(&b.CreationTimestamp) ||
		a.CreationTimestamp.Equal(&b.CreationTimestamp) && a.UID < b.UID
}

// Until EC2 assigns an endpoint, any address in the reservation is possible.
// Afterwards only the assigned address is a permanent claim on the host.
func reserved(l *api.NektarAddressLease) api.AddressLeaseSpec {
	s := l.Spec
	if ip := l.Status.TransitGatewayOuterAddress; ip != "" {
		s.TransitGatewayCIDRs = api.IPv4Networks{ip + "/32"}
	}
	return s
}

// A leader change can leave two tentative reservations. Protect any
// possibly sent create before comparing creation time and UID.
func reservationConflict(want api.AddressLeaseSpec, current *api.NektarAddressLease, leases []api.NektarAddressLease, inv *tgwconnect.Inventory) error {
	if current != nil {
		if current.Spec.VPCID != want.VPCID || !slices.Equal(current.Spec.ReturnCIDRs, want.ReturnCIDRs) {
			return tgwconnect.ErrConflict
		}
		if ip := current.Status.TransitGatewayOuterAddress; inv != nil && ip != "" && !inv.Covers(ip) {
			return fmt.Errorf("%w: %s is outside the transit gateway CIDRs", errTransport, ip)
		}
		want = reserved(current)
	}
	members := 0
	for i := range leases {
		other := &leases[i]
		if current != nil && other.UID == current.UID {
			continue
		}
		claim := other.Spec
		if claim.NodeRef == want.NodeRef {
			claim = reserved(other)
		}
		err := incompatible(want, claim, inv)
		if current != nil && !claimed(other) {
			if claimed(current) {
				continue
			}
			if earlier(current, other) || other.Status.Draining || other.DeletionTimestamp != nil {
				if err != nil {
					// Keep the winner, but do not send its create until the
					// losing reservation has actually been released.
					return errPending
				}
				continue
			}
		}
		if errors.Is(err, errRoutes) {
			return fmt.Errorf("%w on node %s between gateways %s and %s", err, want.NodeRef.Name, want.GatewayRef.Name, claim.GatewayRef.Name)
		}
		if err != nil {
			return err
		}
		// Pending assignments need a slot before their instance exists.
		if other.Spec.NodeRef == want.NodeRef {
			members++
		}
	}
	if members >= cilium.MaxInstances {
		return cilium.ErrConflict
	}
	return nil
}

// Count requested hosts before checking reservations. A reused name or
// address still counts towards All even while its old lease is quarantined.
func matchingNodes(g *api.NektarGateway, nodes []corev1.Node, owned map[types.UID]*api.NektarAddressLease) ([]*corev1.Node, error) {
	p := g.Spec.Placement
	selector, err := metav1.LabelSelectorAsSelector(&p.NodeSelector)
	if err != nil || selector.Empty() {
		return nil, errPlacement
	}
	var matches []*corev1.Node
	seen := 0
	for i := range nodes {
		n := &nodes[i]
		l := owned[n.UID]
		if l != nil {
			if !matchesHost(n, l) || l.Spec.LocalASN != g.Spec.BGP.LocalASN {
				return nil, errPlacement
			}
			seen++
		}
		if (l != nil || !n.Spec.Unschedulable && readyNode(n)) && selector.Matches(labels.Set(n.Labels)) {
			matches = append(matches, n)
		}
	}
	if seen != len(owned) {
		return nil, errPlacement
	}
	want := int(p.Replicas)
	if p.Mode == "All" {
		want = len(matches)
	} else if want == 0 {
		want = 3
	}
	g.Status.Desired = int32(want)
	return matches, nil
}

// Exclude incompatible candidates. A failed inventory prevents expansion.
func (r *reconciler) exclusions(ctx context.Context, g *api.NektarGateway, inv *tgwconnect.Inventory, candidates []*corev1.Node, owned map[types.UID]*api.NektarAddressLease, leases []api.NektarAddressLease, configs *cilium.Selectors) (map[types.UID]error, error) {
	providers := make(map[string]string, len(candidates))
	for _, n := range candidates {
		ip := internalIP(n)
		if id, exists := providers[ip]; exists && id != n.Spec.ProviderID {
			return nil, errPlacement
		}
		providers[ip] = n.Spec.ProviderID
	}
	verified, err := r.cloud.VerifyNodes(ctx, inv, providers)
	if err != nil {
		return nil, err
	}
	for i := range leases {
		s := &leases[i].Spec
		if _, ok := providers[s.ApplianceOuterAddress]; ok && s.VPCID == inv.VPCID {
			if err := r.cloud.InspectUnderlay(ctx, inv, s.Scope); err != nil {
				return nil, err
			}
		}
	}
	blocked := make(map[types.UID]error)
	for _, n := range candidates {
		l := owned[n.UID]
		want := reservation(g, n, inv)
		reason := reservationConflict(want, l, leases, inv)
		if reason == nil {
			switch {
			case verified[want.ApplianceOuterAddress] == tgwconnect.Unverified:
				reason = errPlacement
			case verified[want.ApplianceOuterAddress] == tgwconnect.OutsideTransport:
				reason = fmt.Errorf("%w: transport does not cover node %s", errTransport, n.Name)
			case (l == nil || !claimed(l)) && inv.ApplianceInUse(want.ApplianceOuterAddress, nil):
				reason = errPlacement
			case l == nil || !claimed(l):
				reason = r.bgp.CanAdd(ctx, n, configs)
				if reason != nil && !errors.Is(reason, cilium.ErrConflict) {
					return nil, reason
				}
			}
		}
		if reason == nil {
			if err := inv.CheckRoutes(g.Spec, []string{want.ApplianceOuterAddress}); err != nil {
				reason = fmt.Errorf("%w: %w", errRoutes, err)
			}
		}
		if reason == nil {
			continue
		}
		blocked[n.UID] = reason
		if l != nil {
			if !claimed(l) {
				if errors.Is(reason, errPending) {
					continue
				}
				return nil, r.removeLease(ctx, g, inv, l)
			}
			if err := r.bgp.Unpublish(ctx, l); err != nil && !errors.Is(err, cilium.ErrPending) {
				return nil, err
			}
		}
	}
	return blocked, nil
}

// Unreachable reservations still consume real peer slots and subnets.
func quarantine(owned map[types.UID]*api.NektarAddressLease) bool {
	waiting := false
	for id, l := range owned {
		if l.Status.UnavailableSince == nil {
			continue
		}
		delete(owned, id)
		if time.Since(l.Status.UnavailableSince.Time) < replacementGrace {
			waiting = true
		}
	}
	return waiting
}

func selectNodes(g *api.NektarGateway, matches []*corev1.Node, owned map[types.UID]*api.NektarAddressLease, occupied map[types.UID]error, rows []services.Resolved, inv *tgwconnect.Inventory, leases []api.NektarAddressLease) ([]*corev1.Node, error) {
	want := int(g.Status.Desired)
	var candidates []*corev1.Node
	var blocked, reason error
	scores := make(map[types.UID][32]byte)
	for _, n := range matches {
		if why := occupied[n.UID]; why != nil {
			reason = why
			if owned[n.UID] != nil && !errors.Is(why, errTransport) {
				blocked = why
			}
			continue
		}
		candidates = append(candidates, n)
		scores[n.UID] = sha256.Sum256([]byte(g.UID + "/" + n.UID))
	}
	order := func(a, b *corev1.Node) int {
		x, y := scores[a.UID], scores[b.UID]
		return bytes.Compare(x[:], y[:])
	}
	slices.SortFunc(candidates, order)
	var incumbents []*corev1.Node
	for _, n := range candidates {
		if owned[n.UID] != nil {
			incumbents = append(incumbents, n)
		}
	}
	// Block expansion and retirement, but let verified incumbents resume
	// advertising even when full placement is impossible.
	if blocked != nil || want < 2 || want > len(candidates) {
		g.Status.PendingPlacement = nil
		coverage(g, rows, candidates, incumbents)
		if blocked == nil {
			blocked = reason
		}
		if blocked == nil {
			blocked = errPlacement
		}
		return incumbents, blocked
	}
	chosen := candidates
	if want < len(candidates) {
		available := candidates
		for {
			chosen = choose(available, want, rows, owned)
			slices.SortFunc(chosen, order)
			// A shared node may already use the last free /29 on another
			// TGW. Re-rank without that candidate before requesting disruption.
			if len(available) == want || len(leases) == 0 {
				break
			}
			_, successors, need := nextStep(chosen, owned, rows)
			if need == 0 {
				break
			}
			_, err := nextLease(g, successors, leases, inv, need)
			conflict, ok := errors.AsType[*allocator.HostConflict](err)
			if !ok {
				break
			}
			available = slices.DeleteFunc(slices.Clone(available), func(n *corev1.Node) bool { return n.UID == conflict.Node.UID })
		}
	}
	// A scheduling blip should withdraw a route, not recycle a Connect peer.
	// Only wait on endpoint-driven changes to a complete, still eligible set.
	pending := g.Status.PendingPlacement
	g.Status.PendingPlacement = nil
	if len(incumbents) == want && len(owned) == want && !slices.Equal(chosen, incumbents) {
		names := make([]string, want)
		for i, n := range chosen {
			names[i] = n.Name
		}
		if pending == nil || !slices.Equal(pending.Nodes, names) {
			pending = &api.PendingPlacement{Nodes: names, Since: metav1.Now()}
		}
		// Retirement spans several reconciliations. Keep the original
		// timestamp until the first reservation is actually released.
		g.Status.PendingPlacement = pending
		if time.Since(pending.Since.Time) < 30*time.Second {
			chosen = incumbents
		}
	}
	addresses := make(map[string]bool)
	for _, n := range chosen {
		ip := internalIP(n)
		if addresses[ip] {
			return nil, errPlacement
		}
		addresses[ip] = true
	}
	coverage(g, rows, candidates, chosen)
	return chosen, nil
}

// Rank sets, not individual nodes. One path for every Service takes priority
// over adding a second path anywhere. Extra paths never justify a move.
type rank struct{ reachable, redundant, spread, claimed, retained int }

func (a rank) compare(b rank) int {
	return cmp.Or(cmp.Compare(a.reachable, b.reachable), cmp.Compare(a.redundant, b.redundant), cmp.Compare(a.spread, b.spread), cmp.Compare(a.claimed, b.claimed), cmp.Compare(a.retained, b.retained))
}

func choose(nodes []*corev1.Node, want int, rows []services.Resolved, owned map[types.UID]*api.NektarAddressLease) []*corev1.Node {
	var local []services.Resolved
	for _, s := range rows {
		if s.Policy == "Local" && s.Blocked == "" && s.Ready && len(s.IPv4) > 0 {
			local = append(local, s)
		}
	}
	zones := make(map[string]int)
	paths := make([]int, len(local))
	var score rank
	// Incremental scoring also bounds the cost of evaluating overlapping
	// Services. Removing a node exactly reverses its contribution.
	change := func(n *corev1.Node, delta int) {
		for i, s := range local {
			if !s.Eligible(n.Name) {
				continue
			}
			paths[i] += delta
			switch min(paths[i], paths[i]-delta) {
			case 0:
				score.reachable += delta
			case 1:
				score.redundant += delta
			}
		}
		zone := n.Labels[corev1.LabelTopologyZone]
		zones[zone] += delta
		score.spread -= delta * min(zones[zone], zones[zone]-delta)
		if l := owned[n.UID]; l != nil {
			if claimed(l) {
				score.claimed += delta
			}
			score.retained += delta
		}
	}
	// Start with a deterministic greedy solution. Include the current set
	// as a baseline, so a heuristic cannot trade away existing coverage.
	var best []*corev1.Node
	used := map[*corev1.Node]bool{}
	for range want {
		var next *corev1.Node
		var high rank
		for _, n := range nodes {
			if used[n] {
				continue
			}
			change(n, 1)
			if next == nil || score.compare(high) > 0 {
				next, high = n, score
			}
			change(n, -1)
		}
		best = append(best, next)
		used[next] = true
		change(next, 1)
	}
	high := score
	for _, n := range best {
		change(n, -1)
	}
	var current []*corev1.Node
	for _, n := range nodes {
		if owned[n.UID] != nil {
			current = append(current, n)
			change(n, 1)
		}
	}
	if len(current) == want && score.compare(high) >= 0 {
		best, high = current, score
	}
	for _, n := range current {
		change(n, -1)
	}
	// A greedy choice can miss a feasible cover. Search small fixed sets
	// exactly, bounding work for large clusters with many disjoint endpoints.
	if len(local) > 0 && want <= 16 {
		budget := 10000
		var visit func(int, []*corev1.Node)
		visit = func(start int, set []*corev1.Node) {
			if len(set) == want {
				if score.compare(high) > 0 {
					best, high = slices.Clone(set), score
				}
				return
			}
			for i := start; i <= len(nodes)-(want-len(set)) && budget > 0; i++ {
				budget--
				change(nodes[i], 1)
				visit(i+1, append(set, nodes[i]))
				change(nodes[i], -1)
			}
		}
		visit(0, nil)
	}
	return best
}
