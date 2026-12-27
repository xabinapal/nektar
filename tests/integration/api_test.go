package integration_test

import (
	"testing"

	"github.com/dvzrio/nektar/internal/allocator"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

func apiClient(t *testing.T) client.Client {
	t.Helper()
	env := &envtest.Environment{CRDDirectoryPaths: []string{"../../charts/nektar/crds"}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAPI(t *testing.T) {
	c := apiClient(t)
	t.Run("LeaseRace", func(t *testing.T) { testLeaseRace(t, c) })
	t.Run("Gateway", func(t *testing.T) { testGateway(t, c) })
}
func testLeaseRace(t *testing.T, c client.Client) {
	ctx := t.Context()
	results := make(chan error, 2)
	for _, node := range []string{"one", "two"} {
		spec := api.AddressLeaseSpec{
			Scope: "account/region/tgw", GatewayRef: api.GatewayReference{Namespace: "default", Name: "lab", UID: "gateway"},
			NodeRef: api.NodeReference{Name: node, UID: "uid-" + types.UID(node)}, AssignmentGeneration: 1,
			ApplianceOuterAddress: "10.0.0.1", ConnectAttachmentID: "tgw-attach-00000000000000001", LocalASN: 65010,
		}
		lease, err := allocator.Next("cluster", "169.254.0.0/28", spec, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		go func() { results <- c.Create(ctx, lease) }()
	}
	a, b := <-results, <-results
	if a != nil {
		a, b = b, a
	}
	if a != nil || !apierrors.IsAlreadyExists(b) {
		t.Fatalf("race results: %v, %v", a, b)
	}
	var saved api.NektarAddressLeaseList
	if err := c.List(ctx, &saved); err != nil || len(saved.Items) != 1 {
		t.Fatalf("lease count %d: %v", len(saved.Items), err)
	}
	lease := &saved.Items[0]
	lease.Spec.InsideCIDR = "169.254.100.8/29"
	if err := c.Update(ctx, lease); !apierrors.IsInvalid(err) {
		t.Fatalf("reservation changed: %v", err)
	}
}

func testGateway(t *testing.T, c client.Client) {
	gateway := &api.NektarGateway{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: api.GatewaySpec{
			ReturnCIDRs: api.ReturnCIDRs{"203.0.113.0/24"},
			AWS:         api.GatewayAWS{TransitGatewayID: "tgw-0123456789abcdef0", TransportAttachmentID: "tgw-attach-0123456789abcdef0"},
			Placement:   api.Placement{NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{"gateway": "yes"}}},
			BGP:         api.GatewayBGP{LocalASN: 65010},
		},
		Status: api.GatewayStatus{Assigned: 2},
	}
	ctx := t.Context()
	for name, change := range map[string]func(*api.GatewaySpec){
		"default route":        func(s *api.GatewaySpec) { s.ReturnCIDRs = api.ReturnCIDRs{"0.0.0.0/0"} },
		"unaligned network":    func(s *api.GatewaySpec) { s.ReturnCIDRs = api.ReturnCIDRs{"10.1.1.1/24"} },
		"overlapping networks": func(s *api.GatewaySpec) { s.ReturnCIDRs = api.ReturnCIDRs{"203.0.113.0/25", "203.0.113.0/24"} },
		"duplicate network":    func(s *api.GatewaySpec) { s.ReturnCIDRs = api.ReturnCIDRs{"203.0.113.0/24", "203.0.113.0/24"} },
		"outside link-local":   func(s *api.GatewaySpec) { s.AWS.InsidePool = "10.0.0.0/16" },
		"missing propagation": func(s *api.GatewaySpec) {
			s.AWS.RouteTables = &api.RouteTables{Association: "tgw-rtb-00000000000000001"}
		},
		"invalid propagation": func(s *api.GatewaySpec) {
			s.AWS.RouteTables = &api.RouteTables{Association: "tgw-rtb-00000000000000001", Propagation: []string{"wrong"}}
		},
		"duplicate propagation": func(s *api.GatewaySpec) {
			s.AWS.RouteTables = &api.RouteTables{Association: "tgw-rtb-00000000000000001", Propagation: []string{"tgw-rtb-00000000000000002", "tgw-rtb-00000000000000002"}}
		},
		"single subnet":          func(s *api.GatewaySpec) { s.AWS.InsidePool = "169.254.100.0/29" },
		"empty service selector": func(s *api.GatewaySpec) { s.Services = &api.GatewayServices{} },
		"empty selector":         func(s *api.GatewaySpec) { s.Placement.NodeSelector.MatchLabels = nil },
		"single peer":            func(s *api.GatewaySpec) { s.Placement.Replicas = 1 },
		"unknown placement":      func(s *api.GatewaySpec) { s.Placement.Mode = "Random" },
		"all plus replicas":      func(s *api.GatewaySpec) { s.Placement.Mode = "All"; s.Placement.Replicas = 3 },
		"invalid id":             func(s *api.GatewaySpec) { s.AWS.TransitGatewayID = "tgw-wrong" },
		"reserved asn":           func(s *api.GatewaySpec) { s.BGP.LocalASN = 65535 },
	} {
		invalid := gateway.DeepCopy()
		change(&invalid.Spec)
		if err := c.Create(ctx, invalid); !apierrors.IsInvalid(err) {
			t.Fatalf("%s: expected invalid, got %v", name, err)
		}
	}
	if err := c.Create(ctx, gateway); err != nil {
		t.Fatal(err)
	}
	var saved api.NektarGateway
	if err := c.Get(ctx, client.ObjectKeyFromObject(gateway), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Spec.AWS.InsidePool != "169.254.0.0/16" || saved.Spec.AWS.RouteTables != nil || saved.Spec.Placement.Mode != "Fixed" || saved.Status.Assigned != 0 {
		t.Fatal("placement default or status isolation failed")
	}
	saved.Status.ObservedGeneration = saved.Generation
	saved.Spec.Placement.Replicas = 3
	if err := c.Status().Update(ctx, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Spec.Placement.Replicas != 0 || saved.Generation != 1 || saved.Status.ObservedGeneration != 1 {
		t.Fatal("status update changed spec or generation")
	}
	saved.Spec.Services = &api.GatewayServices{Selector: metav1.LabelSelector{MatchLabels: map[string]string{"expose": "lab"}}}
	saved.Spec.Placement.Replicas = 10
	if err := c.Update(ctx, &saved); err != nil {
		t.Fatal(err)
	}
	for _, expr := range []metav1.LabelSelectorRequirement{
		{Key: "team", Operator: "In"}, {Key: "team", Operator: "NotIn"},
		{Key: "team", Operator: "Exists", Values: []string{"invalid"}}, {Key: "team", Operator: "Other"},
	} {
		edit := saved.DeepCopy()
		edit.Spec.Services.Selector.MatchExpressions = []metav1.LabelSelectorRequirement{expr}
		if err := c.Update(ctx, edit); !apierrors.IsInvalid(err) {
			t.Fatalf("accepted malformed expression %+v: %v", expr, err)
		}
	}
	saved.Spec.Services.Selector.MatchExpressions = []metav1.LabelSelectorRequirement{{Key: "team", Operator: "In", Values: []string{"edge"}}}
	saved.Spec.Placement.Mode, saved.Spec.Placement.Replicas = "All", 0
	if err := c.Update(ctx, &saved); err != nil {
		t.Fatal(err)
	}
	changed := saved.DeepCopy()
	changed.Spec.BGP.LocalASN++
	if err := c.Update(ctx, changed); !apierrors.IsInvalid(err) {
		t.Fatalf("expected immutable local ASN, got %v", err)
	}
	saved.Spec.AWS.TransitGatewayID = "tgw-00000000000000000"
	if err := c.Update(ctx, &saved); !apierrors.IsInvalid(err) {
		t.Fatalf("expected immutable identity, got %v", err)
	}
}
