package cilium

import (
	"context"
	"fmt"
	"io"
	"math"
	"net"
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
	Timeout:       time.Second,
	Transport:     &http.Transport{},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// An instance is identified by its lease, independently of sibling order
// and local ASN. A duplicate is ambiguous, including a sibling that uses
// one of the requested neighbor addresses. Removal checks just the name.
func instance(u *unstructured.Unstructured, section, name string, neighbors ...string) (object, bool) {
	raw, _, _ := unstructured.NestedFieldNoCopy(u.Object, section, "bgpInstances")
	list, _ := raw.([]any)
	var found object
	for _, item := range list {
		v, _ := item.(object)
		if v["name"] != name {
			peers, _ := v["peers"].([]any)
			for _, raw := range peers {
				peer, _ := raw.(object)
				ip, _ := peer["peerAddress"].(string)
				if slices.Contains(neighbors, ip) {
					return nil, true
				}
			}
			continue
		}
		if found != nil {
			return nil, true
		}
		found = v
	}
	return found, found != nil
}

// Both spec and status identify a peer by name, address and ASN. Return
// the peers in tunnel order, independent of Cilium's list order.
func matchingPeers(member object, spec api.TunnelSpec) []object {
	peers, _ := member["peers"].([]any)
	if member["localASN"] != int64(spec.BGP.LocalASN) || len(peers) != 2 || len(spec.GRE.RemoteAddresses) != 2 {
		return nil
	}
	matched := make([]object, 2)
	for i, ip := range spec.GRE.RemoteAddresses {
		name := peerName(i)
		idx := slices.IndexFunc(peers, func(raw any) bool {
			p, _ := raw.(object)
			return p["name"] == name && p["peerAddress"] == ip && p["peerASN"] == int64(spec.BGP.RemoteASN)
		})
		if idx < 0 {
			return nil
		}
		matched[i] = peers[idx].(object)
	}
	return matched
}

// Check node overrides separately from the last session state.
func effective(u *unstructured.Unstructured, l *api.NektarAddressLease, t *api.NektarTunnel) bool {
	member, _ := instance(u, "spec", bgpName(l), t.Spec.GRE.RemoteAddresses...)
	peers := matchingPeers(member, t.Spec)
	if peers == nil || member["localPort"] != nil {
		return false
	}
	for _, p := range peers {
		ref, _ := p["peerConfigRef"].(object)
		if ref["name"] != bgpName(l) || p["localAddress"] != nil && p["localAddress"] != t.Spec.GRE.LocalAddress {
			return false
		}
	}
	return true
}

// A nil slice means no usable report. An empty slice means both sessions
// are down. CRD route counts can lag a change of advertised prefixes.
func observe(u *unstructured.Unstructured, l *api.NektarAddressLease, t *api.NektarTunnel) []string {
	member, _ := instance(u, "status", bgpName(l), t.Spec.GRE.RemoteAddresses...)
	peers := matchingPeers(member, t.Spec)
	if peers == nil {
		return nil
	}
	up := make([]string, 0, 2)
	for i, p := range peers {
		switch p["peeringState"] {
		case "established":
			up = append(up, t.Spec.GRE.RemoteAddresses[i])
		case "idle", "connect", "active", "open_sent", "open_confirm":
			continue
		default:
			return nil
		}
	}
	return up
}

// Metrics captures both neighbors in a single speaker read. Each family
// can be disabled or absent independently.
type Metrics struct {
	Established []string
	Advertised  []int32
}

// Handoff compares both neighbors. During withdrawal a single positive
// count is enough to show that the speaker still advertises routes.
func (m Metrics) CheckRoutes(node string, want int32) error {
	if want > 0 && len(m.Advertised) != 2 {
		return nil
	}
	for _, n := range m.Advertised {
		if n != want {
			return fmt.Errorf("%w on %s (reported %v, expected %d per neighbor)", ErrObservation, node, m.Advertised, want)
		}
	}
	return nil
}

// Only use the declared port on the verified node. Never follow a host
// from the ConfigMap or a redirect from the metrics endpoint.
func (s Settings) Metrics(ctx context.Context, address string, l *api.NektarAddressLease, spec api.TunnelSpec) Metrics {
	host, port, err := net.SplitHostPort(s["prometheus-serve-addr"])
	if err != nil || host != "" && host != "0.0.0.0" && host != "::" && host != address {
		return Metrics{}
	}
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil || number == 0 {
		return Metrics{}
	}
	ip, err := netip.ParseAddr(address)
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() {
		return Metrics{}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(ip.String(), port)+"/metrics", nil)
	if err != nil {
		return Metrics{}
	}
	res, err := metricsClient.Do(req)
	if err != nil {
		return Metrics{}
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return Metrics{}
	}
	body := &io.LimitedReader{R: res.Body, N: 16 << 20}
	result := samples(body, bgpName(l), spec)
	if body.N == 0 {
		return Metrics{}
	}
	return result
}

func samples(r io.Reader, instance string, spec api.TunnelSpec) Metrics {
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(r)
	if err != nil {
		return Metrics{}
	}
	// Cilium omits route gauges for down neighbors. Keep the samples we
	// actually received, in tunnel order.
	gauges := func(metric string, max float64) []int32 {
		values := make(map[string]int32, 2)
		for _, m := range families["cilium_bgp_control_plane_"+metric].GetMetric() {
			labels := map[string]string{}
			for _, pair := range m.Label {
				labels[pair.GetName()] = pair.GetValue()
			}
			if labels["instance_name"] != instance || metric == "advertised_routes" && (labels["afi"] != "ipv4" || labels["safi"] != "unicast") {
				continue
			}
			ip, port, err := net.SplitHostPort(labels["neighbor"])
			_, duplicate := values[ip]
			if err != nil || port != "179" || duplicate || !slices.Contains(spec.GRE.RemoteAddresses, ip) ||
				labels["local_asn"] != strconv.FormatInt(int64(spec.BGP.LocalASN), 10) ||
				labels["neighbor_asn"] != strconv.FormatInt(int64(spec.BGP.RemoteASN), 10) || m.GetGauge() == nil {
				return nil
			}
			value := m.GetGauge().GetValue()
			if value < 0 || value > max || math.Trunc(value) != value {
				return nil
			}
			values[ip] = int32(value)
		}
		var counts []int32
		for _, ip := range spec.GRE.RemoteAddresses {
			if value, ok := values[ip]; ok {
				counts = append(counts, value)
			}
		}
		return counts
	}
	result := Metrics{Advertised: gauges("advertised_routes", math.MaxInt32)}
	if states := gauges("session_state", 1); len(states) == 2 {
		result.Established = make([]string, 0, 2)
		for i, state := range states {
			if state == 1 {
				result.Established = append(result.Established, spec.GRE.RemoteAddresses[i])
			}
		}
	}
	return result
}
