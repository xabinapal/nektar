package controller

import (
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

func TestAdvertisementScope(t *testing.T) {
	g := &api.NektarGateway{}
	g.Namespace = "one"
	g.Spec.Services = &api.GatewayServices{Selector: metav1.LabelSelector{MatchLabels: map[string]string{"expose": "yes"}}}
	g.Spec.Services.Selector.MatchExpressions = []metav1.LabelSelectorRequirement{{Key: "io.kubernetes.service.name", Operator: "In", Values: []string{"echo", "other", "unknown"}}}
	spec, err := serviceSpec(g, []string{"echo", "other"})
	if err != nil {
		t.Fatal(err)
	}
	u := cilium(advertisement, "test")
	u.Object["spec"] = spec
	if !reflect.DeepEqual(admitted(u), map[string]bool{"echo": true, "other": true}) || admitted(nil) != nil {
		t.Fatal("lost prior Service admission")
	}
	ad := spec["advertisements"].([]any)[0].(object)
	if ad["advertisementType"] != "Service" || !reflect.DeepEqual(ad["service"], object{"addresses": []any{"LoadBalancerIP"}}) {
		t.Fatal(ad)
	}
	var selector metav1.LabelSelector
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(ad["selector"].(object), &selector); err != nil {
		t.Fatal(err)
	}
	sel, err := metav1.LabelSelectorAsSelector(&selector)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		ns, name, expose string
		want             bool
	}{
		{"one", "echo", "yes", true}, {"one", "other", "yes", true}, {"two", "echo", "yes", false},
		{"one", "unknown", "yes", false}, {"one", "echo", "no", false},
	} {
		if test.want != sel.Matches(labels.Set{"io.kubernetes.service.namespace": test.ns, "io.kubernetes.service.name": test.name, "expose": test.expose}) {
			t.Errorf("unexpected publication for %+v", test)
		}
	}
}

func TestSessionIdentity(t *testing.T) {
	l := &api.NektarAddressLease{}
	l.UID = "lease"
	tunnel := &api.NektarTunnel{}
	tunnel.Spec.BGP = api.TunnelBGP{LocalASN: 65010, RemoteASN: 64512}
	tunnel.Spec.GRE.RemoteAddresses = []string{"169.254.100.2", "169.254.100.3"}
	node := cilium(nodeConfig, "edge")
	status := clusterSpec(l, "edge", tunnel)
	node.Object["status"] = status
	instance := status["bgpInstances"].([]any)[0].(object)
	peers := instance["peers"].([]any)
	for _, p := range peers {
		p.(object)["peeringState"] = "established"
		p.(object)["routeCount"] = []any{object{"afi": "ipv4", "safi": "unicast", "advertised": int64(1)}}
	}
	check := func(sessions int, matched bool) {
		t.Helper()
		got := observe(node, l, tunnel, 1)
		if len(got.Established) != sessions || got.RoutesMatched != matched {
			t.Fatalf("unexpected status %+v", got)
		}
	}
	check(2, true)
	peers[0].(object)["peerASN"] = int64(123)
	check(1, true)
	peers[1].(object)["routeCount"] = nil
	check(1, false)
	peers[1].(object)["peeringState"] = "idle"
	check(0, false)
	peers[1].(object)["peeringState"] = "established"
	instance["name"] = "old"
	check(0, false)
}

func TestCoverageNeedsIndependentPeers(t *testing.T) {
	var g api.NektarGateway
	g.Status.Services = []api.ServiceStatus{{Name: "echo", Eligible: 2, ConfiguredPaths: 1}, {Name: "other", Eligible: 0, Reason: "NoEligibleGateway"}}
	updatePublication(&g, nil)
	if g.Status.Services[0].Reason != "SinglePath" || g.Status.Conditions[0].Reason != "NoEligibleGateway" {
		t.Fatal(g.Status)
	}
	g.Status.Services = g.Status.Services[:1]
	g.Status.Services[0].ConfiguredPaths = 2
	updatePublication(&g, nil)
	if g.Status.Conditions[0].Status != metav1.ConditionTrue {
		t.Fatal(g.Status)
	}
}
