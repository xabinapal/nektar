package cilium

import (
	"fmt"
	"strings"
	"testing"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

func TestSessionIdentity(t *testing.T) {
	l := &api.NektarAddressLease{}
	l.UID = "lease"
	tunnel := &api.NektarTunnel{}
	tunnel.Spec.BGP = api.TunnelBGP{LocalASN: 65010, RemoteASN: 64512}
	tunnel.Spec.GRE.RemoteAddresses = []string{"169.254.100.2", "169.254.100.3"}
	node := resource(nodeConfig, "edge")
	status := clusterSpec(l, "edge", tunnel)
	node.Object["status"] = status
	instance := status["bgpInstances"].([]any)[0].(object)
	peers := instance["peers"].([]any)
	for _, p := range peers {
		p.(object)["peeringState"] = "established"
		p.(object)["routeCount"] = []any{object{"afi": "ipv4", "safi": "unicast", "advertised": int64(1)}}
	}
	check := func(sessions int, matched bool) {
		t.Helper()
		got := observe(node, l, tunnel, 1)
		if len(got.Established) != sessions || got.RoutesMatched != matched {
			t.Fatalf("unexpected status %+v", got)
		}
	}
	check(2, true)
	peers[0].(object)["peerASN"] = int64(123)
	check(1, true)
	peers[1].(object)["routeCount"] = nil
	check(1, false)
	peers[1].(object)["peeringState"] = "idle"
	check(0, false)
	peers[1].(object)["peeringState"] = "established"
	instance["name"] = "old"
	check(0, false)
}

func TestLiveRouteCounts(t *testing.T) {
	var spec api.TunnelSpec
	spec.BGP = api.TunnelBGP{LocalASN: 65010, RemoteASN: 64512}
	spec.GRE.RemoteAddresses = []string{"169.254.100.2", "169.254.100.3"}
	const metric = "cilium_bgp_control_plane_advertised_routes"
	sample := func(last, count int) string {
		return fmt.Sprintf("%s{instance_name=\"peer\",neighbor=\"169.254.100.%d:179\",local_asn=\"65010\",neighbor_asn=\"64512\",afi=\"ipv4\",safi=\"unicast\"} %d\n", metric, last, count)
	}
	empty := sample(2, 0) + sample(3, 0)
	for _, tc := range []struct {
		samples string
		want    int32
		ok      bool
	}{
		{empty, 0, true}, {sample(2, 1) + sample(3, 1), 1, true},
		{"", 0, false}, {sample(2, 0), 0, false}, {sample(2, 0) + sample(2, 0), 0, false},
		{sample(2, 0) + sample(3, 1), 0, false}, {sample(2, 0) + sample(4, 0), 0, false},
		{strings.ReplaceAll(empty, "peer", "old"), 0, false}, {strings.ReplaceAll(empty, "64512", "123"), 0, false},
		{strings.ReplaceAll(empty, "ipv4", "ipv6"), 0, false}, {empty, 1, false},
	} {
		r := strings.NewReader("# TYPE " + metric + " gauge\n" + tc.samples)
		if _, err := samples(r, "peer", spec, &tc.want); (err == nil) != tc.ok {
			t.Errorf("expected %d, samples %s: %v", tc.want, tc.samples, err)
		}
	}
}

func TestLiveSessions(t *testing.T) {
	spec := api.TunnelSpec{BGP: api.TunnelBGP{LocalASN: 65010, RemoteASN: 64512}}
	spec.GRE.RemoteAddresses = []string{"169.254.100.2", "169.254.100.3"}
	const metric = "cilium_bgp_control_plane_session_state"
	sample := func(last, state int) string {
		return fmt.Sprintf(`%s{instance_name="peer",neighbor="169.254.100.%d:179",local_asn="65010",neighbor_asn="64512"} %d`+"\n", metric, last, state)
	}
	up := sample(2, 1) + sample(3, 1)
	for _, tc := range []struct {
		data  string
		count int
	}{
		{up, 2}, {sample(2, 0) + sample(3, 1), 1}, {sample(2, 0) + sample(3, 0), 0},
		{sample(2, 1), -1}, {up + sample(3, 0), -1}, {sample(2, 1) + sample(3, 2), -1},
		{strings.ReplaceAll(up, "peer", "sibling"), -1}, {up + strings.ReplaceAll(up, "peer", "sibling"), 2},
		{strings.ReplaceAll(up, ":179", ":180"), -1}, {strings.ReplaceAll(up, "65010", "65011"), -1},
	} {
		r := strings.NewReader("# TYPE " + metric + " gauge\n" + tc.data)
		got, err := samples(r, "peer", spec, nil)
		if (err != nil) != (tc.count < 0) || err == nil && len(got) != tc.count {
			t.Errorf("sessions %v, %v for %s", got, err, tc.data)
		}
	}
}
