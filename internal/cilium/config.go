package cilium

import (
	"context"
	"errors"
	"reflect"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

const (
	clusterConfig = "CiliumBGPClusterConfig"
	peerConfig    = "CiliumBGPPeerConfig"
	advertisement = "CiliumBGPAdvertisement"
	nodeConfig    = "CiliumBGPNodeConfig"
	leaseLabel    = "nektar.dvzr.io/lease"
)

var (
	ErrConflict    = errors.New("conflicting Cilium BGP configuration")
	ErrPending     = errors.New("waiting for Cilium BGP configuration")
	ErrObservation = errors.New("waiting for current IPv4 route counts from both Cilium BGP neighbors")
)

type Client struct {
	ClusterUID types.UID
	Reader     client.Reader
	Writer     client.Writer
}

// Selectors holds the cluster-wide selector snapshot for a single pass.
type Selectors struct {
	configs, nodes unstructured.UnstructuredList
	hosts          map[string]types.UID
}

// Keep the Cilium v2 wire format at the Kubernetes API boundary.
type object = map[string]any

func resource(kind, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("cilium.io/v2")
	u.SetKind(kind)
	u.SetName(name)
	return u
}

func bgpName(l *api.NektarAddressLease) string { return "nektar-" + string(l.UID) }

// Only the cluster-scoped reservation can own Cilium's cluster-scoped resources.
// Never adopt another controller's resources, even on a name match.
func (r Client) ownedConfig(ctx context.Context, l *api.NektarAddressLease, kind string) (*unstructured.Unstructured, error) {
	u := resource(kind, bgpName(l))
	err := r.Reader.Get(ctx, client.ObjectKeyFromObject(u), u)
	if err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(u, l) {
		return nil, ErrConflict
	}
	return u, nil
}

func (r Client) ensureConfig(ctx context.Context, l *api.NektarAddressLease, kind string, spec object) error {
	u, err := r.ownedConfig(ctx, l, kind)
	if err != nil {
		return err
	}
	return r.writeConfig(ctx, l, kind, u, spec, nil)
}

func (r Client) writeConfig(ctx context.Context, l *api.NektarAddressLease, kind string, u *unstructured.Unstructured, spec object, annotations map[string]string) error {
	if u == nil {
		u = resource(kind, bgpName(l))
		u.SetOwnerReferences([]metav1.OwnerReference{*metav1.NewControllerRef(l, api.GroupVersion.WithKind("NektarAddressLease"))})
		u.SetLabels(map[string]string{leaseLabel: string(l.UID)})
		u.SetAnnotations(annotations)
		u.Object["spec"] = spec
		return r.Writer.Create(ctx, u)
	}
	if u.GetDeletionTimestamp() != nil {
		return ErrPending
	}
	if u.GetLabels()[leaseLabel] != string(l.UID) {
		return ErrConflict
	}
	changed := !reflect.DeepEqual(u.Object["spec"], spec)
	for key, value := range annotations {
		if u.GetAnnotations()[key] != value {
			values := u.GetAnnotations()
			if values == nil {
				values = make(map[string]string)
			}
			values[key] = value
			u.SetAnnotations(values)
			changed = true
		}
	}
	if changed {
		u.Object["spec"] = spec
		return r.Writer.Update(ctx, u)
	}
	return nil
}

func (r Client) deleteConfig(ctx context.Context, l *api.NektarAddressLease, kind string) error {
	u, err := r.ownedConfig(ctx, l, kind)
	if err != nil || u == nil {
		return err
	}
	return r.deleteOwned(ctx, u)
}

func (r Client) deleteOwned(ctx context.Context, u *unstructured.Unstructured) error {
	if u.GetDeletionTimestamp() == nil {
		uid, rv := u.GetUID(), u.GetResourceVersion()
		if err := r.Writer.Delete(ctx, u, client.Preconditions{UID: &uid, ResourceVersion: &rv}); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return ErrPending
}

// Cilium selects CiliumNodes. A unique Kubernetes hostname alone is
// insufficient while the two objects disagree or labels are being copied.
func (s *Selectors) nodeLabels(ctx context.Context, reader client.Reader, n *corev1.Node) (labels.Set, error) {
	host := n.Labels[corev1.LabelHostname]
	if host == "" {
		return nil, ErrConflict
	}
	if s.configs.GetKind() == "" {
		// A failed list must never leave a partial snapshot for another lease.
		var next Selectors
		var all corev1.NodeList
		if err := reader.List(ctx, &all); err != nil {
			return nil, err
		}
		next.hosts = make(map[string]types.UID, len(all.Items))
		for i := range all.Items {
			node := &all.Items[i]
			key := node.Labels[corev1.LabelHostname]
			if _, exists := next.hosts[key]; exists {
				next.hosts[key] = ""
			} else {
				next.hosts[key] = node.UID
			}
		}
		next.nodes.SetGroupVersionKind(schema.GroupVersionKind{Group: "cilium.io", Version: "v2", Kind: "CiliumNodeList"})
		next.configs.SetGroupVersionKind(schema.GroupVersionKind{Group: "cilium.io", Version: "v2", Kind: clusterConfig + "List"})
		if err := reader.List(ctx, &next.nodes); err != nil {
			return nil, err
		}
		if err := reader.List(ctx, &next.configs); err != nil {
			return nil, err
		}
		*s = next
	}
	if s.hosts[host] != n.UID {
		return nil, ErrConflict
	}
	var result labels.Set
	for i := range s.nodes.Items {
		cn := &s.nodes.Items[i]
		current := cn.GetLabels()
		if current[corev1.LabelHostname] != host {
			continue
		}
		if cn.GetName() != n.Name || cn.GetDeletionTimestamp() != nil || result != nil {
			return nil, ErrConflict
		}
		for _, ref := range cn.GetOwnerReferences() {
			if ref.Kind == "Node" && ref.APIVersion == "v1" && ref.UID != n.UID {
				return nil, ErrConflict
			}
		}
		result = current
	}
	if result == nil {
		return nil, ErrConflict
	}
	return result, nil
}

func (r Client) checkNode(ctx context.Context, n *corev1.Node, snapshot *Selectors) error {
	actual, err := snapshot.nodeLabels(ctx, r.Reader, n)
	if err != nil {
		return err
	}
	configs := &snapshot.configs
	for i := range configs.Items {
		other := &configs.Items[i]
		if other.GetName() == nodeName(n.UID) {
			continue
		}
		raw, _, err := unstructured.NestedMap(other.Object, "spec", "nodeSelector")
		if err != nil {
			return err
		}
		var selector metav1.LabelSelector
		if raw != nil {
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw, &selector); err != nil {
				return err
			}
		}
		match, err := metav1.LabelSelectorAsSelector(&selector)
		if err != nil || match.Matches(actual) {
			return ErrConflict
		}
	}
	return nil
}

// Check the actual selector and membership before expanding cloud resources.
// Configure repeats the checks against a fresh aggregate before writing.
func (r Client) CanAdd(ctx context.Context, n *corev1.Node, snapshot *Selectors) error {
	if err := r.checkNode(ctx, n, snapshot); err != nil {
		return err
	}
	m, err := r.members(ctx, api.NodeReference{Name: n.Name, UID: n.UID})
	if err != nil {
		return err
	}
	if !m.canJoin() {
		return ErrConflict
	}
	if m.config.GetUID() != "" {
		selector, _, _ := unstructured.NestedMap(m.config.Object, "spec", "nodeSelector")
		if !reflect.DeepEqual(selector, nodeSelector(n.Labels[corev1.LabelHostname])) {
			return ErrConflict
		}
	}
	_, err = r.nodeBGP(ctx, n.Name, m.config)
	return err
}

func (r Client) checkSelectors(ctx context.Context, n *corev1.Node, l *api.NektarAddressLease, snapshot *Selectors) error {
	if n.Name != l.Spec.NodeRef.Name || n.UID != l.Spec.NodeRef.UID {
		return ErrConflict
	}
	if err := r.checkNode(ctx, n, snapshot); err != nil {
		return err
	}
	var ads unstructured.UnstructuredList
	ads.SetGroupVersionKind(schema.GroupVersionKind{Group: "cilium.io", Version: "v2", Kind: advertisement + "List"})
	if err := r.Reader.List(ctx, &ads, client.MatchingLabels{leaseLabel: string(l.UID)}); err != nil {
		return err
	}
	for i := range ads.Items {
		if ads.Items[i].GetName() != bgpName(l) || !metav1.IsControlledBy(&ads.Items[i], l) {
			return ErrConflict
		}
	}
	return nil
}

func peerSpec(l *api.NektarAddressLease, device string) object {
	return object{
		"ebgpMultihop": int64(2),
		"transport":    object{"sourceInterface": device, "peerPort": int64(179)},
		"timers":       object{"connectRetryTimeSeconds": int64(5), "holdTimeSeconds": int64(30), "keepAliveTimeSeconds": int64(10)},
		"families":     []any{object{"afi": "ipv4", "safi": "unicast", "advertisements": object{"matchLabels": object{leaseLabel: string(l.UID)}}}},
	}
}

// Pass the aggregate to verify Cilium's projection. A drain must also
// inspect stale or ownerless objects for the exact departing member.
func (r Client) nodeBGP(ctx context.Context, node string, owner *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	u := resource(nodeConfig, node)
	err := r.Reader.Get(ctx, client.ObjectKey{Name: node}, u)
	if err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if owner != nil && (owner.GetUID() == "" || !metav1.IsControlledBy(u, owner) || u.GetDeletionTimestamp() != nil) {
		return nil, ErrConflict
	}
	return u, nil
}

func (r Client) Configure(ctx context.Context, n *corev1.Node, l *api.NektarAddressLease, t *api.NektarTunnel, selectors *Selectors, expected int32) (api.BGPStatus, error) {
	if err := r.checkSelectors(ctx, n, l, selectors); err != nil {
		return api.BGPStatus{}, err
	}
	m, err := r.members(ctx, l.Spec.NodeRef)
	if err != nil {
		return api.BGPStatus{}, err
	}
	if err := r.ensureConfig(ctx, l, peerConfig, peerSpec(l, t.Status.Interface)); err != nil {
		return api.BGPStatus{}, err
	}
	if err := r.change(ctx, m, l, n.Labels[corev1.LabelHostname], instanceSpec(l, t)); err != nil {
		return api.BGPStatus{}, err
	}
	return r.observed(ctx, m.config, l, t, expected)
}

func (r Client) observed(ctx context.Context, cfg *unstructured.Unstructured, l *api.NektarAddressLease, t *api.NektarTunnel, expected int32) (api.BGPStatus, error) {
	if !effective(cfg, l, t) {
		return api.BGPStatus{}, ErrConflict
	}
	u, err := r.nodeBGP(ctx, l.Spec.NodeRef.Name, cfg)
	if err != nil {
		return api.BGPStatus{}, err
	}
	if u != nil {
		if _, present := instance(u, "spec", bgpName(l)); !present {
			// A new member can lag its siblings. Ignore stale status until
			// Cilium projects the requested instance.
			u = nil
		} else if !effective(u, l, t) {
			return api.BGPStatus{}, ErrConflict
		}
	}
	return observe(u, l, t, expected), nil
}

func (r Client) Remove(ctx context.Context, l *api.NektarAddressLease, lost bool) error {
	m, err := r.members(ctx, l.Spec.NodeRef)
	if err != nil {
		return err
	}
	if err := r.change(ctx, m, l, "", nil); err != nil {
		return err
	}
	u, err := r.nodeBGP(ctx, l.Spec.NodeRef.Name, nil)
	if err != nil {
		return err
	}
	if u != nil {
		owner := metav1.GetControllerOf(u)
		_, desired := instance(u, "spec", bgpName(l))
		_, applied := instance(u, "status", bgpName(l))
		if (desired || applied) && (!lost || owner != nil && owner.Name == nodeName(l.Spec.NodeRef.UID)) {
			return ErrPending
		}
	}
	return r.deleteConfig(ctx, l, peerConfig)
}

// ClusterIPBlock reads declared intent. The administrator must roll it out
// on every eligible node before selecting external ClusterIP addresses.
func (r Client) ClusterIPBlock(ctx context.Context, namespace string) string {
	var config corev1.ConfigMap
	if err := r.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "cilium-config"}, &config); err != nil {
		return "ExternalClusterIPUnknown"
	}
	v, found := config.Data["bpf-lb-external-clusterip"]
	switch {
	case !found || v == "false":
		return "ExternalClusterIPDisabled"
	case v == "true":
		return ""
	default:
		return "ExternalClusterIPUnknown"
	}
}

// HasSession checks the existing member before retaining any grant during
// incomplete discovery or a cloud outage. It does not repair configuration.
func (r Client) HasSession(ctx context.Context, n *corev1.Node, l *api.NektarAddressLease, t *api.NektarTunnel, selectors *Selectors) (bool, error) {
	if err := r.checkSelectors(ctx, n, l, selectors); err != nil {
		return false, err
	}
	m, err := r.members(ctx, l.Spec.NodeRef)
	if err != nil {
		return false, err
	}
	spec, _, _ := unstructured.NestedMap(m.config.Object, "spec")
	if !reflect.DeepEqual(spec["nodeSelector"], nodeSelector(n.Labels[corev1.LabelHostname])) {
		return false, ErrConflict
	}
	peer, err := r.ownedConfig(ctx, l, peerConfig)
	if err != nil {
		return false, err
	}
	if peer == nil || peer.GetDeletionTimestamp() != nil || !reflect.DeepEqual(peer.Object["spec"], peerSpec(l, t.Status.Interface)) {
		return false, ErrConflict
	}
	status, err := r.observed(ctx, m.config, l, t, 0)
	return len(status.Established) > 0, err
}
