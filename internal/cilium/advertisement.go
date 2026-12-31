package cilium

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	"github.com/dvzrio/nektar/internal/services"
)

const checkpoint = "nektar.dvzr.io/admissions"

type Grants map[services.Key]string

// Advertisement retains the resource version read for a conditional update.
type Advertisement struct {
	source   *unstructured.Unstructured
	Admitted Grants
	exact    bool
}

// Matches requires the live selector and the recorded Service identities.
func (a *Advertisement) Matches(grants Grants) bool {
	if len(grants) == 0 {
		return a == nil
	}
	return a != nil && a.exact && maps.Equal(a.Admitted, grants)
}

// One namespace and one address kind per rule prevent a cross product
// between the names and namespaces selected by a gateway.
func serviceSpec(intent *api.GatewayServices, grants Grants) (object, error) {
	type group struct{ namespace, kind string }
	groups := make(map[group][]string)
	for k := range grants {
		id := group{k.Namespace, k.AddressType}
		groups[id] = append(groups[id], k.Name)
	}
	ordered := slices.SortedFunc(maps.Keys(groups), func(a, b group) int {
		return cmp.Or(cmp.Compare(a.namespace, b.namespace), cmp.Compare(a.kind, b.kind))
	})
	var rules []any
	for _, id := range ordered {
		names := groups[id]
		slices.Sort(names)
		sel := intent.Selector.DeepCopy()
		sel.MatchExpressions = append(sel.MatchExpressions,
			metav1.LabelSelectorRequirement{Key: "io.kubernetes.service.namespace", Operator: "In", Values: []string{id.namespace}},
			metav1.LabelSelectorRequirement{Key: "io.kubernetes.service.name", Operator: "In", Values: names})
		selector, err := runtime.DefaultUnstructuredConverter.ToUnstructured(sel)
		if err != nil {
			return nil, err
		}
		rules = append(rules, object{"advertisementType": "Service", "service": object{"addresses": []any{id.kind}}, "selector": selector})
	}
	return object{"advertisements": rules}, nil
}

func (g Grants) encode() (string, error) {
	entries := make(map[string]string, len(g))
	for k, v := range g {
		entries[k.Namespace+"/"+k.Name+"/"+k.AddressType] = v
	}
	data, err := json.Marshal(entries)
	return string(data), err
}

// Recover the installed selector, then verify every rule against the
// checkpoint before using any of its grants.
func readAdvertisement(u *unstructured.Unstructured, intent *api.GatewayServices, rows []services.Resolved) *Advertisement {
	a := &Advertisement{source: u}
	if u.GetDeletionTimestamp() != nil || intent == nil {
		return a
	}
	raw := u.GetAnnotations()[checkpoint]
	var entries map[string]string
	if json.Unmarshal([]byte(raw), &entries) != nil || len(entries) == 0 {
		return a
	}
	prior := make(Grants, len(entries))
	for name, digest := range entries {
		parts := strings.Split(name, "/")
		data, err := hex.DecodeString(digest)
		if err != nil || len(data) != sha256.Size || len(parts) != 3 || len(validation.IsDNS1123Label(parts[0])) != 0 || len(validation.IsDNS1123Label(parts[1])) != 0 ||
			(parts[2] != "ClusterIP" && parts[2] != "LoadBalancerIP") {
			return a
		}
		prior[services.Key{Namespace: parts[0], Name: parts[1], AddressType: parts[2]}] = digest
	}
	value, _, _ := unstructured.NestedFieldNoCopy(u.Object, "spec", "advertisements")
	rules, _ := value.([]any)
	if len(rules) == 0 {
		return a
	}
	first, _ := rules[0].(object)
	selector, _ := first["selector"].(object)
	var old api.GatewayServices
	if selector == nil || runtime.DefaultUnstructuredConverter.FromUnstructured(selector, &old.Selector) != nil {
		return a
	}
	old.Selector.MatchExpressions = slices.DeleteFunc(old.Selector.MatchExpressions, func(r metav1.LabelSelectorRequirement) bool {
		return services.ReservedLabel(r.Key)
	})
	spec, err := serviceSpec(&old, prior)
	if err != nil || !reflect.DeepEqual(spec, u.Object["spec"]) {
		return a
	}
	if equality.Semantic.DeepEqual(old.Selector, intent.Selector) {
		canonical, _ := json.Marshal(entries)
		a.exact = string(canonical) == raw
		a.Admitted = prior
		return a
	}
	// Only readable Services selected by both rules have a prior grant.
	sel, err := services.Selector(&old.Selector)
	if err == nil {
		a.Admitted = make(Grants)
		for _, row := range rows {
			if digest, ok := prior[row.Key]; ok && sel.Matches(row.Labels) {
				a.Admitted[row.Key] = digest
			}
		}
	}
	return a
}

func (r Client) Advertisement(ctx context.Context, l *api.NektarAddressLease, intent *api.GatewayServices, rows []services.Resolved) (*Advertisement, error) {
	u, err := r.ownedConfig(ctx, l, advertisement)
	if err != nil || u == nil {
		return nil, err
	}
	// A different peer can select this object. Withdraw it as its owner.
	if u.GetLabels()[leaseLabel] != string(l.UID) {
		return &Advertisement{source: u}, nil
	}
	return readAdvertisement(u, intent, rows), nil
}

func (r Client) Advertise(ctx context.Context, intent *api.GatewayServices, l *api.NektarAddressLease, current *Advertisement, grants Grants) error {
	if current.Matches(grants) {
		return nil
	}
	if len(grants) == 0 {
		return r.deleteOwned(ctx, current.source)
	}
	spec, err := serviceSpec(intent, grants)
	if err != nil {
		return err
	}
	data, err := grants.encode()
	if err != nil {
		return err
	}
	var u *unstructured.Unstructured
	if current != nil {
		u = current.source
	}
	return r.writeConfig(ctx, l, advertisement, u, spec, map[string]string{checkpoint: data})
}

func (r Client) Unpublish(ctx context.Context, l *api.NektarAddressLease) error {
	return r.deleteConfig(ctx, l, advertisement)
}
