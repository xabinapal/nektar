package controller

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

// Cilium refreshes these counters from its BGP speaker on each scrape.
// Its Kubernetes status can still show zero while a VIP is advertised.
var metricsClient = http.Client{
	Timeout:       5 * time.Second,
	Transport:     &http.Transport{},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (r *reconciler) confirmRoutes(ctx context.Context, l *api.NektarAddressLease, expected int32) error {
	var t api.NektarTunnel
	if err := r.reader.Get(ctx, client.ObjectKey{Name: tunnelName(l)}, &t); err != nil {
		return err
	}
	if t.Spec.NodeRef != l.Spec.NodeRef || t.Spec.GatewayRef != l.Spec.GatewayRef || t.Spec.AWS.ConnectPeerID != l.Status.ConnectPeerID || t.Spec.AssignmentGeneration != l.Spec.AssignmentGeneration {
		return errBGPConflict
	}
	// Never accept counters served by a different node reusing the IP.
	var node corev1.Node
	if err := r.reader.Get(ctx, client.ObjectKey{Name: l.Spec.NodeRef.Name}, &node); err != nil {
		return err
	}
	if node.UID != l.Spec.NodeRef.UID || !readyNode(&node) {
		return errObservation
	}
	address := internalIP(&node)
	if address != l.Spec.ApplianceOuterAddress && expected != 0 {
		return errObservation
	}
	ip, err := netip.ParseAddr(address)
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() {
		return errPlacement
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+ip.String()+":9962/metrics", nil)
	if err != nil {
		return err
	}
	res, err := metricsClient.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", errObservation, err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return errObservation
	}
	return checkRoutes(io.LimitReader(res.Body, 16<<20), bgpName(l), t.Spec, expected)
}

func checkRoutes(r io.Reader, instance string, spec api.TunnelSpec, expected int32) error {
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(r)
	if err != nil {
		return errObservation
	}
	seen := map[netip.Addr]bool{}
	for _, m := range families["cilium_bgp_control_plane_advertised_routes"].GetMetric() {
		labels := map[string]string{}
		for _, pair := range m.Label {
			labels[pair.GetName()] = pair.GetValue()
		}
		if labels["instance_name"] != instance || labels["afi"] != "ipv4" || labels["safi"] != "unicast" {
			continue
		}
		peer, err := netip.ParseAddrPort(labels["neighbor"])
		if err != nil || peer.Port() != 179 || !slices.Contains(spec.GRE.RemoteAddresses, peer.Addr().String()) || seen[peer.Addr()] ||
			labels["local_asn"] != strconv.FormatInt(int64(spec.BGP.LocalASN), 10) ||
			labels["neighbor_asn"] != strconv.FormatInt(int64(spec.BGP.RemoteASN), 10) ||
			m.GetGauge() == nil || m.GetGauge().GetValue() != float64(expected) {
			return errObservation
		}
		seen[peer.Addr()] = true
	}
	if len(seen) != 2 {
		return errObservation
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
