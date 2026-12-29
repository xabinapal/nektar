package cilium

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	"github.com/dvzrio/nektar/internal/services"
)

func TestAdvertisementScope(t *testing.T) {
	intent := &api.GatewayServices{Selector: metav1.LabelSelector{
		MatchLabels:      map[string]string{"expose": "yes"},
		MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "team", Operator: "Exists", Values: []string{}}},
	}}
	digest := (services.Resolved{UID: "uid"}).Fingerprint()
	grants := Grants{
		{Namespace: "one", Name: "api", AddressType: "ClusterIP"}:          digest,
		{Namespace: "one", Name: "web", AddressType: "ClusterIP"}:          digest,
		{Namespace: "two", Name: "worker", AddressType: "ClusterIP"}:       digest,
		{Namespace: "two", Name: "metrics", AddressType: "LoadBalancerIP"}: digest,
	}
	spec, err := serviceSpec(intent, grants)
	if err != nil {
		t.Fatal(err)
	}
	rules := spec["advertisements"].([]any)
	if len(rules) != 3 {
		t.Fatal(rules)
	}
	for _, test := range []struct {
		ns, name, expose, kind string
		want                   bool
	}{
		{"one", "api", "yes", "ClusterIP", true}, {"one", "web", "yes", "ClusterIP", true},
		{"two", "worker", "yes", "ClusterIP", true}, {"one", "worker", "yes", "ClusterIP", false},
		{"two", "metrics", "yes", "LoadBalancerIP", true}, {"one", "metrics", "yes", "LoadBalancerIP", false},
		{"two", "api", "yes", "ClusterIP", false}, {"one", "api", "no", "ClusterIP", false}, {"one", "api", "yes", "LoadBalancerIP", false},
	} {
		match := false
		for _, raw := range rules {
			ad := raw.(object)
			addresses := ad["service"].(object)["addresses"].([]any)
			if ad["advertisementType"] != "Service" || len(addresses) != 1 {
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
			set := labels.Set{"io.kubernetes.service.namespace": test.ns, "io.kubernetes.service.name": test.name, "expose": test.expose}
			if sel.Matches(set) {
				t.Fatal("lost expression")
			}
			set["team"] = "edge"
			if addresses[0] == test.kind && sel.Matches(set) {
				match = true
			}
		}
		if match != test.want {
			t.Errorf("%+v matched %v", test, match)
		}
	}
	u := resource(advertisement, "test")
	u.Object["spec"] = spec
	data, err := grants.encode()
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"", "{", "{}", `{"one/api/ClusterIP":"bad"}`} {
		u.SetAnnotations(map[string]string{checkpoint: invalid})
		if len(readAdvertisement(u, intent, nil).Admitted) != 0 {
			t.Fatal(invalid)
		}
	}
	u.SetAnnotations(map[string]string{checkpoint: data})
	if !maps.Equal(readAdvertisement(u, intent, nil).Admitted, grants) {
		t.Fatal("lost previous grants")
	}
	intent.Selector.MatchLabels["expose"] = "no"
	if len(readAdvertisement(u, intent, nil).Admitted) != 0 {
		t.Fatal("retained changed selector without readable Services")
	}
	intent.Selector.MatchLabels = map[string]string{"team": "edge"}
	both := services.Key{Namespace: "one", Name: "api", AddressType: "ClusterIP"}
	rows := []services.Resolved{
		{Key: both, Labels: labels.Set{"expose": "yes", "team": "edge"}},
		{Key: services.Key{Namespace: "one", Name: "web", AddressType: "ClusterIP"}, Labels: labels.Set{"team": "edge"}},
	}
	if got := readAdvertisement(u, intent, rows); got.exact || !maps.Equal(got.Admitted, Grants{both: digest}) {
		t.Fatal("expected only the prior grant matching both selectors", got.Admitted)
	}
	intent.Selector.MatchLabels = map[string]string{"expose": "yes"}
	u.Object["spec"] = object{"advertisements": rules[:1]}
	if len(readAdvertisement(u, intent, nil).Admitted) != 0 {
		t.Fatal("trusted stale checkpoint")
	}
}

func TestAdmissionSize(t *testing.T) {
	intent := &api.GatewayServices{Selector: metav1.LabelSelector{MatchLabels: map[string]string{"publish": "yes"}}}
	grants := make(Grants, 1000)
	var status api.GatewayStatus
	for i := range 1000 {
		k := services.Key{Namespace: fmt.Sprintf("ns-%03d", i%20), Name: fmt.Sprintf("service-%04d", i), AddressType: "ClusterIP"}
		ip := []string{fmt.Sprintf("10.96.%d.%d", i/256, i%256)}
		grants[k] = (services.Resolved{Key: k, IPv4: ip, UID: "uid", Policy: "Cluster"}).Fingerprint()
		status.Services = append(status.Services, api.ServiceStatus{Namespace: k.Namespace, Name: k.Name, AddressType: k.AddressType, Policy: "Cluster", IPv4: ip, Eligible: 2, ConfiguredPaths: 2, Reason: "MultiplePaths"})
	}
	u := resource(advertisement, "test")
	spec, err := serviceSpec(intent, grants)
	if err != nil {
		t.Fatal(err)
	}
	data, err := grants.encode()
	if err != nil {
		t.Fatal(err)
	}
	u.Object["spec"] = spec
	u.SetAnnotations(map[string]string{checkpoint: data})
	ad, _ := json.Marshal(u)
	st, _ := json.Marshal(status)
	t.Logf("1000 prefixes: status %d, advertisement %d, annotation %d bytes", len(st), len(ad), len(data))
	if len(data)+len(checkpoint) > 256<<10 || len(ad) > 1<<20 || len(st) > 1<<20 || !maps.Equal(readAdvertisement(u, intent, nil).Admitted, grants) {
		t.Fatal("invalid 1000-prefix publication")
	}
}

func TestAdvertisementUpdates(t *testing.T) {
	ctx := t.Context()
	l := &api.NektarAddressLease{}
	l.UID, l.Name = "lease", "a"
	cl := fake.NewClientBuilder().Build()
	bgp := Client{Reader: cl, Writer: cl}
	intent := &api.GatewayServices{Selector: metav1.LabelSelector{
		MatchLabels:      map[string]string{"publish": "yes"},
		MatchExpressions: []metav1.LabelSelectorRequirement{},
	}}
	row := services.Resolved{Key: services.Key{Namespace: "one", Name: "api", AddressType: "ClusterIP"}, UID: "first"}
	grants := Grants{row.Key: row.Fingerprint()}
	write := func(prior *Advertisement) *Advertisement {
		t.Helper()
		if err := bgp.Advertise(ctx, intent, l, prior, grants); err != nil {
			t.Fatal(err)
		}
		current, err := bgp.Advertisement(ctx, l, intent, nil)
		if err != nil || current == nil || !maps.Equal(current.Admitted, grants) {
			t.Fatalf("checkpoint %+v: %v", current, err)
		}
		return current
	}
	initial := write(nil)
	version := initial.source.GetResourceVersion()
	if current := write(initial); current.source.GetResourceVersion() != version {
		t.Fatal("rewrote unchanged rule")
	}
	initial.source.SetAnnotations(map[string]string{checkpoint: " " + initial.source.GetAnnotations()[checkpoint]})
	if err := cl.Update(ctx, initial.source); err != nil {
		t.Fatal(err)
	}
	drift, err := bgp.Advertisement(ctx, l, intent, nil)
	if err != nil || drift.exact {
		t.Fatal("missed noncanonical checkpoint", err)
	}
	initial = write(drift)
	if !initial.exact {
		t.Fatal("checkpoint was not repaired")
	}
	version = initial.source.GetResourceVersion()
	row.UID = "recreated"
	grants[row.Key] = row.Fingerprint()
	current := write(initial)
	if current.source.GetResourceVersion() == version {
		t.Fatal("failed to refresh the checkpoint")
	}
	if err := bgp.Advertise(ctx, intent, l, drift, nil); !apierrors.IsConflict(err) {
		t.Fatalf("stale withdrawal: %v", err)
	}
	other := &api.NektarAddressLease{}
	other.UID = "other"
	foreign := current.source.DeepCopy()
	foreign.SetName(bgpName(other))
	foreign.SetResourceVersion("")
	foreign.SetLabels(map[string]string{leaseLabel: string(other.UID)})
	if err := cl.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	if err := bgp.Unpublish(ctx, other); !errors.Is(err, ErrConflict) {
		t.Fatalf("withdrew another owner's advertisement: %v", err)
	}
	saved := foreign.DeepCopy()
	if err := cl.Get(ctx, client.ObjectKeyFromObject(foreign), saved); err != nil || saved.GetResourceVersion() != foreign.GetResourceVersion() {
		t.Fatal("changed the foreign advertisement", err)
	}
	current.source.SetLabels(map[string]string{leaseLabel: string(other.UID)})
	if err := cl.Update(ctx, current.source); err != nil {
		t.Fatal(err)
	}
	current, err = bgp.Advertisement(ctx, l, intent, nil)
	if err != nil || current == nil || len(current.Admitted) != 0 {
		t.Fatalf("wrong lease selector: %+v, %v", current, err)
	}
	if err := bgp.Advertise(ctx, intent, l, current, nil); !errors.Is(err, ErrPending) {
		t.Fatalf("owner withdrawal: %v", err)
	}
	if current, err := bgp.Advertisement(ctx, l, intent, nil); current != nil || err != nil {
		t.Fatalf("mislabeled rule survived: %+v, %v", current, err)
	}
}
