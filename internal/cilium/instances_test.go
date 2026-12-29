package cilium

import (
	"errors"
	"fmt"
	"testing"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestMemberLimit(t *testing.T) {
	l := &api.NektarAddressLease{}
	l.UID = "next"
	m := &membership{config: resource(clusterConfig, nodeName(l.Spec.NodeRef.UID))}
	m.config.SetResourceVersion("5")
	m.config.Object["spec"] = object{"nodeSelector": nodeSelector("edge")}
	for i := range MaxInstances {
		m.instances = append(m.instances, object{"name": fmt.Sprint(i)})
	}
	if err := (Client{}).change(t.Context(), m, l, "edge", object{"name": bgpName(l)}); !errors.Is(err, ErrConflict) {
		t.Fatalf("exceeded instance limit: %v", err)
	}
}

func TestCiliumNodeIdentity(t *testing.T) {
	n := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "edge", UID: "current", Labels: map[string]string{core.LabelHostname: "edge"}}}
	cn := resource("CiliumNode", "edge")
	cn.SetLabels(n.Labels)
	old := cn.DeepCopy()
	old.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "v1", Kind: "Node", Name: n.Name, UID: "old"}})
	other := cn.DeepCopy()
	other.SetName("other")
	for _, nodes := range []*unstructured.Unstructured{old, other} {
		builder := fake.NewClientBuilder().WithObjects(n, nodes)
		if nodes == other {
			builder.WithObjects(cn)
		}
		if _, err := (&Selectors{}).nodeLabels(t.Context(), builder.Build(), n); !errors.Is(err, ErrConflict) {
			t.Fatalf("accepted foreign or ambiguous node: %v", err)
		}
	}
}
