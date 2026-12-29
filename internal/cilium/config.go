package cilium

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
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
	Reader client.Reader
	Writer client.Writer
}

// Selectors holds the cluster-wide selector snapshot for a single pass.
type Selectors struct {
	configs unstructured.UnstructuredList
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

func (r Client) ensureConfig(ctx context.Context, l *api.NektarAddressLease, kind string, spec object) (*unstructured.Unstructured, error) {
	u, err := r.ownedConfig(ctx, l, kind)
	if err != nil {
		return nil, err
	}
	return r.writeConfig(ctx, l, kind, u, spec, nil)
}

func (r Client) writeConfig(ctx context.Context, l *api.NektarAddressLease, kind string, u *unstructured.Unstructured, spec object, annotations map[string]string) (*unstructured.Unstructured, error) {
	if u == nil {
		u = resource(kind, bgpName(l))
		u.SetOwnerReferences([]metav1.OwnerReference{*metav1.NewControllerRef(l, api.GroupVersion.WithKind("NektarAddressLease"))})
		u.SetLabels(map[string]string{leaseLabel: string(l.UID)})
		u.SetAnnotations(annotations)
		u.Object["spec"] = spec
		return u, r.Writer.Create(ctx, u)
	}
	if u.GetDeletionTimestamp() != nil {
		return nil, ErrPending
	}
	if u.GetLabels()[leaseLabel] != string(l.UID) {
		return nil, ErrConflict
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
		return u, r.Writer.Update(ctx, u)
	}
	return u, nil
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

func (r Client) checkSelectors(ctx context.Context, n *corev1.Node, l *api.NektarAddressLease, snapshot *Selectors) error {
	configs := &snapshot.configs
	host := n.Labels[corev1.LabelHostname]
	if host == "" {
		return ErrConflict
	}
	var matches corev1.NodeList
	if err := r.Reader.List(ctx, &matches, client.MatchingLabels{corev1.LabelHostname: host}); err != nil {
		return err
	}
	if len(matches.Items) != 1 || matches.Items[0].UID != n.UID {
		return ErrConflict
	}
	// Each managed selector targets a distinct, verified hostname. Other
	// nodes can share the same cluster-wide snapshot for this pass.
	if configs.GetKind() == "" {
		configs.SetGroupVersionKind(schema.GroupVersionKind{Group: "cilium.io", Version: "v2", Kind: clusterConfig + "List"})
		if err := r.Reader.List(ctx, configs); err != nil {
			return err
		}
	}
	for i := range configs.Items {
		other := &configs.Items[i]
		if other.GetName() == bgpName(l) && metav1.IsControlledBy(other, l) {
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
		if err != nil || match.Matches(labels.Set(n.Labels)) {
			return ErrConflict
		}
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

func clusterSpec(l *api.NektarAddressLease, host string, t *api.NektarTunnel) object {
	var peers []any
	for i, ip := range t.Spec.GRE.RemoteAddresses {
		peers = append(peers, object{"name": fmt.Sprintf("a%d", i+1), "peerASN": int64(t.Spec.BGP.RemoteASN), "peerAddress": ip, "peerConfigRef": object{"name": bgpName(l)}})
	}
	return object{"nodeSelector": object{"matchLabels": object{corev1.LabelHostname: host}},
		"bgpInstances": []any{object{"name": bgpName(l), "localASN": int64(t.Spec.BGP.LocalASN), "peers": peers}}}
}

func (r Client) nodeBGP(ctx context.Context, node string) (*unstructured.Unstructured, error) {
	u := resource(nodeConfig, node)
	err := r.Reader.Get(ctx, client.ObjectKey{Name: node}, u)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return u, err
}

func (r Client) Configure(ctx context.Context, n *corev1.Node, l *api.NektarAddressLease, t *api.NektarTunnel, selectors *Selectors, expected int32) (api.BGPStatus, error) {
	if err := r.checkSelectors(ctx, n, l, selectors); err != nil {
		return api.BGPStatus{}, err
	}
	if _, err := r.ensureConfig(ctx, l, peerConfig, peerSpec(l, t.Status.Interface)); err != nil {
		return api.BGPStatus{}, err
	}
	cfg, err := r.ensureConfig(ctx, l, clusterConfig, clusterSpec(l, n.Labels[corev1.LabelHostname], t))
	if err != nil {
		return api.BGPStatus{}, err
	}
	u, err := r.nodeBGP(ctx, n.Name)
	if err != nil {
		return api.BGPStatus{}, err
	}
	if u != nil && !metav1.IsControlledBy(u, cfg) {
		return api.BGPStatus{}, ErrConflict
	}
	return observe(u, l, t, expected), nil
}

func (r Client) Remove(ctx context.Context, l *api.NektarAddressLease) error {
	if err := r.deleteConfig(ctx, l, clusterConfig); err != nil {
		return err
	}
	u, err := r.nodeBGP(ctx, l.Spec.NodeRef.Name)
	if err != nil {
		return err
	}
	if u != nil {
		owner := metav1.GetControllerOf(u)
		if owner != nil && owner.Name == bgpName(l) {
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
	cfg, err := r.ownedConfig(ctx, l, clusterConfig)
	if err != nil || cfg == nil || cfg.GetDeletionTimestamp() != nil {
		return false, err
	}
	u, err := r.nodeBGP(ctx, n.Name)
	if err != nil || u == nil {
		return false, err
	}
	if !metav1.IsControlledBy(u, cfg) {
		return false, ErrConflict
	}
	return len(observe(u, l, t, 0).Established) > 0, nil
}
