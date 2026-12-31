package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	"github.com/dvzrio/nektar/internal/cilium"
	"github.com/dvzrio/nektar/internal/services"
)

func readyTunnel(t *api.NektarTunnel) bool {
	return current(t, "HostObserved") && t.Status.Interface != ""
}

func (s selection) retained(intent *api.GatewayServices, node string, prior cilium.Grants) cilium.Grants {
	keep := make(cilium.Grants)
	if s.listFailed {
		// The live rules have already been checked against the exact selector.
		for k, v := range prior {
			if slices.Contains(intent.Namespaces, k.Namespace) && slices.Contains(intent.Addresses, k.AddressType) &&
				(k.AddressType != "ClusterIP" || s.settings.ClusterIPBlock() == "") {
				keep[k] = v
			}
		}
		return keep
	}
	for _, row := range s.rows {
		digest, ok := prior[row.Key]
		if ok && (row.Eligible(node) || row.Blocked == "" && s.unread[row.Namespace]) && digest == row.Fingerprint() {
			keep[row.Key] = digest
		}
	}
	return keep
}

// Restrict every lease before cloud discovery. Never widen a grant here.
func (r *reconciler) restrict(ctx context.Context, g *api.NektarGateway, leases []api.NektarAddressLease, hosts map[types.UID]path, snapshot selection, configs *cilium.Selectors) error {
	selector, invalid := metav1.LabelSelectorAsSelector(&g.Spec.Placement.NodeSelector)
	var pending error
	for i := range leases {
		l := &leases[i]
		if l.Spec.GatewayRef != gatewayRef(g) {
			continue
		}
		u, err := r.bgp.Advertisement(ctx, l, g.Spec.Services, snapshot.rows)
		if err != nil {
			if !errors.Is(err, cilium.ErrConflict) {
				pending = err
			}
			continue
		}
		if u == nil {
			continue
		}
		var keep cilium.Grants
		// During a failed Node or Tunnel read, prune only known revocations.
		host, ready := hosts[l.UID]
		if host.tunnel != nil && snapshot.settings.DeviceExcluded(host.tunnel.Status.Interface) {
			ready = false
		}
		drift := slices.ContainsFunc(g.Status.Attachments, func(ref api.AttachmentStatus) bool {
			return ref.ID == l.Spec.ConnectAttachmentID && !tablesMatch(ref, g.Spec.AWS.TransitGatewayConnect.RouteTables)
		})
		if invalid == nil && l.Status.Published && !l.Status.Draining && l.Status.UnavailableSince == nil && !drift && ready &&
			reservationConflict(l.Spec, l, leases, nil) == nil && (host.node == nil || selector.Matches(labels.Set(host.node.Labels))) {
			keep = snapshot.retained(g.Spec.Services, l.Spec.NodeRef.Name, u.Admitted)
			if len(keep) > 0 && host.node != nil && host.tunnel != nil {
				up, err := r.bgp.Inspect(ctx, host.node, l, host.tunnel, configs)
				switch {
				case errors.Is(err, cilium.ErrConflict), sessionsDown(up):
					keep = nil
				case err != nil:
					pending = err
				}
			}
		}
		if err := r.bgp.Advertise(ctx, g.Spec.Services, l, u, keep); err != nil {
			pending = err
		}
	}
	return pending
}

func (r *reconciler) publish(ctx context.Context, g *api.NektarGateway, n *corev1.Node, l *api.NektarAddressLease, t *api.NektarTunnel, remote []string, snapshot selection, configs *cilium.Selectors) error {
	if !readyTunnel(t) {
		return r.bgp.Unpublish(ctx, l)
	}
	grants := make(cilium.Grants)
	var expected int32
	for _, s := range snapshot.rows {
		if s.Eligible(n.Name) {
			grants[s.Key] = s.Fingerprint()
			// Resolution removes duplicates and withholds all shared addresses.
			for range s.IPv4 {
				expected++
			}
		}
	}
	reported, err := r.bgp.Configure(ctx, n, l, t, configs)
	if err != nil {
		if errors.Is(err, cilium.ErrConflict) {
			if withdraw := r.bgp.Unpublish(ctx, l); withdraw != nil {
				return withdraw
			}
		}
		return err
	}
	if len(grants) > 0 && snapshot.settings.DeviceExcluded(t.Status.Interface) {
		if err := r.bgp.Unpublish(ctx, l); err != nil {
			return err
		}
		return fmt.Errorf("%w %s on node %s", errDevice, t.Status.Interface, n.Name)
	}
	existing, err := r.bgp.Advertisement(ctx, l, g.Spec.Services, snapshot.rows)
	if err != nil {
		return err
	}
	var prior cilium.Grants
	if existing != nil {
		prior = existing.Admitted
	}
	// Check the speaker on admission or when status reporting is disabled.
	var live []string
	if reported == nil || len(reported) == 2 && len(grants) > 0 && !maps.Equal(grants, prior) {
		live = snapshot.settings.Metrics(ctx, internalIP(n), l, t.Spec).Established
	}
	status := api.BGPStatus{Node: n.Name, ExpectedIPv4: expected}
	status.Established, status.SessionSource = sessions(live, reported, remote)
	g.Status.BGP = append(g.Status.BGP, status)
	return r.writeGrants(ctx, g, l, existing, grants, status.Established)
}

// Only fall back when a source has no report. An empty report means
// both neighbors are down.
func sessions(live, reported, remote []string) ([]string, string) {
	switch {
	case live != nil:
		return live, "CiliumMetrics"
	case reported != nil:
		return reported, "CiliumStatus"
	case remote != nil:
		return remote, "TransitGateway"
	}
	return nil, ""
}

func sessionsDown(up []string) bool {
	return up != nil && len(up) == 0
}

func (r *reconciler) writeGrants(ctx context.Context, g *api.NektarGateway, l *api.NektarAddressLease, existing *cilium.Advertisement, grants cilium.Grants, up []string) error {
	switch {
	case sessionsDown(up):
		grants = nil
	case len(up) < 2:
		// With one neighbor or no observations, never widen a grant.
		maps.DeleteFunc(grants, func(k services.Key, v string) bool { return existing == nil || existing.Admitted[k] != v })
	}
	if len(grants) == 0 {
		return r.bgp.Advertise(ctx, g.Spec.Services, l, existing, nil)
	}
	// Persist the obligation before the first write, including a lost reply.
	if !l.Status.Published {
		l.Status.Published = true
		if err := r.Status().Update(ctx, l); err != nil {
			return err
		}
	}
	if err := r.bgp.Advertise(ctx, g.Spec.Services, l, existing, grants); err != nil {
		return err
	}
	if up == nil {
		return nil
	}
	for i := range g.Status.Services {
		s := &g.Status.Services[i]
		if _, ok := grants[services.Key{Namespace: s.Namespace, Name: s.Name, AddressType: s.AddressType}]; ok {
			s.ConfiguredPaths++
		}
	}
	return nil
}

// Remove the selector first. Wait for Cilium to release its per-node BGP
// instance before permitting the Agent to dismantle the GRE link.
func (r *reconciler) withdraw(ctx context.Context, l *api.NektarAddressLease, lost bool) error {
	if err := r.bgp.Unpublish(ctx, l); err != nil {
		return err
	}
	if l.Status.Published && !lost {
		if err := r.confirmRoutes(ctx, l, 0); err != nil {
			return err
		}
		l.Status.Published = false
		if err := r.Status().Update(ctx, l); err != nil {
			return err
		}
	}
	return r.bgp.Remove(ctx, l, lost)
}
