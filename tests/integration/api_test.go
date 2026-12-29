package integration_test

import (
	"testing"

	core "k8s.io/api/core/v1"

	"github.com/dvzrio/nektar/internal/allocator"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

func apiClient(t *testing.T) client.Client {
	t.Helper()
	env := &envtest.Environment{
		UseExistingCluster:    new(false),
		CRDs:                  ciliumDefinitions(),
		CRDDirectoryPaths:     []string{"../../charts/nektar/crds"},
		ErrorIfCRDPathMissing: true,
	}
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
	if err := core.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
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
	t.Run("AgentSelector", func(t *testing.T) { testAgentSelector(t, c) })
	t.Run("Membership", func(t *testing.T) { testMembership(t, c) })
}

func testAgentSelector(t *testing.T, c client.Client) {
	for _, name := range []string{"east", "west"} {
		tunnel := &api.NektarTunnel{ObjectMeta: metav1.ObjectMeta{Name: "tunnel-" + name}, Spec: api.TunnelSpec{
			GatewayRef: api.GatewayReference{Name: "lab", UID: "gateway"}, AssignmentGeneration: 1,
			NodeRef: api.NodeReference{Name: name, UID: types.UID(name)}, ReturnCIDRs: api.IPv4Networks{"10.20.0.0/16"},
			AWS: api.TunnelAWS{ConnectAttachmentID: "tgw-attach-00000000000000001", ConnectPeerID: "tgw-connect-peer-00000000000000001",
				ApplianceOuterAddress: "10.10.0.2", TransitGatewayOuterAddress: "10.30.0.1"},
			GRE: api.TunnelGRE{InsideCIDR: "169.254.0.8/29", LocalAddress: "169.254.0.9", RemoteAddresses: []string{"169.254.0.10", "169.254.0.11"}},
			BGP: api.TunnelBGP{LocalASN: 65010, RemoteASN: 64512},
		}}
		if err := c.Create(t.Context(), tunnel); err != nil {
			t.Fatal(err)
		}
	}
	var assigned api.NektarTunnelList
	if err := c.List(t.Context(), &assigned, client.MatchingFields{"spec.nodeRef.name": "west"}); err != nil {
		t.Fatal(err)
	}
	if len(assigned.Items) != 1 || assigned.Items[0].Name != "tunnel-west" {
		t.Fatalf("unexpected Agent assignments: %v", assigned.Items)
	}
}

func testLeaseRace(t *testing.T, c client.Client) {
	ctx := t.Context()
	results := make(chan error, 2)
	for _, node := range []string{"one", "two"} {
		spec := api.AddressLeaseSpec{
			VPCID: "vpc-0123456789abcdef0", ReturnCIDRs: api.IPv4Networks{"10.20.0.0/16"}, TransitGatewayCIDRs: api.IPv4Networks{"10.30.0.0/24"},
			Scope: "account/region/tgw", GatewayRef: api.GatewayReference{Name: "lab", UID: "gateway"},
			NodeRef: api.NodeReference{Name: node, UID: "uid-" + types.UID(node)}, AssignmentGeneration: 1,
			ApplianceOuterAddress: "10.0.0.1", ConnectAttachmentID: "tgw-attach-00000000000000001", LocalASN: 65010,
		}
		lease, err := allocator.Next("cluster", "169.254.0.0/28", []api.AddressLeaseSpec{spec}, nil, nil)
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
	for name, change := range map[string]func(*api.AddressLeaseSpec){
		"inside":   func(s *api.AddressLeaseSpec) { s.InsideCIDR = "169.254.100.8/29" },
		"return":   func(s *api.AddressLeaseSpec) { s.ReturnCIDRs[0] = "10.40.0.0/16" },
		"underlay": func(s *api.AddressLeaseSpec) { s.TransitGatewayCIDRs[0] = "10.50.0.0/24" },
		"VPC":      func(s *api.AddressLeaseSpec) { s.VPCID = "vpc-98765432" },
	} {
		lease := saved.Items[0].DeepCopy()
		change(&lease.Spec)
		if err := c.Update(ctx, lease); !apierrors.IsInvalid(err) {
			t.Fatalf("reservation %s changed: %v", name, err)
		}
	}
}

func testGateway(t *testing.T, c client.Client) {
	gateway := &api.NektarGateway{
		ObjectMeta: metav1.ObjectMeta{Name: "test"},
		Spec: api.GatewaySpec{
			ReturnCIDRs: api.IPv4Networks{"203.0.113.0/24"},
			AWS:         api.GatewayAWS{TransitGatewayConnect: api.TransitGatewayConnect{TransitGatewayID: "tgw-0123456789abcdef0", TransportAttachmentID: "tgw-attach-0123456789abcdef0"}},
			Placement:   api.Placement{NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{"gateway": "yes"}}},
			BGP:         api.GatewayBGP{LocalASN: 65010},
		},
		Status: api.GatewayStatus{Assigned: 2},
	}
	ctx := t.Context()
	for name, change := range map[string]func(*api.GatewaySpec){
		"default route":        func(s *api.GatewaySpec) { s.ReturnCIDRs = api.IPv4Networks{"0.0.0.0/0"} },
		"unaligned network":    func(s *api.GatewaySpec) { s.ReturnCIDRs = api.IPv4Networks{"10.1.1.1/24"} },
		"overlapping networks": func(s *api.GatewaySpec) { s.ReturnCIDRs = api.IPv4Networks{"203.0.113.0/25", "203.0.113.0/24"} },
		"duplicate network":    func(s *api.GatewaySpec) { s.ReturnCIDRs = api.IPv4Networks{"203.0.113.0/24", "203.0.113.0/24"} },
		"outside link-local":   func(s *api.GatewaySpec) { s.AWS.TransitGatewayConnect.InsidePool = "10.0.0.0/16" },
		"missing propagation": func(s *api.GatewaySpec) {
			s.AWS.TransitGatewayConnect.RouteTables = &api.RouteTables{Association: "tgw-rtb-00000000000000001"}
		},
		"invalid propagation": func(s *api.GatewaySpec) {
			s.AWS.TransitGatewayConnect.RouteTables = &api.RouteTables{Association: "tgw-rtb-00000000000000001", Propagation: []string{"wrong"}}
		},
		"duplicate propagation": func(s *api.GatewaySpec) {
			s.AWS.TransitGatewayConnect.RouteTables = &api.RouteTables{Association: "tgw-rtb-00000000000000001", Propagation: []string{"tgw-rtb-00000000000000002", "tgw-rtb-00000000000000002"}}
		},
		"single subnet":     func(s *api.GatewaySpec) { s.AWS.TransitGatewayConnect.InsidePool = "169.254.100.0/29" },
		"empty selector":    func(s *api.GatewaySpec) { s.Placement.NodeSelector.MatchLabels = nil },
		"single peer":       func(s *api.GatewaySpec) { s.Placement.Replicas = 1 },
		"unknown placement": func(s *api.GatewaySpec) { s.Placement.Mode = "Random" },
		"all plus replicas": func(s *api.GatewaySpec) { s.Placement.Mode = "All"; s.Placement.Replicas = 3 },
		"invalid id":        func(s *api.GatewaySpec) { s.AWS.TransitGatewayConnect.TransitGatewayID = "tgw-wrong" },
		"reserved asn":      func(s *api.GatewaySpec) { s.BGP.LocalASN = 65535 },
	} {
		invalid := gateway.DeepCopy()
		change(&invalid.Spec)
		if err := c.Create(ctx, invalid); !apierrors.IsInvalid(err) {
			t.Fatalf("%s: expected invalid, got %v", name, err)
		}
	}
	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(gateway)
	if err != nil {
		t.Fatal(err)
	}
	obj := &unstructured.Unstructured{Object: raw}
	obj.SetGroupVersionKind(api.GroupVersion.WithKind("NektarGateway"))
	spec := raw["spec"].(map[string]any)
	for _, invalid := range []any{map[string]any{}, spec["aws"].(map[string]any)["transitGatewayConnect"]} {
		spec["aws"] = invalid
		if err := c.Create(ctx, obj, client.FieldValidation("Strict")); !apierrors.IsInvalid(err) && !apierrors.IsBadRequest(err) {
			t.Fatalf("expected rejection of aws=%v: %v", invalid, err)
		}
	}
	if err := c.Create(ctx, gateway); err != nil {
		t.Fatal(err)
	}
	var saved api.NektarGateway
	if err := c.Get(ctx, client.ObjectKeyFromObject(gateway), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Spec.AWS.TransitGatewayConnect.InsidePool != "169.254.0.0/16" || saved.Spec.AWS.TransitGatewayConnect.RouteTables != nil || saved.Spec.Placement.Mode != "Fixed" || saved.Status.Assigned != 0 {
		t.Fatal("placement default or status isolation failed")
	}
	saved.Status.Services = []api.ServiceStatus{
		{Namespace: "orders", Name: "api", AddressType: "ClusterIP", Policy: "Cluster"},
		{Namespace: "payments", Name: "api", AddressType: "ClusterIP", Policy: "Cluster"},
		{Namespace: "payments", Name: "api", AddressType: "LoadBalancerIP", Policy: "Local"},
	}
	saved.Status.ObservedGeneration = saved.Generation
	saved.Spec.Placement.Replicas = 3
	if err := c.Status().Update(ctx, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Spec.Placement.Replicas != 0 || saved.Generation != 1 || saved.Status.ObservedGeneration != 1 || len(saved.Status.Services) != 3 {
		t.Fatal("status update changed spec or generation")
	}
	duplicate := saved.DeepCopy()
	duplicate.Status.Services[2] = duplicate.Status.Services[1]
	if err := c.Status().Update(ctx, duplicate); !apierrors.IsInvalid(err) {
		t.Fatalf("accepted duplicate status key: %v", err)
	}
	saved.Spec.Services = &api.GatewayServices{Namespaces: []string{"payments", "orders"}, Addresses: []string{"ClusterIP", "LoadBalancerIP"}, Selector: metav1.LabelSelector{MatchLabels: map[string]string{"expose": "lab"}}}
	saved.Spec.Placement.Replicas = 10
	if err := c.Update(ctx, &saved); err != nil {
		t.Fatal(err)
	}
	for name, invalidate := range map[string]func(*api.GatewayServices){
		"empty namespaces":    func(s *api.GatewayServices) { s.Namespaces = []string{} },
		"duplicate namespace": func(s *api.GatewayServices) { s.Namespaces[1] = "payments" },
		"missing namespace":   func(s *api.GatewayServices) { s.Namespaces[1] = "" },
		"bad namespace":       func(s *api.GatewayServices) { s.Namespaces[1] = "bad.ns" },
		"wildcard":            func(s *api.GatewayServices) { s.Namespaces[1] = "*" },
		"empty addresses":     func(s *api.GatewayServices) { s.Addresses = []string{} },
		"duplicate kind":      func(s *api.GatewayServices) { s.Addresses[1] = "ClusterIP" },
		"unknown kind":        func(s *api.GatewayServices) { s.Addresses[1] = "ExternalIP" },
		"empty selector":      func(s *api.GatewayServices) { s.Selector.MatchLabels = nil },
		"reserved label":      func(s *api.GatewayServices) { s.Selector.MatchLabels["io.kubernetes.service.name"] = "api" },
	} {
		edit := saved.DeepCopy()
		invalidate(edit.Spec.Services)
		if err := c.Update(ctx, edit); !apierrors.IsInvalid(err) {
			t.Fatalf("accepted %s: %v", name, err)
		}
	}
	for _, expr := range []metav1.LabelSelectorRequirement{
		{Key: "io.kubernetes.service.namespace", Operator: "Exists"},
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
	changed.Spec.ReturnCIDRs[0] = "198.51.100.0/24"
	if err := c.Update(ctx, changed); !apierrors.IsInvalid(err) {
		t.Fatalf("expected immutable return CIDRs, got %v", err)
	}
	changed = saved.DeepCopy()
	changed.Spec.BGP.LocalASN++
	if err := c.Update(ctx, changed); !apierrors.IsInvalid(err) {
		t.Fatalf("expected immutable local ASN, got %v", err)
	}
	saved.Spec.AWS.TransitGatewayConnect.TransitGatewayID = "tgw-00000000000000000"
	if err := c.Update(ctx, &saved); !apierrors.IsInvalid(err) {
		t.Fatalf("expected immutable identity, got %v", err)
	}
}
