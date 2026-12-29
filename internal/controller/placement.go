package controller

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"net/netip"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/dvzrio/nektar/api/v1alpha1"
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

// Hostnames own cluster-wide Cilium resources. Outer addresses are
// reserved within a Transit Gateway, even across Node UID changes.
func occupiedNodes(nodes []corev1.Node, leases []api.NektarAddressLease, ref api.GatewayReference, scope string) map[types.UID]bool {
	occupied := make(map[types.UID]bool)
	for i := range leases {
		spec := &leases[i].Spec
		if spec.GatewayRef == ref {
			continue
		}
		for j := range nodes {
			n := &nodes[j]
			if n.UID == spec.NodeRef.UID || n.Name == spec.NodeRef.Name || spec.Scope == scope && internalIP(n) == spec.ApplianceOuterAddress {
				occupied[n.UID] = true
			}
		}
	}
	return occupied
}

// Unreachable reservations still consume real peer slots and subnets.
func availableNodes(list *corev1.NodeList, owned map[types.UID]*api.NektarAddressLease) bool {
	waiting := false
	for id, l := range owned {
		if l.Status.UnavailableSince == nil {
			continue
		}
		delete(owned, id)
		if time.Since(l.Status.UnavailableSince.Time) < replacementGrace {
			waiting = true
		}
		list.Items = slices.DeleteFunc(list.Items, func(n corev1.Node) bool {
			return n.Name == l.Spec.NodeRef.Name || internalIP(&n) == l.Spec.ApplianceOuterAddress
		})
	}
	return waiting
}

func selectNodes(g *api.NektarGateway, nodes []corev1.Node, owned map[types.UID]*api.NektarAddressLease, occupied map[types.UID]bool, rows []services.Resolved) ([]*corev1.Node, error) {
	p := g.Spec.Placement
	selector, err := metav1.LabelSelectorAsSelector(&p.NodeSelector)
	if err != nil || selector.Empty() {
		return nil, errPlacement
	}
	var candidates []*corev1.Node
	var blocked error
	seen := 0
	scores := make(map[types.UID][32]byte)
	for i := range nodes {
		n := &nodes[i]
		ip := internalIP(n)
		ready := readyNode(n)
		if l := owned[n.UID]; l != nil {
			if !ready || l.Spec.NodeRef.Name != n.Name || l.Spec.ApplianceOuterAddress != ip || l.Spec.LocalASN != g.Spec.BGP.LocalASN {
				return nil, errPlacement
			}
			seen++
		}
		if ready && (!n.Spec.Unschedulable || owned[n.UID] != nil) && selector.Matches(labels.Set(n.Labels)) {
			// Only one Gateway can own this node's Cilium BGP configuration.
			if occupied[n.UID] {
				if p.Mode == "All" || owned[n.UID] != nil {
					blocked = errPlacement
				}
				continue
			}
			candidates = append(candidates, n)
			scores[n.UID] = sha256.Sum256([]byte(g.UID + "/" + n.UID))
		}
	}
	want := int(p.Replicas)
	if p.Mode == "All" {
		want = len(candidates)
	} else if want == 0 {
		want = 3
	}
	g.Status.Desired = int32(want)
	// Missing or unhealthy assigned nodes are not permission to destroy peers.
	if seen != len(owned) {
		return nil, errPlacement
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
		return incumbents, errPlacement
	}
	chosen := candidates
	if want < len(candidates) {
		chosen = choose(candidates, want, rows, owned)
		slices.SortFunc(chosen, order)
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
type rank struct{ reachable, redundant, spread, retained int }

func (a rank) compare(b rank) int {
	return cmp.Or(cmp.Compare(a.reachable, b.reachable), cmp.Compare(a.redundant, b.redundant), cmp.Compare(a.spread, b.spread), cmp.Compare(a.retained, b.retained))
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
		if owned[n.UID] != nil {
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
