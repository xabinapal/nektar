package controller

import (
	"fmt"
	"testing"
	"time"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	"github.com/dvzrio/nektar/internal/services"
	corev1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func localService(nodes ...int) services.Resolved {
	s := services.Resolved{Policy: "Local", IPv4: []string{"198.51.100.10"}, Ready: true, Local: map[string]bool{}}
	for _, i := range nodes {
		s.Local[fmt.Sprintf("node-%d", i)] = true
	}
	return s
}

func TestServicePlacement(t *testing.T) {
	g, nodes := cluster()
	g.Spec.Placement.Replicas = 4
	owned := map[types.UID]*api.NektarAddressLease{}
	for i := range 4 {
		n := &nodes[i]
		owned[n.UID] = &api.NektarAddressLease{Spec: api.AddressLeaseSpec{NodeRef: api.NodeReference{Name: n.Name, UID: n.UID}, ApplianceOuterAddress: internalIP(n)}}
	}
	plan := func(rows ...services.Resolved) {
		t.Helper()
		if _, err := selectNodes(&g, nodes, owned, nil, rows); err != nil {
			t.Fatal(err)
		}
	}
	moved := localService(5, 6, 7)
	plan(localService(0, 5))
	g.Status.Services[0].ConfiguredPaths = 1
	updatePublication(&g, nil)
	if g.Status.Services[0].Reason != "PlacementPending" {
		t.Fatal("lost placement reason on the surviving path", g.Status.Services)
	}
	plan(moved)
	if g.Status.PendingPlacement == nil || g.Status.Services[0].Eligible != 0 {
		t.Fatal("moved immediately")
	}
	plan(localService(0, 1))
	if g.Status.PendingPlacement != nil {
		t.Fatal("failed to cancel a transient move")
	}
	plan(moved)
	g.Status.PendingPlacement.Since = metav1.NewTime(time.Now().Add(-time.Minute))
	plan(moved)
	plan(moved) // Still draining the first lease on the next pass.
	if g.Status.Services[0].Eligible != 2 {
		t.Fatal("expected exactly two replacements")
	}
	clear(owned)
	plan(localService(0), localService(1), localService(2), localService(3), localService(4))
	missing := 0
	for _, s := range g.Status.Services {
		if s.Reason == "InsufficientPlacementCapacity" {
			missing++
		}
	}
	if missing != 1 {
		t.Fatalf("expected one uncovered Service, got %+v", g.Status.Services)
	}
	g.Spec.Placement.Replicas = 2
	// The most popular node (0) would strand one of the last two Services.
	plan(localService(0, 1), localService(0, 1), localService(0, 2), localService(0, 2), localService(1), localService(2))
	for _, s := range g.Status.Services {
		if s.Eligible != 1 {
			t.Fatal("missed a feasible cover")
		}
	}
	g.Spec.Placement.Mode, g.Spec.Placement.Replicas = "All", 0
	plan(moved)
	if g.Status.Services[0].Eligible != 3 || g.Status.Desired != 10 {
		t.Fatal("All narrowed gateway membership")
	}
	for i := range nodes[2:] {
		delete(nodes[i+2].Labels, "group")
	}
	plan(moved)
	if g.Status.Services[0].Reason != "NoEligibleGateway" {
		t.Fatal("ignored explicit selector")
	}
}

// Benchmark a changing Local endpoint across ten candidates. API and
// dataplane latency are measured separately in the Kind scenarios.
func BenchmarkLocalPlacement(b *testing.B) {
	for _, count := range []int{10, 100, 1000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			g, nodes := cluster()
			g.Spec.Placement.Replicas = 4
			svcs := make([]corev1.Service, count)
			endpoints := make([]discovery.EndpointSlice, count)
			for i := range svcs {
				s := &svcs[i]
				s.Name = fmt.Sprintf("svc-%04d", i)
				s.UID = types.UID(s.Name)
				s.Namespace = "team"
				s.Labels = map[string]string{"expose": "yes"}
				s.Spec.Type, s.Spec.ExternalTrafficPolicy = corev1.ServiceTypeLoadBalancer, "Local"
				s.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: fmt.Sprintf("198.18.%d.%d", i/256, i%256)}}
				e := &endpoints[i]
				e.Namespace = s.Namespace
				e.Labels = map[string]string{discovery.LabelServiceName: s.Name}
				e.AddressType = discovery.AddressTypeIPv4
				for j := range 3 {
					e.Endpoints = append(e.Endpoints, discovery.Endpoint{Addresses: []string{"10.244.0.1"}, NodeName: &nodes[(i+j)%len(nodes)].Name})
				}
			}
			intent := &api.GatewayServices{Namespaces: []string{"team"}, Addresses: []string{"LoadBalancerIP"}, Selector: metav1.LabelSelector{MatchLabels: map[string]string{"expose": "yes"}}}
			for i := 0; b.Loop(); i++ {
				endpoints[i%count].Endpoints[0].Conditions.Ready = new(i/count%2 == 1)
				rows, err := services.Resolve(svcs, intent, "")
				if err != nil {
					b.Fatal(err)
				}
				services.Endpoints(rows, endpoints)
				if _, err := selectNodes(&g, nodes, nil, nil, rows); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
