package cilium

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

func TestEffectiveInstance(t *testing.T) {
	l := &api.NektarAddressLease{}
	l.UID = "here"
	tunnel := &api.NektarTunnel{}
	tunnel.Spec.BGP = api.TunnelBGP{LocalASN: 65010, RemoteASN: 64512}
	tunnel.Spec.GRE.LocalAddress = "169.254.100.1"
	tunnel.Spec.GRE.RemoteAddresses = []string{"169.254.100.2", "169.254.100.3"}
	node := resource(nodeConfig, "edge")
	check := func(want bool, members ...any) {
		t.Helper()
		node.Object["spec"] = object{"bgpInstances": members}
		if effective(node, l, tunnel) != want {
			t.Fatalf("effective=%v for %v", !want, members)
		}
	}
	member := instanceSpec(l, tunnel)
	sibling := instanceSpec(l, tunnel)
	sibling["name"] = "other"
	check(false, sibling, member)
	siblingPeers := sibling["peers"].([]any)
	siblingPeers[0].(object)["peerAddress"] = "169.254.100.10"
	check(false, member, sibling)
	siblingPeers[1].(object)["peerAddress"] = "169.254.100.11"
	check(true, member, sibling, object{"name": "third", "peers": siblingPeers})
	peers := member["peers"].([]any)
	peers[0], peers[1] = peers[1], peers[0]
	check(true, sibling, member)
	check(false, member, member)
	check(false, sibling)
	member["localPort"] = int64(179)
	check(false, member)
	delete(member, "localPort")
	peer := peers[0].(object)
	peer["localAddress"] = "169.254.101.1"
	check(false, member, sibling)
	peer["localAddress"] = tunnel.Spec.GRE.LocalAddress
	check(true, member)
	peer["peerConfigRef"] = object{"name": "other"}
	check(false, member)
}

func TestSessionIdentity(t *testing.T) {
	l := &api.NektarAddressLease{}
	l.UID = "lease"
	tunnel := &api.NektarTunnel{}
	tunnel.Spec.BGP = api.TunnelBGP{LocalASN: 65010, RemoteASN: 64512}
	tunnel.Spec.GRE.RemoteAddresses = []string{"169.254.100.2", "169.254.100.3"}
	node := resource(nodeConfig, "edge")
	peers := []any{
		object{"name": "a1", "peerAddress": "169.254.100.2", "peerASN": int64(64512), "peeringState": "established"},
		object{"name": "a2", "peerAddress": "169.254.100.3", "peerASN": int64(64512), "peeringState": "established"},
	}
	instance := object{"name": "nektar-lease", "localASN": int64(65010), "peers": peers}
	node.Object["status"] = object{"bgpInstances": []any{object{"name": "other", "localASN": int64(65010)}, instance}}
	check := func(want []string) {
		t.Helper()
		got := observe(node, l, tunnel)
		if !slices.Equal(got, want) || (got == nil) != (want == nil) {
			t.Fatalf("got sessions %#v, want %#v", got, want)
		}
	}
	check(tunnel.Spec.GRE.RemoteAddresses)
	peers[0], peers[1] = peers[1], peers[0]
	check(tunnel.Spec.GRE.RemoteAddresses)
	peers[0].(object)["peeringState"] = "idle"
	check(tunnel.Spec.GRE.RemoteAddresses[:1])
	peers[1].(object)["peeringState"] = "idle"
	check([]string{})
	peers[0].(object)["peeringState"] = "unknown"
	check(nil)
	peers[0].(object)["peeringState"] = "idle"
	peers[0].(object)["peerASN"] = int64(123)
	check(nil)
	peers[0].(object)["peerASN"] = int64(64512)
	node.Object["status"] = object{"bgpInstances": []any{instance, object{"name": "other", "peers": peers}}}
	check(nil)
	node.Object["status"] = object{"bgpInstances": []any{instance, instance}}
	check(nil)
	delete(node.Object, "status")
	check(nil)
}

func TestSpeakerMetrics(t *testing.T) {
	spec := api.TunnelSpec{BGP: api.TunnelBGP{LocalASN: 65010, RemoteASN: 64512}}
	spec.GRE.RemoteAddresses = []string{"169.254.100.2", "169.254.100.3"}
	const session = "cilium_bgp_control_plane_session_state"
	const routes = "cilium_bgp_control_plane_advertised_routes"
	const header = "# TYPE " + session + " gauge\n# TYPE " + routes + " gauge\n"
	sample := func(metric string, last, value int) string {
		family := ""
		if metric == routes {
			family = `,afi="ipv4",safi="unicast"`
		}
		return fmt.Sprintf(`%s{instance_name="peer",neighbor="169.254.100.%d:179",local_asn="65010",neighbor_asn="64512"%s} %d`+"\n", metric, last, family, value)
	}
	up := sample(session, 2, 1) + sample(session, 3, 1)
	withdrawn := sample(routes, 2, 0) + sample(routes, 3, 0)
	partial := sample(session, 2, 0) + sample(session, 3, 1) + sample(routes, 3, 1)
	one := samples(strings.NewReader(header+partial), "peer", spec)
	if !slices.Equal(one.Established, spec.GRE.RemoteAddresses[1:]) {
		t.Fatal(one.Established)
	}
	if one.CheckRoutes("edge", 0) == nil || one.CheckRoutes("edge", 2) != nil {
		t.Fatalf("one positive counter should delay only withdrawal, got %+v", one)
	}
	for _, tc := range []struct {
		data   string
		active []string
		counts []int32
	}{
		{up + withdrawn, spec.GRE.RemoteAddresses, []int32{0, 0}},
		{up + sample(routes, 3, 3) + sample(routes, 2, 2), spec.GRE.RemoteAddresses, []int32{2, 3}},
		{sample(session, 2, 1), nil, nil},
		{sample(session, 2, 0) + sample(session, 3, 0), []string{}, nil},
		{up + sample(session, 3, 0) + withdrawn + sample(routes, 3, 0), nil, nil},
		{strings.ReplaceAll(up+withdrawn, "peer", "other"), nil, nil},
		{strings.ReplaceAll(up+withdrawn, "64512", "123"), nil, nil},
		{strings.ReplaceAll(up+withdrawn, ":179", ":180"), nil, nil},
		{strings.ReplaceAll(withdrawn, "ipv4", "ipv6"), nil, nil},
	} {
		got := samples(strings.NewReader(header+tc.data), "peer", spec)
		if !slices.Equal(got.Established, tc.active) || (got.Established == nil) != (tc.active == nil) || !slices.Equal(got.Advertised, tc.counts) {
			t.Errorf("got %+v for %s", got, tc.data)
		}
	}
}
