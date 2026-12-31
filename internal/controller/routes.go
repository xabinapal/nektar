package controller

import (
	"context"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	"github.com/dvzrio/nektar/internal/cilium"
)

func (r *reconciler) confirmRoutes(ctx context.Context, l *api.NektarAddressLease, expected int32) error {
	var t api.NektarTunnel
	if err := r.reader.Get(ctx, client.ObjectKey{Name: tunnelName(l)}, &t); err != nil {
		return err
	}
	if t.Spec.NodeRef != l.Spec.NodeRef || t.Spec.GatewayRef != l.Spec.GatewayRef || t.Spec.AWS.ConnectPeerID != l.Status.ConnectPeerID || t.Spec.AssignmentGeneration != l.Spec.AssignmentGeneration {
		return cilium.ErrConflict
	}
	// Never accept counters served by a different node reusing the IP.
	var node corev1.Node
	if err := r.reader.Get(ctx, client.ObjectKey{Name: l.Spec.NodeRef.Name}, &node); err != nil {
		return err
	}
	if node.UID != l.Spec.NodeRef.UID || !readyNode(&node) {
		return cilium.ErrObservation
	}
	address := internalIP(&node)
	if address != l.Spec.ApplianceOuterAddress && expected != 0 {
		return cilium.ErrObservation
	}
	settings, err := r.bgp.Settings(ctx, r.ciliumNamespace)
	if err != nil {
		return err
	}
	live := settings.Metrics(ctx, address, l, t.Spec)
	if !slices.Equal(live.Advertised, []int32{expected, expected}) {
		return cilium.ErrObservation
	}
	return nil
}

// Require both sessions and live route counts on the selected peers before
// retiring another path. A replacement can use the only spare slot.
func (r *reconciler) replacementReady(ctx context.Context, g *api.NektarGateway, nodes []*corev1.Node, owned map[types.UID]*api.NektarAddressLease) error {
	if g.Status.Assigned == 0 || g.Status.Observed != g.Status.Assigned {
		return errPending
	}
	if len(g.Status.Services) == 0 {
		return nil
	}
	if len(g.Status.BGP) != int(g.Status.Assigned) {
		return errPending
	}
	for _, n := range nodes {
		l := owned[n.UID]
		if l == nil {
			continue
		}
		i := slices.IndexFunc(g.Status.BGP, func(b api.BGPStatus) bool { return b.Node == n.Name })
		if i < 0 || len(g.Status.BGP[i].Established) != 2 {
			return errPending
		}
		if err := r.confirmRoutes(ctx, l, g.Status.BGP[i].ExpectedIPv4); err != nil {
			return err
		}
	}
	return nil
}
