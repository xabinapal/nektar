package controller

import (
	"cmp"
	"context"
	"errors"
	"net/netip"
	"slices"

	corev1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

var errServiceSelector = errors.New("invalid Service selector")

type service struct {
	api.ServiceStatus
	uid   types.UID
	ready bool
	local map[string]bool
}

func (s service) eligible(node string) bool {
	return len(s.IPv4) > 0 && s.ready && (s.Policy != "Local" || s.local[node])
}

func (r *reconciler) services(ctx context.Context, g *api.NektarGateway) ([]service, error) {
	if g.Spec.Services == nil {
		return nil, nil
	}
	sel, err := metav1.LabelSelectorAsSelector(&g.Spec.Services.Selector)
	if err != nil || len(g.Spec.Services.Selector.MatchLabels) == 0 {
		return nil, errServiceSelector
	}
	var selected corev1.ServiceList
	ns := client.InNamespace(g.Namespace)
	if err := r.reader.List(ctx, &selected, ns, client.MatchingLabelsSelector{Selector: sel}); err != nil {
		return nil, err
	}
	var endpoints discovery.EndpointSliceList
	if len(selected.Items) > 0 {
		if err := r.reader.List(ctx, &endpoints, ns); err != nil {
			return nil, err
		}
	}
	return resolveServices(selected.Items, endpoints.Items), nil
}

func resolveServices(selected []corev1.Service, endpoints []discovery.EndpointSlice) []service {
	var result []service
	byName := make(map[string]int)
	for i := range selected {
		svc := &selected[i]
		if svc.DeletionTimestamp != nil || svc.Spec.Type != corev1.ServiceTypeLoadBalancer ||
			(svc.Spec.LoadBalancerClass != nil && *svc.Spec.LoadBalancerClass != "io.cilium/bgp-control-plane") {
			continue
		}
		s := service{uid: svc.UID, ServiceStatus: api.ServiceStatus{Name: svc.Name, Policy: string(svc.Spec.ExternalTrafficPolicy)}, local: make(map[string]bool)}
		for _, ingress := range svc.Status.LoadBalancer.Ingress {
			if ip, err := netip.ParseAddr(ingress.IP); err == nil && ip.Is4() {
				s.IPv4 = append(s.IPv4, ip.String())
			}
		}
		slices.Sort(s.IPv4)
		byName[svc.Name] = len(result)
		result = append(result, s)
	}
	for i := range endpoints {
		slice := &endpoints[i]
		index, ok := byName[slice.Labels[discovery.LabelServiceName]]
		if !ok || slice.DeletionTimestamp != nil || slice.AddressType != discovery.AddressTypeIPv4 {
			continue
		}
		s := &result[index]
		// A slice can outlive a same-name Service. Keep manually managed slices.
		if slices.ContainsFunc(slice.OwnerReferences, func(ref metav1.OwnerReference) bool {
			return ref.APIVersion == "v1" && ref.Kind == "Service" && ref.UID != s.uid
		}) {
			continue
		}
		for _, e := range slice.Endpoints {
			if len(e.Addresses) == 0 || e.Conditions.Ready != nil && !*e.Conditions.Ready || e.Conditions.Terminating != nil && *e.Conditions.Terminating {
				continue
			}
			s.ready = true
			if e.NodeName != nil {
				s.local[*e.NodeName] = true
			}
		}
	}
	slices.SortFunc(result, func(a, b service) int { return cmp.Compare(a.Name, b.Name) })
	return result
}

func coverage(g *api.NektarGateway, services []service, candidates, chosen []*corev1.Node) {
	g.Status.Services = nil
	for _, s := range services {
		for _, n := range chosen {
			if s.eligible(n.Name) {
				s.Eligible++
			}
		}
		switch {
		case len(s.IPv4) == 0:
			s.Reason = "WaitingForIPv4"
		case !s.ready:
			s.Reason = "NoReadyEndpoints"
		case !slices.ContainsFunc(candidates, func(n *corev1.Node) bool { return s.eligible(n.Name) }):
			s.Reason = "NoEligibleGateway"
		case s.Eligible < 2 && g.Status.PendingPlacement != nil:
			s.Reason = "PlacementPending"
		case s.Eligible == 0:
			s.Reason = "InsufficientPlacementCapacity"
		case s.Eligible == 1:
			s.Reason = "SinglePath"
		default:
			s.Reason = "MultiplePaths"
		}
		g.Status.Services = append(g.Status.Services, s.ServiceStatus)
	}
}
