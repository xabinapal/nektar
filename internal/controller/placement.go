package controller

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"net/netip"
	"slices"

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

// First keep live reservations, then spread new peers across zones. The
// per-Gateway tie break is stable across leader changes and list ordering.
func selectNodes(g *api.NektarGateway, nodes []corev1.Node, owned map[types.UID]*api.NektarAddressLease, occupied map[types.UID]bool) ([]*corev1.Node, error) {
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

	zones := make(map[string]int)
	addresses := make(map[string]bool)
	for i := range want {
		best := slices.MinFunc(candidates[i:], func(a, b *corev1.Node) int {
			if (owned[a.UID] != nil) != (owned[b.UID] != nil) {
				if owned[a.UID] != nil {
					return -1
				}
				return 1
			}
			if d := cmp.Compare(zones[a.Labels[corev1.LabelTopologyZone]], zones[b.Labels[corev1.LabelTopologyZone]]); d != 0 {
				return d
			}
			x, y := scores[a.UID], scores[b.UID]
			return bytes.Compare(x[:], y[:])
		})
		j := i + slices.Index(candidates[i:], best)
		candidates[i], candidates[j] = candidates[j], candidates[i]
		zones[best.Labels[corev1.LabelTopologyZone]]++
		ip := internalIP(best)
		if addresses[ip] {
			return nil, errPlacement
		}
		addresses[ip] = true
	}
	return candidates[:want], nil
}
