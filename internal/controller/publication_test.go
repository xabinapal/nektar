package controller

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	"github.com/dvzrio/nektar/internal/cilium"
	"github.com/dvzrio/nektar/internal/services"
)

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

func TestRetainGrants(t *testing.T) {
	apiKey := services.Key{Namespace: "payments", Name: "api", AddressType: "ClusterIP"}
	other := services.Key{Namespace: "orders", Name: "api", AddressType: "ClusterIP"}
	lb := services.Key{Namespace: "payments", Name: "web", AddressType: "LoadBalancerIP"}
	intent := &api.GatewayServices{Namespaces: []string{"payments"}, Addresses: []string{"ClusterIP", "LoadBalancerIP"}}
	row := services.Resolved{Key: apiKey, UID: "prior", IPv4: []string{"10.96.0.1"}, Policy: "Cluster", Ready: true}
	grants := cilium.Grants{apiKey: row.Fingerprint(), other: "orders", lb: "vip"}
	s := publication{listFailed: true, settings: cilium.Settings{"bpf-lb-external-clusterip": "true"}}
	if keep := s.retained(intent, "edge", grants); !maps.Equal(keep, cilium.Grants{apiKey: grants[apiKey], lb: "vip"}) {
		t.Fatal(keep)
	}
	s.settings = nil
	if keep := s.retained(intent, "edge", grants); !maps.Equal(keep, cilium.Grants{lb: "vip"}) {
		t.Fatal(keep)
	}
	s = publication{rows: []services.Resolved{row}}
	for _, change := range []func(*services.Resolved){
		func(r *services.Resolved) { r.UID = "recreated" },
		func(r *services.Resolved) { r.IPv4 = []string{"10.96.0.2"} },
		func(r *services.Resolved) { r.Policy = "Local"; r.Local = map[string]bool{"edge": true} },
		func(r *services.Resolved) { r.AddressType = "LoadBalancerIP" },
		func(r *services.Resolved) { r.Ready = false },
	} {
		s.rows[0] = row
		change(&s.rows[0])
		if keep := s.retained(intent, "edge", grants); len(keep) > 0 {
			t.Errorf("retained changed Service %+v", s.rows[0])
		}
	}
	row.Ready = false
	s = publication{rows: []services.Resolved{row}, unread: map[string]bool{"payments": true}}
	if keep := s.retained(intent, "edge", grants); !maps.Equal(keep, cilium.Grants{apiKey: grants[apiKey]}) {
		t.Fatal(keep)
	}
}

func TestMissingDevicePolicy(t *testing.T) {
	var g api.NektarGateway
	g.Spec.Services = &api.GatewayServices{Namespaces: []string{"apps"}, Addresses: []string{"LoadBalancerIP"},
		Selector: metav1.LabelSelector{MatchLabels: map[string]string{"publish": "yes"}}}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "api", Labels: g.Spec.Services.Selector.MatchLabels},
		Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer},
	}
	svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "192.0.2.1"}}
	endpoints := &discovery.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Namespace: svc.Namespace, Name: "slice", Labels: map[string]string{discovery.LabelServiceName: svc.Name}},
		AddressType: discovery.AddressTypeIPv4,
		Endpoints:   []discovery.Endpoint{{Addresses: []string{"10.0.0.1"}}},
	}
	c := fake.NewClientBuilder().WithObjects(svc, endpoints).Build()
	r := reconciler{reader: c, bgp: cilium.Client{Reader: c}, ciliumNamespace: "kube-system"}
	snapshot, err := r.services(t.Context(), &g)
	if !apierrors.IsNotFound(err) || len(snapshot.rows) != 1 || !snapshot.rows[0].Eligible("edge") {
		t.Fatalf("expected a missing policy and an eligible Service for grant review, got %v, %v", err, snapshot.rows)
	}
}

func TestSessionAdmission(t *testing.T) {
	a, b := services.Key{Name: "unchanged"}, services.Key{Name: "recreated"}
	previous := &cilium.Advertisement{Admitted: cilium.Grants{a: "a", b: "old"}}
	want := cilium.Grants{a: "a", b: "new", {Name: "additional"}: "c"}
	both := []string{"169.254.1.2", "169.254.1.3"}
	unchanged := cilium.Grants{a: "a"}
	for _, tc := range []struct {
		live, reported, remote []string
		source                 string
		grants                 cilium.Grants
	}{
		{nil, nil, nil, "", unchanged},
		{nil, nil, both, "TransitGateway", want},
		{nil, both[:1], both, "CiliumStatus", unchanged},
		{nil, both[:0], both, "CiliumStatus", nil},
		{both[:0], both, both, "CiliumMetrics", nil},
	} {
		up, source := sessions(tc.live, tc.reported, tc.remote)
		if got := admit(maps.Clone(want), previous, up); source != tc.source || !maps.Equal(got, tc.grants) {
			t.Errorf("got %s grants %v, want %s grants %v", source, got, tc.source, tc.grants)
		}
	}
}

func TestHandoff(t *testing.T) {
	status := api.BGPStatus{Node: "edge", Established: []string{"169.254.1.2", "169.254.1.3"}, ExpectedIPv4: 1}
	if err := checkHandoff(status, false, nil, cilium.Metrics{}); !errors.Is(err, cilium.ErrPending) {
		t.Fatal("retired before reading back the replacement grants")
	}
	if err := checkHandoff(status, true, nil, cilium.Metrics{Advertised: []int32{1, 0}}); !errors.Is(err, cilium.ErrObservation) {
		t.Fatal("ignored a missing route on one neighbor")
	}
	if err := checkHandoff(status, true, nil, cilium.Metrics{}); err != nil {
		t.Fatal(err)
	}
	if err := checkHandoff(status, true, []string{}, cilium.Metrics{}); !errors.Is(err, errPending) {
		t.Fatal("retired while Connect reported both replacement sessions down")
	}
	if err := checkHandoff(status, true, status.Established, cilium.Metrics{}); err != nil {
		t.Fatal(err)
	}
	status.Established = status.Established[:1]
	if err := checkHandoff(status, true, nil, cilium.Metrics{}); !errors.Is(err, cilium.ErrPending) {
		t.Fatal("retired with one replacement session")
	}
	status.ExpectedIPv4 = 0
	if err := checkHandoff(status, true, []string{}, cilium.Metrics{}); err != nil {
		t.Fatal("waited for sessions on a node with no addresses to advertise")
	}
}

func TestRevokeBeforeDiscovery(t *testing.T) {
	ctx := t.Context()
	g, nodes := cluster()
	g.Name = "edge"
	l := nodeLease(&nodes[0])
	l.Name, l.UID = "one", "one"
	l.Spec.GatewayRef = gatewayRef(&g)
	l.Status.ConnectPeerID = "peer"
	l.Spec.ConnectAttachmentID = "attachment"
	g.Spec.AWS.TransitGatewayConnect.RouteTables = &api.RouteTables{Association: "return", Propagation: []string{"allowed"}}
	g.Status.Attachments = []api.AttachmentStatus{{ID: "attachment", Association: "return", Propagation: []string{"allowed"}}}
	tunnel := &api.NektarTunnel{ObjectMeta: metav1.ObjectMeta{Name: tunnelName(l)}}
	tunnel.Spec.GatewayRef, tunnel.Spec.NodeRef = l.Spec.GatewayRef, l.Spec.NodeRef
	tunnel.Spec.DesiredState, tunnel.Spec.AWS.ConnectPeerID = "Present", l.Status.ConnectPeerID
	tunnel.Status.NodeUID, tunnel.Status.Interface = l.Spec.NodeRef.UID, "gre"
	tunnel.Status.LastChecked = new(metav1.Now())
	tunnel.Status.Conditions = []metav1.Condition{{Type: "HostObserved", Status: metav1.ConditionTrue}}
	intent := &api.GatewayServices{Namespaces: []string{"payments", "orders"}, Addresses: []string{"LoadBalancerIP"},
		Selector: metav1.LabelSelector{MatchLabels: map[string]string{"publish": "yes"}}}
	g.Spec.Services = intent.DeepCopy()
	g.Spec.Services.Namespaces = []string{"payments"}
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	var unread bool
	unavailable := errors.New("list unavailable")
	failures := interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			if _, ok := o.(*api.NektarTunnel); ok && unread {
				return errors.New("tunnel unavailable")
			}
			return c.Get(ctx, key, o, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			switch list.(type) {
			case *corev1.NodeList, *corev1.ServiceList:
				return unavailable
			}
			return c.List(ctx, list, opts...)
		},
	}
	payments := services.Key{Namespace: "payments", Name: "api", AddressType: "LoadBalancerIP"}
	orders := services.Key{Namespace: "orders", Name: "api", AddressType: "LoadBalancerIP"}
	digest := (services.Resolved{UID: "original"}).Fingerprint()
	check := func(cause string, want cilium.Grants, objects ...client.Object) {
		t.Helper()
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(l).WithObjects(objects...).WithInterceptorFuncs(failures).Build()
		r := reconciler{Client: c, reader: c, bgp: cilium.Client{Reader: c, Writer: c}}
		if err := r.bgp.Advertise(ctx, intent, l, nil, cilium.Grants{payments: digest, orders: digest}); err != nil {
			t.Fatal(err)
		}
		syncErr := r.sync(ctx, g.DeepCopy())
		got, err := r.bgp.Advertisement(ctx, l, intent, nil)
		if err != nil {
			t.Fatal(err)
		}
		if want == nil {
			if !errors.Is(syncErr, cilium.ErrPending) || got != nil {
				t.Fatalf("%s: expected withdrawal, got %+v, %v", cause, got, syncErr)
			}
		} else if !errors.Is(syncErr, unavailable) || got == nil || !maps.Equal(got.Admitted, want) {
			t.Fatalf("%s: expected %v, got %+v, %v", cause, want, got, syncErr)
		}
		var saved api.NektarAddressLease
		if err := c.Get(ctx, client.ObjectKeyFromObject(l), &saved); err != nil || saved.Status.ConnectPeerID != l.Status.ConnectPeerID || !saved.Status.UnavailableSince.Equal(l.Status.UnavailableSince) {
			t.Fatalf("%s: changed lease during failed discovery: %+v, %v", cause, saved.Status, err)
		}
	}
	keep := cilium.Grants{payments: digest}
	check("removed namespace", keep, tunnel)
	check("missing tunnel", nil)
	unread = true
	check("unreadable tunnel", keep)
	g.Status.Attachments[0].Association = "wrong"
	check("route table drift", nil)
	g.Status.Attachments[0].Association = "return"
	duplicate := l.DeepCopy()
	duplicate.Name, duplicate.UID = "two", "two"
	duplicate.Status = api.AddressLeaseStatus{Creating: true}
	check("conflicting claims", nil, duplicate)
	g.Spec.Services = nil
	check("no intent", nil)
	g.Spec.Services = intent
	l.Status.UnavailableSince = new(metav1.NewTime(time.Now().Truncate(time.Second)))
	check("known unavailable, now unreadable", nil)
}

func TestServiceEvents(t *testing.T) {
	intent := &api.GatewayServices{Namespaces: []string{"app"}}
	inside := &discovery.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Namespace: "app"}}
	outside := &discovery.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Namespace: "other"}}
	if !affectedBy(intent, inside) || affectedBy(intent, outside) || affectedBy(nil, inside) {
		t.Fatal("incorrect EndpointSlice scope")
	}
	if !affectedBy(intent, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "other"}}) {
		t.Fatal("missed a possible address claim")
	}
}
