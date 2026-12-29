package services

import (
	"slices"
	"testing"

	api "github.com/dvzrio/nektar/api/v1alpha1"

	corev1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func intent() *api.GatewayServices {
	return &api.GatewayServices{Namespaces: []string{"a", "b"}, Addresses: []string{"ClusterIP", "LoadBalancerIP"}, Selector: metav1.LabelSelector{MatchLabels: map[string]string{"expose": "yes"}}}
}

func resolve(t *testing.T, all []corev1.Service, endpoints []discovery.EndpointSlice) []Resolved {
	t.Helper()
	rows, err := Resolve(all, intent(), "")
	if err != nil {
		t.Fatal(err)
	}
	Endpoints(rows, endpoints)
	return rows
}

func TestServiceEndpoints(t *testing.T) {
	lb := corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "local", Namespace: "a", UID: "local", Labels: map[string]string{"expose": "yes"}}, Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer, ExternalTrafficPolicy: "Local"}}
	lb.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "198.51.100.10"}, {IP: "2001:db8::1"}, {Hostname: "host"}}
	other := *lb.DeepCopy()
	other.Spec.LoadBalancerClass = new("other")
	cluster := *lb.DeepCopy()
	cluster.Name, cluster.UID, cluster.Spec.ExternalTrafficPolicy = "cluster", "cluster", "Cluster"
	cluster.Status.LoadBalancer.Ingress[0].IP = "198.51.100.11"
	eps := discovery.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Labels: map[string]string{discovery.LabelServiceName: "local"}}, AddressType: "IPv4"}
	for _, name := range []string{"up", "down", "draining"} {
		eps.Endpoints = append(eps.Endpoints, discovery.Endpoint{Addresses: []string{"10.0.0.1"}, NodeName: &name})
	}
	eps.Endpoints[1].Conditions.Ready = new(false)
	eps.Endpoints[2].Conditions.Terminating = new(true)
	copy := eps.DeepCopy()
	copy.Labels[discovery.LabelServiceName] = "cluster"
	result := resolve(t, []corev1.Service{lb, {}, other, cluster}, []discovery.EndpointSlice{eps, eps, *copy})
	if len(result) != 2 || !result[0].Eligible("any") || len(result[1].IPv4) != 1 || !result[1].Eligible("up") || result[1].Eligible("down") || result[1].Eligible("draining") {
		t.Fatalf("unexpected eligibility: %+v", result)
	}
	for _, policy := range []corev1.ServiceExternalTrafficPolicy{"Local", "Cluster"} {
		lb.UID = "current"
		lb.Spec.ExternalTrafficPolicy = policy
		for _, uid := range []types.UID{"old", "current"} {
			eps.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Service", Name: lb.Name, UID: uid}}
			got := resolve(t, []corev1.Service{lb}, []discovery.EndpointSlice{eps})[0]
			if got.Eligible("up") != (uid == lb.UID) {
				t.Errorf("%s owner %s", policy, uid)
			}
		}
	}
}

func TestResolveSameNameInTwoNamespaces(t *testing.T) {
	a := corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "a", UID: "a", Labels: map[string]string{"expose": "yes"}}, Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer}}
	a.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "192.0.2.1"}}
	b := *a.DeepCopy()
	b.Namespace, b.UID = "b", "b"
	b.Status.LoadBalancer.Ingress[0].IP = "192.0.2.2"
	slice := discovery.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Namespace: "a", Labels: map[string]string{discovery.LabelServiceName: "api"}},
		AddressType: discovery.AddressTypeIPv4,
		Endpoints:   []discovery.Endpoint{{Addresses: []string{"10.0.0.1"}}},
	}
	got := resolve(t, []corev1.Service{b, a}, []discovery.EndpointSlice{slice})
	if len(got) != 2 || got[0].UID != a.UID || got[1].UID != b.UID || !got[0].Eligible("node") || got[1].Eligible("node") {
		t.Fatalf("crossed Service identities: %+v", got)
	}
}

func ordinary() corev1.Service {
	return corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "api", UID: "current", Labels: map[string]string{"expose": "yes"}},
		Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, ClusterIP: "10.96.1.1"},
	}
}

func TestFrontends(t *testing.T) {
	s := ordinary()
	s.Spec.ClusterIPs = []string{"2001:db8::1", "10.96.1.2"}
	s.Spec.InternalTrafficPolicy = new(corev1.ServiceInternalTrafficPolicyLocal)
	s.Spec.ExternalTrafficPolicy = "Cluster"
	lb := ordinary()
	lb.Name, lb.UID, lb.Spec.Type = "ingress", "ingress", corev1.ServiceTypeLoadBalancer
	lb.Spec.LoadBalancerClass = new("io.cilium/bgp-control-plane")
	lb.Spec.InternalTrafficPolicy = new(corev1.ServiceInternalTrafficPolicyLocal)
	lb.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{
		{IP: "192.0.2.2"}, {IP: "192.0.2.1", IPMode: new(corev1.LoadBalancerIPModeVIP)},
		{IP: "192.0.2.3", IPMode: new(corev1.LoadBalancerIPModeProxy)}, {IP: "192.0.2.2"}, {Hostname: "api"},
	}
	got, err := Resolve([]corev1.Service{lb, s}, intent(), "ExternalClusterIPDisabled")
	if err != nil || len(got) != 2 || got[0].Policy != "Local" || got[0].Blocked != "ExternalClusterIPDisabled" ||
		!slices.Equal(got[0].IPv4, []string{"10.96.1.2"}) || got[1].Policy != "Cluster" || got[1].Blocked != "" ||
		!slices.Equal(got[1].IPv4, []string{"192.0.2.1", "192.0.2.2"}) {
		t.Fatalf("frontends %+v: %v", got, err)
	}
	for _, k := range []string{"lbipam.cilium.io/sharing-key", "io.cilium/lb-ipam-sharing-key"} {
		lb.Annotations = map[string]string{k: "group"}
		if got := resolve(t, []corev1.Service{lb}, nil); len(got) != 1 || got[0].Blocked != "SharedAddress" {
			t.Fatalf("accepted %s", k)
		}
	}
}

func TestSelectionAndConflictingClaims(t *testing.T) {
	s := ordinary()
	s.Spec.ExternalIPs = []string{s.Spec.ClusterIP}
	if got := resolve(t, []corev1.Service{s}, nil); len(got) != 1 || got[0].Policy != "Cluster" || got[0].Blocked != "" || got[0].Eligible("edge") {
		t.Fatal(got)
	}
	for name, change := range map[string]func(*corev1.Service){
		"node port":     func(s *corev1.Service) { s.Spec.Type = corev1.ServiceTypeNodePort },
		"external name": func(s *corev1.Service) { s.Spec.Type = corev1.ServiceTypeExternalName },
		"headless":      func(s *corev1.Service) { s.Spec.ClusterIP = corev1.ClusterIPNone },
		"out of scope":  func(s *corev1.Service) { s.Namespace = "other" },
		"opt out":       func(s *corev1.Service) { s.Labels = nil },
		"deleting":      func(s *corev1.Service) { now := metav1.Now(); s.DeletionTimestamp = &now },
	} {
		copy := s.DeepCopy()
		change(copy)
		if got := resolve(t, []corev1.Service{*copy}, nil); len(got) != 0 {
			t.Errorf("%s unexpectedly selected", name)
		}
	}
	for _, key := range []string{"service.cilium.io/node-selector", "service.cilium.io/node", "service.cilium.io/type"} {
		s.Annotations = map[string]string{key: "LoadBalancer"}
		if got := resolve(t, []corev1.Service{s}, nil); got[0].Blocked != "UnsupportedFrontend" {
			t.Error(key)
		}
	}
	s.Annotations = nil
	other := ordinary()
	other.UID, other.Namespace = "other", "denied"
	now := metav1.Now()
	other.DeletionTimestamp = &now
	for _, kind := range []string{"cluster", "external", "ingress"} {
		switch kind {
		case "external":
			other.Spec.ClusterIP = ""
			other.Spec.ExternalIPs = []string{s.Spec.ClusterIP}
		case "ingress":
			other.Spec.ExternalIPs = nil
			other.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: s.Spec.ClusterIP}}
		}
		got := resolve(t, []corev1.Service{other, s}, nil)
		if len(got) != 1 || got[0].Blocked != "SharedAddress" {
			t.Errorf("%s collision: %+v", kind, got)
		}
	}
}
