package controller

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"net/netip"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

func internalIP(n *corev1.Node) string {
	for _, a := range n.Status.Addresses {
		if ip, err := netip.ParseAddr(a.Address); err == nil && ip.Is4() && a.Type == corev1.NodeInternalIP {
			return a.Address
		}
	}
	return ""
}

func selectNodes(g *api.NektarGateway, nodes []corev1.Node, owned map[types.UID]*api.NektarAddressLease, occupied map[types.UID]bool, services []service) ([]*corev1.Node, error) {
	p := g.Spec.Placement
	selector, err := metav1.LabelSelectorAsSelector(&p.NodeSelector)
	if err != nil || selector.Empty() {
		return nil, errPlacement
	}
	var candidates []*corev1.Node
	seen := 0
	scores := make(map[types.UID][32]byte)
	for i := range nodes {
		n := &nodes[i]
		ip := internalIP(n)
		ready := n.DeletionTimestamp == nil && ip != "" && slices.ContainsFunc(n.Status.Conditions, func(c corev1.NodeCondition) bool {
			return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
		})
		if l := owned[n.UID]; l != nil {
			if !ready || l.Spec.NodeRef.Name != n.Name || l.Spec.ApplianceOuterAddress != ip || l.Spec.LocalASN != g.Spec.BGP.LocalASN {
				return nil, errPlacement
			}
			seen++
		}
		if ready && selector.Matches(labels.Set(n.Labels)) {
			// Only one Gateway can own this node's Cilium BGP configuration.
			if occupied[n.UID] {
				if p.Mode == "All" || owned[n.UID] != nil {
					return nil, errPlacement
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
	if seen != len(owned) || want < 2 || want > len(candidates) {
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
	chosen := candidates
	if want < len(candidates) {
		chosen = choose(candidates, want, services, owned)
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
	coverage(g, services, candidates, chosen)
	return chosen, nil
}

// Rank sets, not individual nodes. One path for every Service takes priority
// over adding a second path anywhere. Extra paths never justify a move.
type rank struct{ reachable, redundant, spread, retained int }

func (a rank) compare(b rank) int {
	return cmp.Or(cmp.Compare(a.reachable, b.reachable), cmp.Compare(a.redundant, b.redundant), cmp.Compare(a.spread, b.spread), cmp.Compare(a.retained, b.retained))
}

func choose(nodes []*corev1.Node, want int, services []service, owned map[types.UID]*api.NektarAddressLease) []*corev1.Node {
	var local []service
	for _, s := range services {
		if s.Policy == "Local" && s.ready && len(s.IPv4) > 0 {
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
			if !s.local[n.Name] {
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
