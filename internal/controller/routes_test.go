package controller

import (
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	"github.com/dvzrio/nektar/internal/aws/tgwconnect"
)

func TestLiveRouteCounts(t *testing.T) {
	var spec api.TunnelSpec
	spec.BGP = api.TunnelBGP{LocalASN: 65010, RemoteASN: 64512}
	spec.GRE.RemoteAddresses = []string{"169.254.100.2", "169.254.100.3"}
	const metric = "cilium_bgp_control_plane_advertised_routes"
	sample := func(last, count int) string {
		return fmt.Sprintf("%s{instance_name=\"peer\",neighbor=\"169.254.100.%d:179\",local_asn=\"65010\",neighbor_asn=\"64512\",afi=\"ipv4\",safi=\"unicast\"} %d\n", metric, last, count)
	}
	empty := sample(2, 0) + sample(3, 0)
	for _, tc := range []struct {
		samples string
		want    int32
		ok      bool
	}{
		{empty, 0, true}, {sample(2, 1) + sample(3, 1), 1, true},
		{"", 0, false}, {sample(2, 0), 0, false}, {sample(2, 0) + sample(2, 0), 0, false},
		{sample(2, 0) + sample(3, 1), 0, false}, {sample(2, 0) + sample(4, 0), 0, false},
		{strings.ReplaceAll(empty, "peer", "old"), 0, false}, {strings.ReplaceAll(empty, "64512", "123"), 0, false},
		{strings.ReplaceAll(empty, "ipv4", "ipv6"), 0, false}, {empty, 1, false},
	} {
		r := strings.NewReader("# TYPE " + metric + " gauge\n" + tc.samples)
		if err := checkRoutes(r, "peer", spec, tc.want); (err == nil) != tc.ok {
			t.Errorf("expected %d, samples %s: %v", tc.want, tc.samples, err)
		}
	}
}

func TestRollingReplacement(t *testing.T) {
	_, nodes := cluster()
	want := []*corev1.Node{&nodes[2], &nodes[3]}
	owned := map[types.UID]*api.NektarAddressLease{}
	add := func(i int) {
		n := nodes[i]
		owned[n.UID] = &api.NektarAddressLease{Spec: api.AddressLeaseSpec{NodeRef: api.NodeReference{Name: n.Name, UID: n.UID}}}
	}
	check := func(retire *api.NektarAddressLease, need int, services ...service) {
		t.Helper()
		if got, n := nextStep(want, owned, services); got != retire || n != need {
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
	g.Spec.AWS.InsidePool = "169.254.0.0/27" // Three usable /29s.
	inv := &tgwconnect.Inventory{Scope: "test"}
	services := []service{localService(0, 3), localService(1, 3), localService(2)}
	for _, first := range []int{2, 3} {
		want := []*corev1.Node{&nodes[first], &nodes[5-first]}
		owned := map[types.UID]*api.NektarAddressLease{}
		for i, cidr := range []string{"169.254.0.8/29", "169.254.0.16/29"} {
			n := nodes[i]
			owned[n.UID] = &api.NektarAddressLease{Spec: api.AddressLeaseSpec{
				Scope: inv.Scope, InsideCIDR: cidr, NodeRef: api.NodeReference{Name: n.Name, UID: n.UID},
			}}
		}
		for range 4 {
			retire, need := nextStep(want, owned, services)
			if retire != nil {
				if owned[nodes[3].UID] == nil {
					t.Fatal("retired a live path before its successor")
				}
				delete(owned, retire.Spec.NodeRef.UID)
				continue
			}
			var leases []api.NektarAddressLease
			for _, l := range owned {
				leases = append(leases, *l)
			}
			next, err := nextLease(&g, want, owned, leases, inv, need)
			if err != nil || next == nil || need != 1 {
				t.Fatalf("first %d: cannot advance with one spare: %v", first, err)
			}
			owned[next.Spec.NodeRef.UID] = next
		}
		if len(owned) != 2 || owned[nodes[2].UID] == nil || owned[nodes[3].UID] == nil {
			t.Fatal("incomplete handoff")
		}
	}
}
