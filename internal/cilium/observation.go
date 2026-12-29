package cilium

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

// Cilium refreshes these counters from its BGP speaker on each scrape.
// Its Kubernetes status can still show zero while a VIP is advertised.
var metricsClient = http.Client{
	Timeout:       5 * time.Second,
	Transport:     &http.Transport{},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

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

// LiveSessions and ConfirmRoutes each use a single scrape for both neighbors.
func LiveSessions(ctx context.Context, address string, l *api.NektarAddressLease, spec api.TunnelSpec) ([]string, error) {
	return scrape(ctx, address, l, spec, nil)
}

func ConfirmRoutes(ctx context.Context, address string, l *api.NektarAddressLease, spec api.TunnelSpec, expected int32) error {
	_, err := scrape(ctx, address, l, spec, &expected)
	return err
}

func scrape(ctx context.Context, address string, l *api.NektarAddressLease, spec api.TunnelSpec, routes *int32) ([]string, error) {
	ip, err := netip.ParseAddr(address)
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() {
		return nil, ErrObservation
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+ip.String()+":9962/metrics", nil)
	if err != nil {
		return nil, err
	}
	res, err := metricsClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrObservation, err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, ErrObservation
	}
	body := &io.LimitedReader{R: res.Body, N: 16 << 20}
	up, err := samples(body, bgpName(l), spec, routes)
	if body.N == 0 {
		return nil, ErrObservation
	}
	return up, err
}

// A session gauge is present even for a down neighbor. The corresponding
// route gauge can disappear. Never turn its absence into a zero count.
func samples(r io.Reader, instance string, spec api.TunnelSpec, routes *int32) ([]string, error) {
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(r)
	if err != nil {
		return nil, ErrObservation
	}
	metric := "cilium_bgp_control_plane_session_state"
	if routes != nil {
		metric = "cilium_bgp_control_plane_advertised_routes"
	}
	seen := map[netip.Addr]bool{}
	var up []string
	for _, m := range families[metric].GetMetric() {
		labels := map[string]string{}
		for _, pair := range m.Label {
			labels[pair.GetName()] = pair.GetValue()
		}
		if labels["instance_name"] != instance || routes != nil && (labels["afi"] != "ipv4" || labels["safi"] != "unicast") {
			continue
		}
		peer, err := netip.ParseAddrPort(labels["neighbor"])
		if err != nil || peer.Port() != 179 || !slices.Contains(spec.GRE.RemoteAddresses, peer.Addr().String()) || seen[peer.Addr()] ||
			labels["local_asn"] != strconv.FormatInt(int64(spec.BGP.LocalASN), 10) ||
			labels["neighbor_asn"] != strconv.FormatInt(int64(spec.BGP.RemoteASN), 10) || m.GetGauge() == nil {
			return nil, ErrObservation
		}
		seen[peer.Addr()] = true
		value := m.GetGauge().GetValue()
		switch {
		case routes != nil:
			if value != float64(*routes) {
				return nil, ErrObservation
			}
		case value == 1:
			up = append(up, peer.Addr().String())
		case value != 0:
			return nil, ErrObservation
		}
	}
	if len(seen) != 2 {
		return nil, ErrObservation
	}
	slices.Sort(up)
	return up, nil
}
