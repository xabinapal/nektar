package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	"github.com/dvzrio/nektar/internal/aws/tgwconnect"
	"github.com/dvzrio/nektar/internal/services"
)

func TestRollingReplacement(t *testing.T) {
	_, nodes := cluster()
	want := []*corev1.Node{&nodes[2], &nodes[3]}
	owned := map[types.UID]*api.NektarAddressLease{}
	add := func(i int) {
		n := nodes[i]
		owned[n.UID] = &api.NektarAddressLease{Spec: api.AddressLeaseSpec{NodeRef: api.NodeReference{Name: n.Name, UID: n.UID}}, Status: api.AddressLeaseStatus{ConnectPeerID: n.Name}}
	}
	check := func(retire *api.NektarAddressLease, need int, rows ...services.Resolved) {
		t.Helper()
		if got, _, n := nextStep(want, owned, rows); got != retire || n != need {
			t.Fatalf("unexpected step: retire %v, allocate %d", got, n)
		}
	}
	check(nil, 2)
	add(0)
	check(nil, 1) // One released slot suffices to restore the first successor.
	add(1)
	check(nil, 1)
	add(2)
	// Node 2 covers the second Local Service. Keep node 0 until 3 is ready.
	check(owned[nodes[1].UID], 0, localService(0, 3), localService(1, 2))
	check(nil, 1, localService(0, 3), localService(1, 3))
	delete(owned, nodes[1].UID)
	check(nil, 1)
	add(3)
	check(owned[nodes[0].UID], 0)
	delete(owned, nodes[0].UID)
	check(nil, 0)
}

func TestOneSpareHandoff(t *testing.T) {
	g, nodes := cluster()
	g.Spec.AWS.TransitGatewayConnect.InsidePool = "169.254.0.0/27" // Three usable /29s.
	g.Spec.ReturnCIDRs = api.IPv4Networks{"10.20.0.0/16"}
	inv := &tgwconnect.Inventory{Scope: "account/region/a", VPCID: "vpc"}
	for _, shared := range []bool{false, true} {
		for _, first := range []int{2, 3} {
			rows := []services.Resolved{localService(0, 3), localService(1, 3), localService(2)}
			var sibling []api.NektarAddressLease
			if shared {
				// Either successor unlocks a drain, but node 2 already uses the
				// last free /29 on another TGW.
				rows = []services.Resolved{localService(0, 2), localService(1, 3)}
				b := reservation(&g, &nodes[2], inv)
				b.Scope, b.GatewayRef.UID, b.InsideCIDR = "account/region/b", "other", "169.254.0.24/29"
				b.ReturnCIDRs = api.IPv4Networks{"10.40.0.0/16"}
				sibling = []api.NektarAddressLease{{Spec: b}}
			}
			want := []*corev1.Node{&nodes[first], &nodes[5-first]}
			owned := map[types.UID]*api.NektarAddressLease{}
			for i, cidr := range []string{"169.254.0.8/29", "169.254.0.16/29"} {
				n := nodes[i]
				owned[n.UID] = &api.NektarAddressLease{Spec: api.AddressLeaseSpec{
					Scope: inv.Scope, InsideCIDR: cidr, NodeRef: api.NodeReference{Name: n.Name, UID: n.UID},
				}, Status: api.AddressLeaseStatus{ConnectPeerID: n.Name}}
			}
			for range 4 {
				retire, successors, need := nextStep(want, owned, rows)
				if retire != nil {
					if owned[nodes[3].UID] == nil {
						t.Fatal("retired a live path before its successor")
					}
					delete(owned, retire.Spec.NodeRef.UID)
					continue
				}
				leases := sibling
				for _, l := range owned {
					leases = append(leases, *l)
				}
				next, err := nextLease(&g, successors, leases, inv, need)
				if err != nil || next == nil || need != 1 {
					t.Fatalf("first %d: cannot advance with one spare: %v", first, err)
				}
				next.Status.ConnectPeerID = next.Spec.NodeRef.Name
				owned[next.Spec.NodeRef.UID] = next
			}
			if len(owned) != 2 || owned[nodes[2].UID] == nil || owned[nodes[3].UID] == nil {
				t.Fatal("incomplete handoff")
			}
		}
	}
}
