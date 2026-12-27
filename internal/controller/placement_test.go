package controller

import (
	"fmt"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

func cluster() (api.NektarGateway, []corev1.Node) {
	var g api.NektarGateway
	g.UID = "gateway"
	g.Spec.Placement.NodeSelector.MatchLabels = map[string]string{"group": "edge"}
	var nodes []corev1.Node
	for i := range 10 {
		name := fmt.Sprintf("node-%d", i)
		nodes = append(nodes, corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), Labels: map[string]string{
				"group": "edge", corev1.LabelTopologyZone: fmt.Sprint(i % 3),
			}},
			Status: corev1.NodeStatus{
				Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: fmt.Sprintf("10.0.0.%d", i+1)}},
				Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			},
		})
	}
	return g, nodes
}

func TestPlacement(t *testing.T) {
	g, nodes := cluster()
	owned := make(map[types.UID]*api.NektarAddressLease)
	selectNames := func(want int) []string {
		t.Helper()
		chosen, err := selectNodes(&g, nodes, owned, nil, nil)
		if err != nil || len(chosen) != want || int(g.Status.Desired) != want {
			t.Fatalf("wanted %d, selected %d: %v", want, len(chosen), err)
		}
		var names []string
		zones := make(map[string]bool)
		for _, n := range chosen {
			names = append(names, n.Name)
			zones[n.Labels[corev1.LabelTopologyZone]] = true
		}
		if len(owned) == 0 && len(zones) != 3 {
			t.Fatal("did not spread peers across available zones")
		}
		return names
	}

	first := selectNames(3)
	slices.Reverse(nodes)
	if !slices.Equal(first, selectNames(3)) {
		t.Fatal("list order changed placement")
	}
	g.Spec.Placement.Replicas = 4
	fixed := selectNames(4)
	n := &nodes[slices.IndexFunc(nodes, func(n corev1.Node) bool { return !slices.Contains(fixed, n.Name) })]
	owned[n.UID] = &api.NektarAddressLease{Spec: api.AddressLeaseSpec{
		NodeRef: api.NodeReference{Name: n.Name, UID: n.UID}, ApplianceOuterAddress: internalIP(n),
	}}
	if !slices.Contains(selectNames(4), n.Name) {
		t.Fatal("displaced an existing peer")
	}
	g.Spec.Placement.Replicas = 10
	selectNames(10)
	g.Spec.Placement.Mode, g.Spec.Placement.Replicas = "All", 0
	selectNames(10)
	n.Labels["group"] = "other"
	if slices.Contains(selectNames(9), n.Name) {
		t.Fatal("included a node outside the explicit selector")
	}
	n.Status.Conditions[0].Status = corev1.ConditionUnknown
	if _, err := selectNodes(&g, nodes, owned, nil, nil); err == nil {
		t.Fatal("retired an unavailable gateway")
	}
}

func TestOtherGatewayReservations(t *testing.T) {
	g, nodes := cluster()
	nodes = nodes[:4]
	g.Spec.Placement.Replicas = 2
	occupied := map[types.UID]bool{nodes[0].UID: true, nodes[1].UID: true}
	chosen, err := selectNodes(&g, nodes, nil, occupied, nil)
	if err != nil || len(chosen) != 2 || occupied[chosen[0].UID] || occupied[chosen[1].UID] {
		t.Fatalf("did not choose the two free nodes: %v", err)
	}
	g.Spec.Placement.Mode = "All"
	if _, err := selectNodes(&g, nodes, nil, occupied, nil); err == nil {
		t.Fatal("silently narrowed All")
	}
	g.Spec.Placement.Mode = "Fixed"
	if _, err := selectNodes(&g, nodes[:3], nil, occupied, nil); err == nil {
		t.Fatal("accepted insufficient free nodes")
	}
}
