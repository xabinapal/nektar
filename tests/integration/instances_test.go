package integration_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	core "k8s.io/api/core/v1"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	"github.com/dvzrio/nektar/internal/cilium"
)

// envtest supplies identity and resource-version semantics. Kind supplies
// real Cilium validation, generated node configurations and garbage collection.
func ciliumDefinitions() []*ext.CustomResourceDefinition {
	var defs []*ext.CustomResourceDefinition
	for _, kind := range []string{"CiliumNode", "CiliumBGPClusterConfig", "CiliumBGPNodeConfig", "CiliumBGPPeerConfig", "CiliumBGPAdvertisement"} {
		name := strings.ToLower(kind) + "s"
		defs = append(defs, &ext.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: name + ".cilium.io"},
			Spec: ext.CustomResourceDefinitionSpec{Group: "cilium.io", Scope: ext.ClusterScoped,
				Names: ext.CustomResourceDefinitionNames{Kind: kind, Plural: name},
				Versions: []ext.CustomResourceDefinitionVersion{{Name: "v2", Storage: true, Served: true,
					Schema: &ext.CustomResourceValidation{OpenAPIV3Schema: &ext.JSONSchemaProps{Type: "object", XPreserveUnknownFields: new(true)}}}},
			}})
	}
	return defs
}

type membershipWrite struct {
	client.Writer
	before func()
	after  error
}

func (w membershipWrite) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if w.before != nil {
		w.before()
	}
	if err := w.Writer.Update(ctx, obj, opts...); err != nil {
		return err
	}
	return w.after
}

func testMembership(t *testing.T, c client.Client) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	n := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "edge", Labels: map[string]string{core.LabelHostname: "edge"}}}
	must(c.Create(ctx, n))
	resource := func(kind, name string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("cilium.io/v2")
		u.SetKind(kind)
		u.SetName(name)
		return u
	}
	cn := resource("CiliumNode", n.Name)
	cn.SetLabels(map[string]string{core.LabelHostname: n.Name, "zone": "cilium-only"})
	must(c.Create(ctx, cn))
	lease := func(name, inside string) *api.NektarAddressLease {
		l := &api.NektarAddressLease{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.AddressLeaseSpec{
			VPCID: "vpc-0123456789abcdef0", ReturnCIDRs: api.IPv4Networks{"10.20.0.0/16"}, TransitGatewayCIDRs: api.IPv4Networks{"10.30.0.0/24"},
			GatewayRef: api.GatewayReference{UID: n.UID, Name: name}, NodeRef: api.NodeReference{UID: n.UID, Name: n.Name},
			Scope: "account/region/" + name, AssignmentGeneration: 1, LocalASN: 65010, ApplianceOuterAddress: "10.0.0.1",
			InsideCIDR: inside, ConnectAttachmentID: "tgw-attach-00000000000000001",
		}}
		must(c.Create(ctx, l))
		return l
	}
	a, b := lease("a", "169.254.100.0/29"), lease("b", "169.254.100.8/29")
	speaker := cilium.Client{ClusterUID: "cluster", Reader: c, Writer: c}
	neighbors := map[types.UID][]string{
		a.UID: {"169.254.100.2", "169.254.100.3"},
		b.UID: {"169.254.100.10", "169.254.100.11"},
	}
	add := func(l *api.NektarAddressLease) ([]string, error) {
		tunnel := &api.NektarTunnel{}
		tunnel.Status.Interface = "nkt" + l.Name
		tunnel.Spec.GRE.RemoteAddresses = neighbors[l.UID]
		tunnel.Spec.BGP = api.TunnelBGP{LocalASN: 65010, RemoteASN: 64512}
		return speaker.Configure(ctx, n, l, tunnel, &cilium.Selectors{})
	}
	awaitProjection := func(l *api.NektarAddressLease) {
		t.Helper()
		if observed, err := add(l); !errors.Is(err, cilium.ErrPending) || observed != nil {
			t.Fatalf("admitted a path without its projected configuration: %v %v", observed, err)
		}
	}
	aggregate := func() *unstructured.Unstructured {
		obj := resource("CiliumBGPClusterConfig", "nektar-node-"+string(n.UID))
		must(c.Get(ctx, client.ObjectKeyFromObject(obj), obj))
		return obj
	}
	other := resource("CiliumBGPClusterConfig", "other")
	other.Object["spec"] = map[string]any{"nodeSelector": map[string]any{"matchLabels": map[string]any{"zone": "cilium-only"}}}
	must(c.Create(ctx, other))
	if err := speaker.CanAdd(ctx, n, &cilium.Selectors{}); !errors.Is(err, cilium.ErrConflict) {
		t.Fatalf("preflight missed competing selector: %v", err)
	}
	if _, err := add(a); !errors.Is(err, cilium.ErrConflict) {
		t.Fatalf("missed CiliumNode selector: %v", err)
	}
	must(c.Delete(ctx, other))
	stale := resource("CiliumBGPNodeConfig", n.Name)
	stale.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "cilium.io/v2", Kind: "CiliumBGPClusterConfig", Name: "nektar-node-" + string(n.UID), UID: "previous", Controller: new(true)}})
	must(c.Create(ctx, stale))
	if err := speaker.CanAdd(ctx, n, &cilium.Selectors{}); !errors.Is(err, cilium.ErrConflict) {
		t.Fatalf("missed orphaned node configuration: %v", err)
	}
	remove := func(l *api.NektarAddressLease) {
		t.Helper()
		if err := speaker.Remove(ctx, l, false); !errors.Is(err, cilium.ErrPending) {
			t.Fatalf("expected peer config deletion: %v", err)
		}
		must(speaker.Remove(ctx, l, false))
	}
	if _, err := add(a); !errors.Is(err, cilium.ErrConflict) {
		t.Fatalf("used a stale projection: %v", err)
	}
	if err := speaker.CanAdd(ctx, n, &cilium.Selectors{}); !errors.Is(err, cilium.ErrConflict) {
		t.Fatalf("accepted previous owner UID: %v", err)
	}
	must(c.Delete(ctx, stale))
	awaitProjection(a)
	must(speaker.CanAdd(ctx, n, &cilium.Selectors{}))
	wrong := aggregate()
	instances, _, err := unstructured.NestedSlice(wrong.Object, "spec", "bgpInstances")
	must(err)
	peers := instances[0].(map[string]any)["peers"].([]any)
	peers[0].(map[string]any)["peerAddress"] = "169.254.100.10" // b's address
	must(unstructured.SetNestedSlice(wrong.Object, instances, "spec", "bgpInstances"))
	must(c.Update(ctx, wrong))
	if err := speaker.CanAdd(ctx, n, &cilium.Selectors{}); !errors.Is(err, cilium.ErrConflict) {
		t.Fatalf("missed neighbor outside its lease: %v", err)
	}
	awaitProjection(a)
	original := aggregate()
	speaker.Writer = membershipWrite{Writer: c, before: func() {
		original.SetAnnotations(map[string]string{"competing": "update"})
		must(c.Update(ctx, original))
	}}
	if _, err := add(b); !apierrors.IsConflict(err) {
		t.Fatalf("stale membership write: %v", err)
	}
	errLost := errors.New("lost update response")
	speaker.Writer = membershipWrite{Writer: c, after: errLost}
	if _, err := add(b); !errors.Is(err, errLost) {
		t.Fatalf("lost response: %v", err)
	}
	both := aggregate()
	if len(both.GetOwnerReferences()) != 2 || both.GetAnnotations()["competing"] != "update" {
		t.Fatal(both)
	}
	speaker.Writer = c
	awaitProjection(b)
	if both.GetResourceVersion() != aggregate().GetResourceVersion() {
		t.Error("replayed write on restart")
	}
	// Cilium can report sessions before the projected spec catches up.
	generated := resource("CiliumBGPNodeConfig", n.Name)
	generated.SetOwnerReferences([]metav1.OwnerReference{*metav1.NewControllerRef(both, both.GroupVersionKind())})
	generated.Object["spec"] = original.Object["spec"]
	established := func(l *api.NektarAddressLease) map[string]any {
		ips := neighbors[l.UID]
		return map[string]any{"name": "nektar-" + string(l.UID), "localASN": int64(65010), "peers": []any{
			map[string]any{"name": "a1", "peerAddress": ips[0], "peerASN": int64(64512), "peeringState": "established"},
			map[string]any{"name": "a2", "peerAddress": ips[1], "peerASN": int64(64512), "peeringState": "established"},
		}}
	}
	generated.Object["status"] = map[string]any{"bgpInstances": []any{established(a), established(b)}}
	must(c.Create(ctx, generated))
	must(speaker.CanAdd(ctx, n, &cilium.Selectors{}))
	awaitProjection(b)
	observed, err := add(a)
	must(err)
	if !slices.Equal(observed, neighbors[a.UID]) {
		t.Fatal("lost the incumbent during projection lag")
	}
	// Keep the departing peer config while either section still has it.
	peer := resource("CiliumBGPPeerConfig", "nektar-"+string(b.UID))
	generated.SetOwnerReferences(nil)
	awaitRemoval := func(section string) {
		t.Helper()
		must(c.Update(ctx, generated))
		if err := speaker.Remove(ctx, b, false); !errors.Is(err, cilium.ErrPending) {
			t.Fatalf("waiting for generated %s: %v", section, err)
		}
		must(c.Get(ctx, client.ObjectKeyFromObject(peer), peer))
	}
	awaitRemoval("status")
	generated.Object["status"] = map[string]any{"bgpInstances": []any{established(a)}}
	generated.Object["spec"] = both.Object["spec"]
	awaitRemoval("spec")
	generated.Object["spec"] = original.Object["spec"]
	must(c.Update(ctx, generated))
	remove(b)
	must(c.Delete(ctx, generated))
	after := aggregate()
	if !reflect.DeepEqual(original.Object["spec"], after.Object["spec"]) || !slices.Equal(original.GetOwnerReferences(), after.GetOwnerReferences()) {
		t.Fatal("sibling changed on removal")
	}
	awaitProjection(b)
	remove(a)
	awaitProjection(a)
	if !reflect.DeepEqual(both.Object["spec"], aggregate().Object["spec"]) {
		t.Error("membership depends on insertion order")
	}
	forged := speaker
	forged.ClusterUID = "other"
	if err := forged.Remove(ctx, a, false); !errors.Is(err, cilium.ErrConflict) {
		t.Fatalf("foreign removal: %v", err)
	}
	must(c.Delete(ctx, n))
	replacement := resource("CiliumBGPNodeConfig", n.Name)
	replacement.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "cilium.io/v2", Kind: "CiliumBGPClusterConfig", Name: "nektar-node-new", UID: "new", Controller: new(true)}})
	replacement.Object["spec"] = both.Object["spec"]
	must(c.Create(ctx, replacement))
	if err := speaker.Remove(ctx, b, true); !errors.Is(err, cilium.ErrPending) {
		t.Fatalf("abandon old peer configuration: %v", err)
	}
	must(speaker.Remove(ctx, b, true))
	unchanged := replacement.DeepCopy()
	must(c.Get(ctx, client.ObjectKeyFromObject(replacement), unchanged))
	if unchanged.GetResourceVersion() != replacement.GetResourceVersion() {
		t.Fatal("changed the replacement node configuration")
	}
	must(c.Delete(ctx, replacement))
	if err := speaker.Remove(ctx, a, false); !errors.Is(err, cilium.ErrPending) {
		t.Fatalf("last member deletion: %v", err)
	}
	remove(a)
	if err := c.Get(ctx, client.ObjectKeyFromObject(after), after); !apierrors.IsNotFound(err) {
		t.Fatalf("empty aggregate: %v", err)
	}
}
