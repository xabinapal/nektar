package integration_test

import (
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

func TestGatewayAPI(t *testing.T) {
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
	gateway := &api.NektarGateway{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: api.GatewaySpec{
			AWS:       api.GatewayAWS{TransitGatewayID: "tgw-0123456789abcdef0", TransportAttachmentID: "tgw-attach-0123456789abcdef0"},
			Placement: api.Placement{NodeSelector: metav1.LabelSelector{MatchLabels: map[string]string{"gateway": "yes"}}},
			BGP:       api.GatewayBGP{LocalASN: 65010},
		},
		Status: api.GatewayStatus{Assigned: 2},
	}
	ctx := t.Context()
	for name, change := range map[string]func(*api.GatewaySpec){
		"empty selector": func(s *api.GatewaySpec) { s.Placement.NodeSelector.MatchLabels = nil },
		"single peer":    func(s *api.GatewaySpec) { s.Placement.Replicas = 1 },
		"over quota":     func(s *api.GatewaySpec) { s.Placement.Replicas = 5 },
		"invalid id":     func(s *api.GatewaySpec) { s.AWS.TransitGatewayID = "tgw-wrong" },
		"reserved asn":   func(s *api.GatewaySpec) { s.BGP.LocalASN = 65535 },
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
	if saved.Spec.Placement.Replicas != 2 || saved.Status.Assigned != 0 {
		t.Fatal("replica default or status isolation failed")
	}
	saved.Status.ObservedGeneration = saved.Generation
	saved.Spec.Placement.Replicas = 3
	if err := c.Status().Update(ctx, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Spec.Placement.Replicas != 2 || saved.Generation != 1 || saved.Status.ObservedGeneration != 1 {
		t.Fatal("status update changed spec or generation")
	}
	saved.Spec.AWS.TransitGatewayID = "tgw-00000000000000000"
	if err := c.Update(ctx, &saved); !apierrors.IsInvalid(err) {
		t.Fatalf("expected immutable identity, got %v", err)
	}
}
