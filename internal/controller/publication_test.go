package controller

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/flowcontrol"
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
	s := selection{listFailed: true}
	if keep := s.retained(intent, "edge", grants); !maps.Equal(keep, cilium.Grants{apiKey: grants[apiKey], lb: "vip"}) {
		t.Fatal(keep)
	}
	s.clusterBlock = "ExternalClusterIPUnknown"
	if keep := s.retained(intent, "edge", grants); !maps.Equal(keep, cilium.Grants{lb: "vip"}) {
		t.Fatal(keep)
	}
	s = selection{rows: []services.Resolved{row}}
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
	s.unread = map[string]bool{"payments": true}
	if keep := s.retained(intent, "edge", grants); !maps.Equal(keep, cilium.Grants{apiKey: grants[apiKey]}) {
		t.Fatal(keep)
	}
}

func TestWriteGrants(t *testing.T) {
	ctx := t.Context()
	g, _ := cluster()
	g.Spec.Services = &api.GatewayServices{Selector: metav1.LabelSelector{MatchLabels: map[string]string{"publish": "yes"}}}
	l := &api.NektarAddressLease{ObjectMeta: metav1.ObjectMeta{Name: "edge", UID: "lease"}}
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(l).WithObjects(l).Build()
	r := reconciler{Client: c, bgp: cilium.Client{Reader: c, Writer: c}}
	a := services.Key{Namespace: "a", Name: "api", AddressType: "ClusterIP"}
	b := services.Key{Namespace: "b", Name: "api", AddressType: "ClusterIP"}
	one := cilium.Grants{a: (services.Resolved{UID: "a"}).Fingerprint()}
	both := maps.Clone(one)
	both[b] = (services.Resolved{UID: "b"}).Fingerprint()
	cached := api.BGPStatus{Established: []string{"169.254.1.2", "169.254.1.3"}}
	for _, tc := range []struct {
		name       string
		live       int
		want, keep cilium.Grants
		conflict   bool
	}{
		{"one cannot start", 1, one, nil, false},
		{"checkpoint fails", 2, one, nil, true},
		{"first publication", 2, one, one, false},
		{"unchanged", 0, one, one, false},
		{"one cannot expand", 1, both, one, false},
		{"zero withdraws", 0, both, nil, false},
		{"both readmit", 2, both, both, false},
	} {
		if err := c.Get(ctx, client.ObjectKeyFromObject(l), l); err != nil {
			t.Fatal(err)
		}
		if tc.conflict {
			l.ResourceVersion = "1"
		}
		err := r.writeGrants(ctx, &g, l, nil, cached, maps.Clone(tc.want), func() ([]string, error) {
			return cached.Established[:tc.live], nil
		})
		if tc.conflict && !apierrors.IsConflict(err) || !tc.conflict && err != nil && !errors.Is(err, cilium.ErrPending) {
			t.Fatalf("%s: %v", tc.name, err)
		}
		got, err := r.bgp.Advertisement(ctx, l, g.Spec.Services, nil)
		if err != nil || (got == nil) != (tc.keep == nil) || got != nil && !maps.Equal(got.Admitted, tc.keep) {
			t.Fatalf("%s: %+v, %v", tc.name, got, err)
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(l), l); err != nil || got != nil && !l.Status.Published {
			t.Fatalf("%s: missing checkpoint: %v", tc.name, err)
		}
	}
}

func TestRevokeBeforeDiscovery(t *testing.T) {
	ctx := t.Context()
	g, nodes := cluster()
	g.Name = "edge"
	l := &api.NektarAddressLease{ObjectMeta: metav1.ObjectMeta{Name: "one", UID: "one"}}
	l.Spec.GatewayRef, l.Spec.NodeRef = gatewayRef(&g), api.NodeReference{Name: nodes[0].Name, UID: nodes[0].UID}
	l.Status.Published = true
	l.Status.ConnectPeerID = "peer"
	l.Spec.ConnectAttachmentID = "attachment"
	g.Spec.AWS.TransitGatewayConnect.RouteTables = &api.RouteTables{Association: "return", Propagation: []string{"allowed"}}
	g.Status.Attachments = []api.AttachmentStatus{{ID: "attachment", Association: "return", Propagation: []string{"allowed"}}}
	tunnel := &api.NektarTunnel{ObjectMeta: metav1.ObjectMeta{Name: tunnelName(l)}}
	tunnel.Spec.GatewayRef, tunnel.Spec.NodeRef = l.Spec.GatewayRef, l.Spec.NodeRef
	tunnel.Spec.DesiredState, tunnel.Spec.AWS.ConnectPeerID = "Present", l.Status.ConnectPeerID
	tunnel.Status.NodeUID, tunnel.Status.Interface = l.Spec.NodeRef.UID, "gre"
	tunnel.Status.LastChecked = new(metav1.Now())
	tunnel.Status.Conditions = []metav1.Condition{
		{Type: "HostObserved", Status: metav1.ConditionTrue},
		{Type: "CiliumAttached", Status: metav1.ConditionTrue},
	}
	intent := &api.GatewayServices{Namespaces: []string{"payments", "orders"}, Addresses: []string{"LoadBalancerIP"},
		Selector: metav1.LabelSelector{MatchLabels: map[string]string{"publish": "yes"}}}
	g.Spec.Services = intent
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	var unread bool
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(l, tunnel).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			if _, ok := o.(*api.NektarTunnel); ok && unread {
				return errors.New("tunnel unavailable")
			}
			return c.Get(ctx, key, o, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			switch list.(type) {
			case *corev1.NodeList, *corev1.ServiceList:
				return errors.New("list unavailable")
			}
			return c.List(ctx, list, opts...)
		},
	}).Build()
	r := reconciler{Client: c, reader: c, bgp: cilium.Client{Reader: c, Writer: c}, backoff: flowcontrol.NewBackOff(time.Minute, time.Minute)}
	r.backoff.Next(string(g.UID), time.Now())
	payments := services.Key{Namespace: "payments", Name: "api", AddressType: "LoadBalancerIP"}
	orders := services.Key{Namespace: "orders", Name: "api", AddressType: "LoadBalancerIP"}
	digest := (services.Resolved{UID: "original"}).Fingerprint()
	if err := r.bgp.Advertise(ctx, intent, l, nil, cilium.Grants{payments: digest, orders: digest}); err != nil {
		t.Fatal(err)
	}
	intent.Namespaces = []string{"payments"}
	if err := r.sync(ctx, &g); err == nil {
		t.Fatal("ignored incomplete discovery")
	}
	got, err := r.bgp.Advertisement(ctx, l, intent, nil)
	if err != nil || got == nil || !maps.Equal(got.Admitted, cilium.Grants{payments: digest}) {
		t.Fatalf("failed to restrict unreadable groups: %+v, %v", got, err)
	}
	unread = true
	if err := r.sync(ctx, &g); err == nil {
		t.Fatal("ignored unreadable tunnel")
	}
	if got, err := r.bgp.Advertisement(ctx, l, intent, nil); err != nil || got == nil || len(got.Admitted) != 1 {
		t.Fatalf("lost prior grant on unknown host: %+v, %v", got, err)
	}
	withdraw := func(cause string) {
		t.Helper()
		if err := r.sync(ctx, &g); !errors.Is(err, cilium.ErrPending) {
			t.Fatalf("%s: expected a pending withdrawal: %v", cause, err)
		}
		if got, err := r.bgp.Advertisement(ctx, l, intent, nil); err != nil || got != nil {
			t.Fatalf("%s: advertisement survived: %+v, %v", cause, got, err)
		}
		var saved api.NektarAddressLease
		if err := c.Get(ctx, client.ObjectKeyFromObject(l), &saved); err != nil || !saved.Status.Published || !saved.Status.UnavailableSince.Equal(l.Status.UnavailableSince) {
			t.Fatalf("%s: changed lease during failed discovery: %+v, %v", cause, saved.Status, err)
		}
	}
	restore := func() {
		t.Helper()
		if err := r.bgp.Advertise(ctx, intent, l, nil, cilium.Grants{payments: digest}); err != nil {
			t.Fatal(err)
		}
	}
	g.Status.Attachments[0].Association = "wrong"
	withdraw("saved drift during backoff")
	g.Status.Attachments[0].Association = "return"
	restore()
	duplicate := l.DeepCopy()
	duplicate.Name, duplicate.UID, duplicate.ResourceVersion = "two", "two", ""
	duplicate.Status = api.AddressLeaseStatus{Creating: true}
	if err := c.Create(ctx, duplicate); err != nil {
		t.Fatal(err)
	}
	withdraw("conflicting claims")
	if err := c.Delete(ctx, duplicate); err != nil {
		t.Fatal(err)
	}
	restore()
	g.Spec.Services = nil
	withdraw("no intent")
	g.Spec.Services, unread = intent, false
	restore()
	tunnel.Status.LastChecked = new(metav1.NewTime(time.Now().Add(-20 * time.Minute)))
	if err := c.Update(ctx, tunnel); err != nil {
		t.Fatal(err)
	}
	withdraw("expired")
	restore()
	tunnel.Status.LastChecked = new(metav1.Now())
	tunnel.Status.Conditions[1].Status = metav1.ConditionFalse
	if err := c.Update(ctx, tunnel); err != nil {
		t.Fatal(err)
	}
	withdraw("unpinned")
	restore()
	if err := c.Delete(ctx, tunnel); err != nil {
		t.Fatal(err)
	}
	withdraw("missing")
	// A previous withdrawal conflicted. A failed GET cannot clear the known failure.
	restore()
	unread = true
	l.Status.UnavailableSince = new(metav1.NewTime(time.Now().Truncate(time.Second)))
	if err := c.Update(ctx, l); err != nil {
		t.Fatal(err)
	}
	withdraw("known unavailable, now unreadable")
}

func TestServiceEventsAndPrerequisites(t *testing.T) {
	g := &api.NektarGateway{}
	g.Spec.Services = &api.GatewayServices{
		Namespaces: []string{"app"}, Addresses: []string{"ClusterIP", "LoadBalancerIP"},
		Selector: metav1.LabelSelector{MatchLabels: map[string]string{"expose": "yes"}},
	}
	before := &discovery.EndpointSlice{}
	before.Namespace = "app"
	after := before.DeepCopy()
	after.Namespace = "other"
	if !affectedBy(g.Spec.Services, before) || affectedBy(g.Spec.Services, after) || !affectedBy(g.Spec.Services, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "other"}}) || affectedBy(nil, before) {
		t.Fatal("missed membership or a possible claim")
	}
	s := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "app", UID: "api", Labels: map[string]string{"expose": "yes"}}, Spec: corev1.ServiceSpec{Type: "ClusterIP", ClusterIP: "10.96.0.2"}}
	lb := s.DeepCopy()
	lb.Name, lb.UID, lb.Spec.Type, lb.Spec.ClusterIP = "web", "web", "LoadBalancer", "10.96.0.3"
	lb.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "192.0.2.1"}}
	for raw, want := range map[string]string{"missing": "ExternalClusterIPUnknown", "absent": "ExternalClusterIPDisabled", "false": "ExternalClusterIPDisabled", "enabled": "ExternalClusterIPUnknown", "true": ""} {
		builder := fake.NewClientBuilder().WithObjects(s, lb)
		if raw != "missing" {
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "network", Name: "cilium-config"}}
			if raw != "absent" {
				cm.Data = map[string]string{"bpf-lb-external-clusterip": raw}
			}
			builder.WithObjects(cm)
		}
		cl := builder.Build()
		r := reconciler{reader: cl, bgp: cilium.Client{Reader: cl}, ciliumNamespace: "network"}
		got, err := r.services(t.Context(), g)
		if err != nil || len(got.rows) != 2 || got.rows[0].Blocked != want || got.rows[1].Blocked != "" || !slices.Equal(got.rows[1].IPv4, []string{"192.0.2.1"}) {
			t.Fatalf("%s: %+v %v", raw, got, err)
		}
	}
}
