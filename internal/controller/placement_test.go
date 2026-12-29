package controller

import (
	"fmt"
	"slices"
	"testing"
	"time"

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

func TestHostEligibility(t *testing.T) {
	g, nodes := cluster()
	g.Spec.Placement.Mode = "All"
	n := &nodes[0]
	l := &api.NektarAddressLease{Spec: api.AddressLeaseSpec{NodeRef: api.NodeReference{Name: n.Name, UID: n.UID}, ApplianceOuterAddress: internalIP(n)}}
	n.Spec.Unschedulable = true
	chosen, err := selectNodes(&g, nodes, nil, nil, nil)
	if err != nil || len(chosen) != 9 || slices.Contains(chosen, n) {
		t.Fatal("assigned a new peer on a cordoned node")
	}
	chosen, err = selectNodes(&g, nodes, map[types.UID]*api.NektarAddressLease{n.UID: l}, nil, nil)
	if err != nil || len(chosen) != 10 || !matchesHost(n, l) {
		t.Fatal("evicted a healthy cordoned peer")
	}
	for _, change := range []func(*corev1.Node){
		func(n *corev1.Node) { n.UID = "recreated" },
		func(n *corev1.Node) { n.Status.Addresses[0].Address = "10.0.1.1" },
		func(n *corev1.Node) { n.Status.Conditions[0].Status = corev1.ConditionUnknown },
		func(n *corev1.Node) { now := metav1.Now(); n.DeletionTimestamp = &now },
	} {
		lost := n.DeepCopy()
		change(lost)
		if matchesHost(lost, l) {
			t.Fatal("accepted unavailable or replaced node")
		}
	}
}

func TestLostNodeReplacement(t *testing.T) {
	g, nodes := cluster()
	g.Spec.Placement.Replicas = 4
	owned := map[types.UID]*api.NektarAddressLease{}
	for i := range 4 {
		n := &nodes[i]
		owned[n.UID] = &api.NektarAddressLease{Spec: api.AddressLeaseSpec{NodeRef: api.NodeReference{Name: n.Name, UID: n.UID}, ApplianceOuterAddress: internalIP(n)}}
	}
	lost := owned[nodes[0].UID]
	nodes[0].UID = "new-uid"
	old := metav1.NewTime(time.Now().Add(-time.Minute))
	lost.Status.UnavailableSince = &old
	list := corev1.NodeList{Items: nodes}
	r := reconciler{}
	if _, err := r.observeHosts(t.Context(), &g, list.Items, nil, []*api.NektarAddressLease{lost}); err != nil || availableNodes(&list, owned) {
		t.Fatal(err)
	}
	chosen, err := selectNodes(&g, list.Items, owned, nil, nil)
	if err != nil || len(chosen) != 4 || len(owned) != 3 || !slices.Equal(g.Status.UnavailableNodes, []string{"node-0"}) {
		t.Fatal("failed to restore capacity", err)
	}
	for _, n := range chosen {
		if n.Name == lost.Spec.NodeRef.Name {
			t.Fatal("reused a quarantined hostname")
		}
	}
	if retiring, need := nextStep(chosen, owned, nil); retiring != nil || need != 1 {
		t.Fatal("recycled an incumbent")
	}
}

func TestInsufficientPlacementKeepsLivePeer(t *testing.T) {
	g, nodes := cluster()
	g.Spec.Placement.Replicas = 2
	n := &nodes[0]
	l := &api.NektarAddressLease{Spec: api.AddressLeaseSpec{
		NodeRef: api.NodeReference{Name: n.Name, UID: n.UID}, ApplianceOuterAddress: internalIP(n),
	}}
	for _, mode := range []string{"Fixed", "All"} {
		g.Spec.Placement.Mode = mode
		chosen, err := selectNodes(&g, nodes[:1], map[types.UID]*api.NektarAddressLease{n.UID: l}, nil, nil)
		if err == nil || len(chosen) != 1 || chosen[0] != n {
			t.Fatalf("%s: blocked placement lost the surviving peer", mode)
		}
		if initial, err := selectNodes(&g, nodes[:1], nil, nil, nil); err == nil || len(initial) != 0 {
			t.Fatalf("%s: admitted a new single-node Gateway", mode)
		}
	}
}

func TestReservedHostIdentity(t *testing.T) {
	g, nodes := cluster()
	leases := []api.NektarAddressLease{{Spec: api.AddressLeaseSpec{
		Scope: "tgw-a", NodeRef: api.NodeReference{Name: nodes[0].Name, UID: "lost"}, ApplianceOuterAddress: internalIP(&nodes[1]),
	}}}
	occupied := occupiedNodes(nodes, leases, gatewayRef(&g), "tgw-a")
	if len(occupied) != 2 || !occupied[nodes[0].UID] || !occupied[nodes[1].UID] {
		t.Fatal("reused a reserved host or outer address")
	}
	if occupiedNodes(nodes, leases, gatewayRef(&g), "tgw-b")[nodes[1].UID] {
		t.Fatal("reserved address outside its TGW")
	}
}

func TestAgentAvailability(t *testing.T) {
	l := &api.NektarAddressLease{}
	tu := &api.NektarTunnel{}
	tu.Spec.DesiredState = "Present"
	tu.CreationTimestamp = metav1.Now()
	if failedPath(l, tu) {
		t.Fatal("no startup grace")
	}
	expired := metav1.NewTime(time.Now().Add(-2 * time.Minute))
	tu.CreationTimestamp = expired
	if !failedPath(l, tu) {
		t.Fatal("indefinite startup grace")
	}
	tu.Status.Conditions = []metav1.Condition{{Type: "HostObserved", Status: metav1.ConditionTrue}, {Type: "CiliumAttached", Status: metav1.ConditionTrue}}
	l.Status.Published = true
	if !failedPath(l, tu) {
		t.Fatal("kept a published path without an Agent heartbeat")
	}
	l.Status.Published = false
	now := metav1.Now()
	tu.Status.LastChecked = &now
	tu.Status.Conditions[0].Status = metav1.ConditionFalse
	if !failedPath(l, tu) {
		t.Fatal("ignored persistent initial conflict")
	}
	tu.Status.Conditions[0].Status = metav1.ConditionTrue
	if failedPath(l, tu) {
		t.Fatal("ignored recovery")
	}
	tu.Status.LastChecked = &expired
	if !failedPath(l, tu) {
		t.Fatal("ignored expired heartbeat on a Ready node")
	}
	tu.Spec.AssignmentGeneration++
	if failedPath(l, tu) {
		t.Fatal("stale generation displaced a live peer")
	}
}
