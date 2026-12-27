package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

// Cilium reports per-neighbor counts, not the list of prefixes. Never infer
// two paths from the two neighbors on the same Connect peer.
func observe(u *unstructured.Unstructured, l *api.NektarAddressLease, t *api.NektarTunnel, expected int32) api.BGPStatus {
	result := api.BGPStatus{Node: l.Spec.NodeRef.Name, ExpectedIPv4: expected}
	if u == nil {
		return result
	}
	instances, _, _ := unstructured.NestedSlice(u.Object, "status", "bgpInstances")
	if len(instances) != 1 {
		return result
	}
	instance, _ := instances[0].(object)
	if instance["name"] != bgpName(l) || instance["localASN"] != int64(t.Spec.BGP.LocalASN) {
		return result
	}
	peers, _, _ := unstructured.NestedSlice(instance, "peers")
	matched := 0
	for i, ip := range t.Spec.GRE.RemoteAddresses {
		for _, item := range peers {
			p, _ := item.(object)
			if p["peerAddress"] != ip || p["name"] != fmt.Sprintf("a%d", i+1) || p["peerASN"] != int64(t.Spec.BGP.RemoteASN) || p["peeringState"] != "established" {
				continue
			}
			result.Established = append(result.Established, ip)
			counts, _, _ := unstructured.NestedSlice(p, "routeCount")
			for _, item := range counts {
				c, _ := item.(object)
				if c["afi"] == "ipv4" && c["safi"] == "unicast" && c["advertised"] == int64(expected) {
					matched++
					break
				}
			}
			break
		}
	}
	result.RoutesMatched = matched > 0 && matched == len(result.Established)
	return result
}

// Keep the original label restrictions live in Cilium as well. A removed
// opt-in label must stop publication even while the Controller is down.
func serviceSpec(g *api.NektarGateway, names []string) (object, error) {
	sel := g.Spec.Services.Selector.DeepCopy()
	sel.MatchExpressions = append(sel.MatchExpressions,
		metav1.LabelSelectorRequirement{Key: "io.kubernetes.service.namespace", Operator: "In", Values: []string{g.Namespace}},
		metav1.LabelSelectorRequirement{Key: "io.kubernetes.service.name", Operator: "In", Values: names})
	selector, err := runtime.DefaultUnstructuredConverter.ToUnstructured(sel)
	if err != nil {
		return nil, err
	}
	return object{"advertisements": []any{object{"advertisementType": "Service", "service": object{"addresses": []any{"LoadBalancerIP"}}, "selector": selector}}}, nil
}

// Restrict existing advertisements independently of new placement. A label
// change on a Gateway does not affect a selector already installed in Cilium.
func (r *reconciler) restrict(ctx context.Context, g *api.NektarGateway, nodes []corev1.Node, owned map[types.UID]*api.NektarAddressLease, services []service) error {
	selector, invalid := metav1.LabelSelectorAsSelector(&g.Spec.Placement.NodeSelector)
	var pending error
	for id, l := range owned {
		u, err := r.ownedConfig(ctx, l, advertisement)
		if err != nil {
			if errors.Is(err, errBGPConflict) {
				continue // Never touch foreign objects.
			}
			return err
		}
		if u == nil {
			continue
		}
		var keep []string
		if invalid == nil && !l.Status.Draining && slices.ContainsFunc(nodes, func(n corev1.Node) bool {
			return n.UID == id && selector.Matches(labels.Set(n.Labels))
		}) {
			prior := admitted(u)
			for _, s := range services {
				if s.eligible(l.Spec.NodeRef.Name) && prior[s.Name] {
					keep = append(keep, s.Name)
				}
			}
		}
		if len(keep) > 0 {
			var t api.NektarTunnel
			if err := r.reader.Get(ctx, client.ObjectKey{Name: tunnelName(l)}, &t); err != nil {
				if client.IgnoreNotFound(err) != nil {
					return err
				}
			} else if t.Spec.GatewayRef == l.Spec.GatewayRef && t.Spec.NodeRef == l.Spec.NodeRef &&
				t.Spec.AssignmentGeneration == l.Spec.AssignmentGeneration && t.Spec.AWS.ConnectPeerID == l.Status.ConnectPeerID &&
				(observedStatus(&t, "HostObserved", metav1.ConditionFalse) || observedStatus(&t, "CiliumAttached", metav1.ConditionFalse)) {
				keep = nil
			}
		}
		if len(keep) == 0 {
			err = r.deleteConfig(ctx, l, advertisement)
		} else {
			spec, e := serviceSpec(g, keep)
			if e != nil {
				return e
			}
			_, err = r.updateConfig(ctx, l, u, spec)
		}
		if err != nil {
			pending = err
		}
	}
	return pending
}

// A surviving neighbor keeps existing Services even when another Service
// loses eligibility. Only a fully established pair can admit new names.
func admitted(u *unstructured.Unstructured) map[string]bool {
	if u == nil || u.GetDeletionTimestamp() != nil {
		return nil
	}
	ads, _, _ := unstructured.NestedSlice(u.Object, "spec", "advertisements")
	if len(ads) != 1 {
		return nil
	}
	ad, _ := ads[0].(object)
	exprs, _, _ := unstructured.NestedSlice(ad, "selector", "matchExpressions")
	// Only serviceSpec's final pair is ours. User expressions may use the same keys.
	if len(exprs) < 2 {
		return nil
	}
	ns, _ := exprs[len(exprs)-2].(object)
	name, _ := exprs[len(exprs)-1].(object)
	if ns["key"] != "io.kubernetes.service.namespace" || ns["operator"] != "In" ||
		name["key"] != "io.kubernetes.service.name" || name["operator"] != "In" {
		return nil
	}
	names, _, _ := unstructured.NestedStringSlice(name, "values")
	prior := make(map[string]bool, len(names))
	for _, n := range names {
		prior[n] = true
	}
	return prior
}

func (r *reconciler) publish(ctx context.Context, g *api.NektarGateway, n *corev1.Node, l *api.NektarAddressLease, t *api.NektarTunnel, services []service, configs *unstructured.UnstructuredList) error {
	if !current(t, "HostObserved") || !current(t, "CiliumAttached") || t.Status.Interface == "" {
		return r.deleteConfig(ctx, l, advertisement)
	}
	if err := r.checkSelectors(ctx, n, l, configs); err != nil {
		if errors.Is(err, errBGPConflict) {
			if withdraw := r.deleteConfig(ctx, l, advertisement); withdraw != nil {
				return withdraw
			}
		}
		return err
	}
	if _, err := r.ensureConfig(ctx, l, peerConfig, peerSpec(l, t.Status.Interface)); err != nil {
		return err
	}
	cfg, err := r.ensureConfig(ctx, l, clusterConfig, clusterSpec(l, n.Labels[corev1.LabelHostname], t))
	if err != nil {
		return err
	}
	u, err := r.nodeBGP(ctx, n.Name)
	if err != nil {
		return err
	}
	if u != nil && !metav1.IsControlledBy(u, cfg) {
		return errBGPConflict
	}
	ips := map[string]bool{}
	for _, s := range services {
		if s.eligible(n.Name) {
			for _, ip := range s.IPv4 {
				ips[ip] = true
			}
		}
	}
	var expected int32
	for range ips {
		expected++
	}
	status := observe(u, l, t, expected)
	g.Status.BGP = append(g.Status.BGP, status)
	if len(ips) == 0 || len(status.Established) == 0 {
		return r.deleteConfig(ctx, l, advertisement)
	}
	var prior map[string]bool
	if len(status.Established) == 1 {
		existing, err := r.ownedConfig(ctx, l, advertisement)
		if err != nil {
			return err
		}
		prior = admitted(existing)
		if len(prior) == 0 {
			return r.deleteConfig(ctx, l, advertisement)
		}
	}
	var names []string
	var selected []int
	for i, s := range services {
		if s.eligible(n.Name) && (prior == nil || prior[s.Name]) {
			names = append(names, s.Name)
			selected = append(selected, i)
		}
	}
	if len(names) == 0 {
		return r.deleteConfig(ctx, l, advertisement)
	}
	spec, err := serviceSpec(g, names)
	if err != nil {
		return err
	}
	// Persist the obligation before the first write, including a lost reply.
	if !l.Status.Published {
		l.Status.Published = true
		if err := r.Status().Update(ctx, l); err != nil {
			return err
		}
	}
	if _, err := r.ensureConfig(ctx, l, advertisement, spec); err != nil {
		return err
	}
	for _, i := range selected {
		g.Status.Services[i].ConfiguredPaths++
	}
	return nil
}

// Remove the selector first. Wait for Cilium to release its per-node BGP
// instance before permitting the Agent to dismantle the GRE link.
func (r *reconciler) withdraw(ctx context.Context, l *api.NektarAddressLease) error {
	if err := r.deleteConfig(ctx, l, advertisement); err != nil {
		return err
	}
	if l.Status.Published {
		if err := r.confirmRoutes(ctx, l, 0); err != nil {
			return err
		}
		l.Status.Published = false
		if err := r.Status().Update(ctx, l); err != nil {
			return err
		}
	}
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
			return errPending
		}
	}
	return r.deleteConfig(ctx, l, peerConfig)
}
