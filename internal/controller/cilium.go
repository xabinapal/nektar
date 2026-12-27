package controller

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

var errBGPConflict = errors.New("conflicting Cilium BGP configuration")

// Keep the Cilium v2 wire format at the Kubernetes API boundary.
type object = map[string]any

func cilium(kind, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("cilium.io/v2")
	u.SetKind(kind)
	u.SetName(name)
	return u
}

func bgpName(l *api.NektarAddressLease) string { return "nektar-" + string(l.UID) }

// Only the cluster-scoped reservation can own Cilium's cluster-scoped resources.
// Never adopt another controller's resources, even on a name match.
func (r *reconciler) ownedConfig(ctx context.Context, l *api.NektarAddressLease, kind string) (*unstructured.Unstructured, error) {
	u := cilium(kind, bgpName(l))
	err := r.reader.Get(ctx, client.ObjectKeyFromObject(u), u)
	if err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(u, l) {
		return nil, errBGPConflict
	}
	return u, nil
}

func (r *reconciler) ensureConfig(ctx context.Context, l *api.NektarAddressLease, kind string, spec object) (*unstructured.Unstructured, error) {
	u, err := r.ownedConfig(ctx, l, kind)
	if err != nil {
		return nil, err
	}
	if u == nil {
		u = cilium(kind, bgpName(l))
		u.SetOwnerReferences([]metav1.OwnerReference{*metav1.NewControllerRef(l, api.GroupVersion.WithKind("NektarAddressLease"))})
		u.SetLabels(map[string]string{leaseLabel: string(l.UID)})
		u.Object["spec"] = spec
		return u, r.Create(ctx, u)
	}
	return r.updateConfig(ctx, l, u, spec)
}

func (r *reconciler) updateConfig(ctx context.Context, l *api.NektarAddressLease, u *unstructured.Unstructured, spec object) (*unstructured.Unstructured, error) {
	if u.GetDeletionTimestamp() != nil {
		return nil, errPending
	}
	if u.GetLabels()[leaseLabel] != string(l.UID) {
		return nil, errBGPConflict
	}
	if !reflect.DeepEqual(u.Object["spec"], spec) {
		u.Object["spec"] = spec
		return u, r.Update(ctx, u)
	}
	return u, nil
}

func (r *reconciler) deleteConfig(ctx context.Context, l *api.NektarAddressLease, kind string) error {
	u, err := r.ownedConfig(ctx, l, kind)
	if err != nil || u == nil {
		return err
	}
	if u.GetDeletionTimestamp() == nil {
		uid, rv := u.GetUID(), u.GetResourceVersion()
		if err := r.Delete(ctx, u, client.Preconditions{UID: &uid, ResourceVersion: &rv}); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return errPending
}

func (r *reconciler) checkSelectors(ctx context.Context, n *corev1.Node, l *api.NektarAddressLease, configs *unstructured.UnstructuredList) error {
	host := n.Labels[corev1.LabelHostname]
	if host == "" {
		return errBGPConflict
	}
	var matches corev1.NodeList
	if err := r.reader.List(ctx, &matches, client.MatchingLabels{corev1.LabelHostname: host}); err != nil {
		return err
	}
	if len(matches.Items) != 1 || matches.Items[0].UID != n.UID {
		return errBGPConflict
	}
	// Each managed selector targets a distinct, verified hostname. Other
	// nodes can share the same cluster-wide snapshot for this pass.
	if configs.GetKind() == "" {
		configs.SetGroupVersionKind(schema.GroupVersionKind{Group: "cilium.io", Version: "v2", Kind: clusterConfig + "List"})
		if err := r.reader.List(ctx, configs); err != nil {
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
			return errBGPConflict
		}
	}
	var ads unstructured.UnstructuredList
	ads.SetGroupVersionKind(schema.GroupVersionKind{Group: "cilium.io", Version: "v2", Kind: advertisement + "List"})
	if err := r.reader.List(ctx, &ads, client.MatchingLabels{leaseLabel: string(l.UID)}); err != nil {
		return err
	}
	for i := range ads.Items {
		if ads.Items[i].GetName() != bgpName(l) || !metav1.IsControlledBy(&ads.Items[i], l) {
			return errBGPConflict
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

func (r *reconciler) nodeBGP(ctx context.Context, node string) (*unstructured.Unstructured, error) {
	u := cilium(nodeConfig, node)
	err := r.reader.Get(ctx, client.ObjectKey{Name: node}, u)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return u, err
}
