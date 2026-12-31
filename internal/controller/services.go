package controller

import (
	"context"
	"slices"

	corev1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	"github.com/dvzrio/nektar/internal/cilium"
	"github.com/dvzrio/nektar/internal/services"
)

// Publication uses one Service selection and Cilium selector snapshot per
// pass. Keep known revocations separate from incomplete discovery.
type publication struct {
	rows       []services.Resolved
	listFailed bool
	unread     map[string]bool
	settings   cilium.Settings
	selectors  cilium.Selectors
	handoff    bool
}

func (r *reconciler) services(ctx context.Context, g *api.NektarGateway) (*publication, error) {
	result := &publication{}
	intent := g.Spec.Services
	if g.DeletionTimestamp != nil {
		return result, nil
	}
	// A failed policy read blocks new grants, but we can still revoke old ones.
	var pending error
	result.settings, pending = r.bgp.Settings(ctx, r.ciliumNamespace)
	if intent == nil {
		return result, nil
	}
	var all corev1.ServiceList
	err := r.reader.List(ctx, &all)
	if err != nil {
		all.Items = nil
	}
	rows, invalid := services.Resolve(all.Items, intent, result.settings.ClusterIPBlock())
	if invalid != nil {
		return result, invalid
	}
	if err != nil {
		result.listFailed = true
		return result, err
	}
	result.rows = rows
	for len(rows) > 0 {
		ns := rows[0].Namespace
		n := 1
		for n < len(rows) && rows[n].Namespace == ns {
			n++
		}
		var endpoints discovery.EndpointSliceList
		if readErr := r.reader.List(ctx, &endpoints, client.InNamespace(ns)); readErr != nil {
			if result.unread == nil {
				result.unread = make(map[string]bool)
			}
			result.unread[ns] = true
			pending = readErr
		} else {
			services.Endpoints(rows[:n], endpoints.Items)
		}
		rows = rows[n:]
	}
	return result, pending
}

func coverage(g *api.NektarGateway, rows []services.Resolved, candidates, chosen []*corev1.Node) {
	g.Status.Services = nil
	for _, s := range rows {
		status := api.ServiceStatus{Namespace: s.Namespace, Name: s.Name, AddressType: s.AddressType, IPv4: s.IPv4, Policy: s.Policy}
		for _, n := range chosen {
			if s.Eligible(n.Name) {
				status.Eligible++
			}
		}
		switch {
		case s.Blocked != "":
			status.Reason = s.Blocked
		case len(s.IPv4) == 0:
			status.Reason = "WaitingForIPv4"
		case !s.Ready:
			status.Reason = "NoReadyEndpoints"
		case !slices.ContainsFunc(candidates, func(n *corev1.Node) bool { return s.Eligible(n.Name) }):
			status.Reason = "NoEligibleGateway"
		case status.Eligible < 2 && g.Status.PendingPlacement != nil:
			status.Reason = "PlacementPending"
		case status.Eligible == 0:
			status.Reason = "InsufficientPlacementCapacity"
		}
		g.Status.Services = append(g.Status.Services, status)
	}
}
