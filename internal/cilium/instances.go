package cilium

import (
	"cmp"
	"context"
	"fmt"
	"net/netip"
	"reflect"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

const (
	clusterLabel = "nektar.dvzr.io/cluster-uid"
	nodeLabel    = "nektar.dvzr.io/node-uid"
	// MaxInstances is Cilium's per-node BGP instance limit.
	MaxInstances = 16
)

func nodeName(id types.UID) string { return "nektar-node-" + string(id) }

func peerName(i int) string { return fmt.Sprintf("a%d", i+1) }

func instanceSpec(l *api.NektarAddressLease, t *api.NektarTunnel) object {
	var peers []any
	for i, ip := range t.Spec.GRE.RemoteAddresses {
		peers = append(peers, object{"name": peerName(i), "peerASN": int64(t.Spec.BGP.RemoteASN), "peerAddress": ip, "peerConfigRef": object{"name": bgpName(l)}})
	}
	return object{"name": bgpName(l), "localASN": int64(t.Spec.BGP.LocalASN), "peers": peers}
}

func nodeSelector(host string) object {
	return object{"matchLabels": object{corev1.LabelHostname: host}}
}

func memberRef(l *api.NektarAddressLease) metav1.OwnerReference {
	return metav1.OwnerReference{APIVersion: api.GroupVersion.String(), Kind: "NektarAddressLease", UID: l.UID, Name: l.Name}
}

// Membership is durable on the cluster config. Never reconstruct it from
// ready tunnels, which omit pending and draining siblings.
type membership struct {
	config    *unstructured.Unstructured
	instances []any
	owners    []metav1.OwnerReference
	ambiguous bool
}

// A drifted peer must not take another lease's address. Existing members
// can still be repaired or removed while new membership is blocked.
func (m *membership) canJoin() bool {
	return !m.ambiguous && len(m.instances) < MaxInstances
}

func (m *membership) selects(host string) bool {
	selector, _, _ := unstructured.NestedFieldNoCopy(m.config.Object, "spec", "nodeSelector")
	return reflect.DeepEqual(selector, nodeSelector(host))
}

func (r Client) members(ctx context.Context, node api.NodeReference) (*membership, error) {
	u := resource(clusterConfig, nodeName(node.UID))
	err := r.Reader.Get(ctx, client.ObjectKeyFromObject(u), u)
	labels := map[string]string{clusterLabel: string(r.ClusterUID), nodeLabel: string(node.UID)}
	if err != nil {
		if client.IgnoreNotFound(err) != nil {
			return nil, err
		}
		u.SetLabels(labels)
		return &membership{config: u}, nil
	}
	if u.GetDeletionTimestamp() != nil {
		return nil, ErrPending
	}
	for k, v := range labels {
		if u.GetLabels()[k] != v {
			return nil, ErrConflict
		}
	}
	instances, _, err := unstructured.NestedSlice(u.Object, "spec", "bgpInstances")
	owners := u.GetOwnerReferences()
	if err != nil || len(instances) == 0 || len(instances) != len(owners) {
		return nil, ErrConflict
	}
	names := make(map[string]object, len(instances))
	for _, raw := range instances {
		m, _ := raw.(object)
		name, _ := m["name"].(string)
		if name == "" || names[name] != nil {
			return nil, ErrConflict
		}
		names[name] = m
	}
	result := &membership{config: u, instances: instances, owners: owners}
	addresses := make(map[netip.Addr]bool)
	for _, ref := range owners {
		var owner api.NektarAddressLease
		if err := r.Reader.Get(ctx, client.ObjectKey{Name: ref.Name}, &owner); err != nil {
			if client.IgnoreNotFound(err) == nil {
				return nil, ErrConflict
			}
			return nil, err
		}
		member := names[bgpName(&owner)]
		if ref != memberRef(&owner) || owner.Spec.NodeRef != node || member == nil {
			return nil, ErrConflict
		}
		delete(names, bgpName(&owner))
		inside, err := netip.ParsePrefix(owner.Spec.InsideCIDR)
		peers, _ := member["peers"].([]any)
		if err != nil || len(peers) != 2 {
			result.ambiguous = true
		}
		for _, raw := range peers {
			peer, _ := raw.(object)
			address, _ := peer["peerAddress"].(string)
			ip, err := netip.ParseAddr(address)
			if err != nil || !inside.Contains(ip) || addresses[ip] {
				result.ambiguous = true
			}
			addresses[ip] = true
		}
	}
	return result, nil
}

// Add or remove just one lease. The read version guards the full change,
// including the owner references. Retry conflicts from a fresh read.
func (r Client) change(ctx context.Context, m *membership, l *api.NektarAddressLease, host string, desired object) error {
	u := m.config
	index := slices.IndexFunc(m.instances, func(raw any) bool { return raw.(object)["name"] == bgpName(l) })
	if desired == nil {
		if index < 0 {
			return nil
		}
		if len(m.instances) == 1 {
			return r.deleteOwned(ctx, u)
		}
		m.instances = slices.Delete(m.instances, index, index+1)
		m.owners = slices.DeleteFunc(m.owners, func(o metav1.OwnerReference) bool { return o.UID == l.UID })
	} else {
		if u.GetResourceVersion() == "" {
			u.Object["spec"] = object{"nodeSelector": nodeSelector(host)}
		} else if !m.selects(host) {
			return ErrConflict
		}
		switch {
		case index < 0:
			if !m.canJoin() {
				return ErrConflict
			}
			m.instances = append(m.instances, desired)
			m.owners = append(m.owners, memberRef(l))
			slices.SortFunc(m.instances, func(a, b any) int { return cmp.Compare(a.(object)["name"].(string), b.(object)["name"].(string)) })
			slices.SortFunc(m.owners, func(a, b metav1.OwnerReference) int { return cmp.Compare(a.UID, b.UID) })
		case reflect.DeepEqual(m.instances[index], desired):
			return nil
		default:
			m.instances[index] = desired
		}
	}
	u.SetOwnerReferences(m.owners)
	u.Object["spec"].(object)["bgpInstances"] = m.instances
	if u.GetResourceVersion() == "" {
		return r.Writer.Create(ctx, u)
	}
	return r.Writer.Update(ctx, u)
}
