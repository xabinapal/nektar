package controller

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	"github.com/dvzrio/nektar/internal/allocator"
	"github.com/dvzrio/nektar/internal/aws/tgwconnect"
	"github.com/dvzrio/nektar/internal/cilium"
	"github.com/dvzrio/nektar/internal/services"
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

func place(g *api.NektarGateway, nodes []corev1.Node, owned map[types.UID]*api.NektarAddressLease, blocked map[types.UID]error, rows []services.Resolved) ([]*corev1.Node, error) {
	matches, err := matchingNodes(g, nodes, owned)
	if err != nil {
		return nil, err
	}
	return selectNodes(g, matches, owned, blocked, rows, nil, nil)
}

func TestPlacement(t *testing.T) {
	g, nodes := cluster()
	owned := make(map[types.UID]*api.NektarAddressLease)
	selectNames := func(want int) []string {
		t.Helper()
		chosen, err := place(&g, nodes, owned, nil, nil)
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
	if _, err := place(&g, nodes, owned, nil, nil); err == nil {
		t.Fatal("retired an unavailable gateway")
	}
}

func TestOtherGatewayReservations(t *testing.T) {
	g, nodes := cluster()
	nodes = nodes[:4]
	g.Spec.Placement.Replicas = 2
	occupied := map[types.UID]error{nodes[0].UID: errPlacement, nodes[1].UID: errPlacement}
	chosen, err := place(&g, nodes, nil, occupied, nil)
	if err != nil || len(chosen) != 2 || occupied[chosen[0].UID] != nil || occupied[chosen[1].UID] != nil {
		t.Fatalf("did not choose the two free nodes: %v", err)
	}
	g.Spec.Placement.Mode = "All"
	if _, err := place(&g, nodes, nil, occupied, nil); !errors.Is(err, errPlacement) || g.Status.Desired != 4 {
		t.Fatal("silently narrowed All")
	}
	g.Spec.Placement.Mode = "Fixed"
	if _, err := place(&g, nodes[:3], nil, occupied, nil); err == nil {
		t.Fatal("accepted insufficient free nodes")
	}
}

func TestRollbackGrowth(t *testing.T) {
	g, nodes := cluster()
	nodes = nodes[:3]
	g.Spec.Placement.Replicas = 2
	owned := make(map[types.UID]*api.NektarAddressLease)
	for i := range nodes {
		n := &nodes[i]
		n.Labels[corev1.LabelTopologyZone] = "same"
		owned[n.UID] = &api.NektarAddressLease{Spec: api.AddressLeaseSpec{
			NodeRef: api.NodeReference{Name: n.Name, UID: n.UID}, ApplianceOuterAddress: internalIP(n),
		}, Status: api.AddressLeaseStatus{ConnectPeerID: n.Name}}
	}
	for _, l := range owned {
		l.Status.ConnectPeerID = ""
		pair, err := place(&g, nodes, owned, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if drop, _, need := nextStep(pair, owned, nil); drop != l || need != 0 {
			t.Fatal("rolled back a working peer instead of the rejected create")
		}
		l.Status.ConnectPeerID = l.Spec.NodeRef.Name
	}

	// Same-sized swap with no spare. Only a definitely unused reservation
	// can be released without a replacement.
	delete(owned, nodes[2].UID)
	old := owned[nodes[0].UID]
	old.Status.ConnectPeerID = ""
	pair := []*corev1.Node{&nodes[1], &nodes[2]}
	if drop, _, need := nextStep(pair, owned, nil); drop != old || need != 0 {
		t.Fatal("kept the rejected reservation during a swap")
	}
	old.Status.Creating = true
	if drop, _, need := nextStep(pair, owned, nil); drop != nil || need != 1 {
		t.Fatal("released a pending create")
	}
}

func sharedInventory(scope string) *tgwconnect.Inventory {
	return &tgwconnect.Inventory{Scope: scope, VPCID: "vpc", Underlays: map[string][]netip.Prefix{
		"account/region/a": {netip.MustParsePrefix("10.30.0.0/24")},
		"account/region/b": {netip.MustParsePrefix("10.50.0.0/24")},
	}}
}

func TestFixedSpare(t *testing.T) {
	g, nodes := cluster()
	g.Spec.Placement.Mode, g.Spec.Placement.Replicas = "Fixed", 3
	g.Spec.AWS.TransitGatewayConnect.InsidePool = "169.254.0.0/27"
	g.Spec.ReturnCIDRs = api.IPv4Networks{"10.20.0.0/16"}
	nodes[3].Labels[corev1.LabelTopologyZone] = nodes[2].Labels[corev1.LabelTopologyZone]
	inv := sharedInventory("account/region/b")
	owned := make(map[types.UID]*api.NektarAddressLease)
	var leases []api.NektarAddressLease
	for i, block := range []string{"169.254.0.8/29", "169.254.0.16/29"} {
		l := &api.NektarAddressLease{Spec: reservation(&g, &nodes[i], inv)}
		l.Spec.InsideCIDR = block
		l.Status.ConnectPeerID = "peer-" + nodes[i].Name
		owned[nodes[i].UID] = l
		leases = append(leases, *l)
	}
	matches, err := matchingNodes(&g, nodes[:4], owned)
	if err != nil {
		t.Fatal(err)
	}
	next := func() (*api.NektarAddressLease, error) {
		t.Helper()
		chosen, err := selectNodes(&g, matches, owned, nil, nil, inv, leases)
		if err != nil {
			t.Fatal(err)
		}
		_, successors, need := nextStep(chosen, owned, nil)
		return nextLease(&g, successors, leases, inv, need)
	}
	first, err := next()
	if err != nil {
		t.Fatal(err)
	}
	foreign := *first
	foreign.Spec.Scope, foreign.Spec.GatewayRef.UID = "account/region/a", "other"
	foreign.Spec.TransitGatewayCIDRs = inv.OuterCIDRs(foreign.Spec.Scope)
	foreign.Spec.ReturnCIDRs = api.IPv4Networks{"10.40.0.0/16"}
	leases = append(leases, foreign)
	spare, err := next()
	if err != nil || spare.Spec.NodeRef == first.Spec.NodeRef || spare.Spec.InsideCIDR != "169.254.0.24/29" {
		t.Fatalf("missed feasible spare: %+v %v", spare, err)
	}
	used := *spare
	used.Spec.NodeRef = api.NodeReference{Name: "unrelated", UID: "other"}
	leases = append(leases, used)
	if _, err := next(); !errors.Is(err, allocator.ErrExhausted) {
		t.Fatalf("accepted a full pool: %v", err)
	}
}

func TestHostEligibility(t *testing.T) {
	g, nodes := cluster()
	g.Spec.Placement.Mode = "All"
	n := &nodes[0]
	l := &api.NektarAddressLease{Spec: api.AddressLeaseSpec{NodeRef: api.NodeReference{Name: n.Name, UID: n.UID}, ApplianceOuterAddress: internalIP(n)}}
	n.Spec.Unschedulable = true
	chosen, err := place(&g, nodes, nil, nil, nil)
	if err != nil || len(chosen) != 9 || slices.Contains(chosen, n) {
		t.Fatal("assigned a new peer on a cordoned node")
	}
	chosen, err = place(&g, nodes, map[types.UID]*api.NektarAddressLease{n.UID: l}, nil, nil)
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
	if _, err := r.observeHosts(t.Context(), &g, list.Items, nil, []*api.NektarAddressLease{lost}); err != nil || quarantine(owned) {
		t.Fatal(err)
	}
	conflict := reservationConflict(api.AddressLeaseSpec{NodeRef: api.NodeReference{Name: nodes[0].Name, UID: nodes[0].UID}, ApplianceOuterAddress: internalIP(&nodes[0])}, nil, []api.NektarAddressLease{*lost}, nil)
	blocked := map[types.UID]error{nodes[0].UID: conflict}
	chosen, err := place(&g, list.Items, owned, blocked, nil)
	if err != nil || len(chosen) != 4 || len(owned) != 3 || !slices.Equal(g.Status.UnavailableNodes, []string{"node-0"}) {
		t.Fatal("failed to restore capacity", err)
	}
	for _, n := range chosen {
		if n.Name == lost.Spec.NodeRef.Name {
			t.Fatal("reused a quarantined hostname")
		}
	}
	if retiring, _, need := nextStep(chosen, owned, nil); retiring != nil || need != 1 {
		t.Fatal("recycled an incumbent")
	}
	g.Spec.Placement.Mode = "All"
	if keep, err := place(&g, list.Items, owned, blocked, nil); !errors.Is(err, errPlacement) || g.Status.Desired != 10 || len(keep) != 3 {
		t.Fatalf("quarantine reduced demand to %d, kept %d: %v", g.Status.Desired, len(keep), err)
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
		chosen, err := place(&g, nodes[:1], map[types.UID]*api.NektarAddressLease{n.UID: l}, nil, nil)
		if err == nil || len(chosen) != 1 || chosen[0] != n {
			t.Fatalf("%s: blocked placement lost the surviving peer", mode)
		}
		if initial, err := place(&g, nodes[:1], nil, nil, nil); err == nil || len(initial) != 0 {
			t.Fatalf("%s: admitted a new single-node Gateway", mode)
		}
	}
}

func sharedHost() (api.AddressLeaseSpec, api.AddressLeaseSpec) {
	a := api.AddressLeaseSpec{
		Scope: "account/region/a", VPCID: "vpc", GatewayRef: api.GatewayReference{UID: "a"},
		NodeRef: api.NodeReference{Name: "node", UID: "1"}, ApplianceOuterAddress: "10.10.0.1",
		TransitGatewayCIDRs: api.IPv4Networks{"10.30.0.0/24"}, ReturnCIDRs: api.IPv4Networks{"10.20.0.0/16"}, InsideCIDR: "169.254.10.0/29",
	}
	b := a
	b.Scope = "account/region/b"
	b.GatewayRef.UID = "b"
	b.TransitGatewayCIDRs = api.IPv4Networks{"10.50.0.0/24"}
	b.ReturnCIDRs = api.IPv4Networks{"10.40.0.0/16"}
	b.InsideCIDR = "169.254.10.8/29"
	return a, b
}

func TestSharedHostReservations(t *testing.T) {
	a, b := sharedHost()
	if err := incompatible(a, b, nil); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*api.AddressLeaseSpec){
		"duplicate owner":     func(x *api.AddressLeaseSpec) { x.GatewayRef = a.GatewayRef },
		"same TGW":            func(x *api.AddressLeaseSpec) { x.Scope = a.Scope },
		"account":             func(x *api.AddressLeaseSpec) { x.Scope = "other/region/tgw-b" },
		"region":              func(x *api.AddressLeaseSpec) { x.Scope = "account/other/tgw-b" },
		"VPC":                 func(x *api.AddressLeaseSpec) { x.VPCID = "vpc-87654321" },
		"reused name":         func(x *api.AddressLeaseSpec) { x.NodeRef.UID = "2"; x.ApplianceOuterAddress = "10.10.0.2" },
		"reused primary":      func(x *api.AddressLeaseSpec) { x.NodeRef = api.NodeReference{Name: "other", UID: "2"} },
		"changed primary":     func(x *api.AddressLeaseSpec) { x.ApplianceOuterAddress = "10.10.0.2" },
		"inside":              func(x *api.AddressLeaseSpec) { x.InsideCIDR = a.InsideCIDR },
		"inside return":       func(x *api.AddressLeaseSpec) { x.ReturnCIDRs = api.IPv4Networks{"169.254.10.0/28"} },
		"overlapping returns": func(x *api.AddressLeaseSpec) { x.ReturnCIDRs = api.IPv4Networks{"10.20.1.0/24"} },
		"matching returns":    func(x *api.AddressLeaseSpec) { x.ReturnCIDRs = a.ReturnCIDRs },
		"remote endpoint":     func(x *api.AddressLeaseSpec) { x.ReturnCIDRs = a.TransitGatewayCIDRs },
		"local endpoint":      func(x *api.AddressLeaseSpec) { x.ReturnCIDRs = api.IPv4Networks{"10.10.0.0/16"} },
		"outer":               func(x *api.AddressLeaseSpec) { x.TransitGatewayCIDRs = a.TransitGatewayCIDRs },
	} {
		c := b
		change(&c)
		if incompatible(a, c, nil) == nil || incompatible(c, a, nil) == nil {
			t.Errorf("%s allowed sharing", name)
		}
	}
	b.NodeRef = api.NodeReference{Name: "other", UID: "2"}
	b.ApplianceOuterAddress = "10.10.0.2"
	b.InsideCIDR = a.InsideCIDR
	if err := incompatible(a, b, nil); err != nil {
		t.Fatalf("unrelated node: %v", err)
	}
}

func TestTransitGatewayCIDRChanges(t *testing.T) {
	var a, b api.NektarAddressLease
	a.Spec, b.Spec = sharedHost()
	a.UID, b.UID = "lease-a", "lease-b"
	a.Status = api.AddressLeaseStatus{ConnectPeerID: "peer-a", TransitGatewayOuterAddress: "10.30.0.1"}
	b.Spec.TransitGatewayCIDRs = api.IPv4Networks{"10.50.0.0/24", "10.20.1.0/24"}
	b.Status = api.AddressLeaseStatus{ConnectPeerID: "peer-b", TransitGatewayOuterAddress: "10.50.0.1"}

	// A gained a block. B released an unused block before A started routing to it.
	inv := sharedInventory(a.Spec.Scope)
	inv.Underlays[a.Spec.Scope] = append(inv.Underlays[a.Spec.Scope], netip.MustParsePrefix("10.31.0.0/24"))
	check := func(inventory *tgwconnect.Inventory, expected error) {
		t.Helper()
		want := a.Spec
		if inventory != nil {
			want.TransitGatewayCIDRs = inventory.OuterCIDRs(a.Spec.Scope)
		}
		if err := reservationConflict(want, &a, []api.NektarAddressLease{b}, inventory); !errors.Is(err, expected) {
			t.Fatalf("expected %v, got %v", expected, err)
		}
	}
	check(nil, nil) // Local revocation pass.
	check(inv, nil)
	delete(inv.Underlays, b.Spec.Scope)
	check(inv, errPending) // A new holder appeared after discovery.
	inv.Underlays[b.Spec.Scope] = []netip.Prefix{netip.MustParsePrefix("10.50.0.0/24"), netip.MustParsePrefix("10.31.0.0/24")}
	check(inv, errRoutes)
	inv.Underlays[a.Spec.Scope] = []netip.Prefix{netip.MustParsePrefix("10.32.0.0/24")}
	check(inv, errTransport)
	b.Status = api.AddressLeaseStatus{Creating: true}
	check(nil, errRoutes)
}

func TestPendingInstanceCapacity(t *testing.T) {
	next := api.AddressLeaseSpec{
		Scope: "a/r/next", VPCID: "vpc", NodeRef: api.NodeReference{Name: "node", UID: "node"},
		ApplianceOuterAddress: "10.10.0.1", ReturnCIDRs: api.IPv4Networks{"10.20.0.0/16"},
		TransitGatewayCIDRs: api.IPv4Networks{"10.30.0.0/24"},
	}
	var leases []api.NektarAddressLease
	for i := range cilium.MaxInstances {
		s := next
		s.Scope = fmt.Sprintf("a/r/%d", i)
		s.GatewayRef.UID = types.UID(fmt.Sprint(i))
		s.ReturnCIDRs = api.IPv4Networks{fmt.Sprintf("10.40.%d.0/24", i)}
		s.TransitGatewayCIDRs = api.IPv4Networks{fmt.Sprintf("10.50.%d.0/24", i)}
		leases = append(leases, api.NektarAddressLease{Spec: s})
	}
	if err := reservationConflict(next, nil, leases[:len(leases)-1], nil); err != nil {
		t.Fatal(err)
	}
	if err := reservationConflict(next, nil, leases, nil); !errors.Is(err, cilium.ErrConflict) {
		t.Fatalf("reserved more instances than Cilium can serve: %v", err)
	}
}

func TestCompetingReservations(t *testing.T) {
	a := api.NektarAddressLease{ObjectMeta: metav1.ObjectMeta{UID: "a", CreationTimestamp: metav1.Now()}}
	b := a
	b.UID = "b"
	check := func(winner, loser *api.NektarAddressLease) {
		t.Helper()
		leases := []api.NektarAddressLease{*winner, *loser}
		want := errPending
		if claimed(winner) {
			want = nil
		}
		release := reservationConflict(loser.Spec, loser, leases, nil)
		if release == nil || errors.Is(release, errPending) {
			t.Fatalf("did not release %s before %s", loser.UID, winner.UID)
		}
		for _, draining := range []bool{false, true} {
			leases[1].Status.Draining = draining
			if !errors.Is(reservationConflict(winner.Spec, winner, leases, nil), want) {
				t.Fatalf("did not preserve %s while draining %s", winner.UID, loser.UID)
			}
		}
		if reservationConflict(winner.Spec, winner, leases[:1], nil) != nil {
			t.Fatal("blocked surviving reservation")
		}
	}
	check(&a, &b)
	a.CreationTimestamp = metav1.NewTime(b.CreationTimestamp.Add(time.Second))
	check(&b, &a)
	a.Status.Creating = true
	check(&a, &b)
	b.Status.ConnectPeerID = "peer-b"
	leases := []api.NektarAddressLease{a, b}
	if reservationConflict(a.Spec, &a, leases, nil) == nil || reservationConflict(b.Spec, &b, leases, nil) == nil {
		t.Fatal("allowed conflicting live claims")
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
