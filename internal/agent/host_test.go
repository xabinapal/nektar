package agent

import (
	"os"
	"path/filepath"
	"testing"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

func TestNetworkScope(t *testing.T) {
	spec := api.TunnelSpec{AWS: api.TunnelAWS{ApplianceOuterAddress: "10.0.0.1", TransitGatewayOuterAddress: "10.0.1.1"},
		GRE: api.TunnelGRE{LocalAddress: "169.254.100.1", InsideCIDR: "169.254.100.0/29"}, ReturnCIDRs: api.ReturnCIDRs{"203.0.113.0/24"}}
	if _, err := networks(spec); err != nil {
		t.Fatal(err)
	}
	for _, routes := range []api.ReturnCIDRs{nil, {"0.0.0.0/0"}, {"169.254.100.0/29"}, {"10.0.1.0/24"}, {"10.0.0.0/24"}, {"203.0.113.0/24", "203.0.113.1/32"}} {
		spec.ReturnCIDRs = routes
		if _, err := networks(spec); err == nil {
			t.Fatalf("permitted unsafe return network %v", routes)
		}
	}
}

func TestLinkIdentity(t *testing.T) {
	var s api.TunnelSpec
	s.GatewayRef.UID = "gateway"
	s.NodeRef.UID = "node"
	s.AssignmentGeneration = 1
	name, alias := identity(s)
	if len(name) > 15 {
		t.Fatalf("interface name too long: %s", name)
	}
	for _, change := range []func(*api.TunnelSpec){
		func(next *api.TunnelSpec) { next.AssignmentGeneration++ },
		func(next *api.TunnelSpec) { next.NodeRef.UID = "replacement" },
		func(next *api.TunnelSpec) { next.GatewayRef.UID = "new" },
	} {
		next := s
		change(&next)
		if n, a := identity(next); n == name || a == alias {
			t.Fatal("reused host identity")
		}
	}
}
func TestDevicePins(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "nkt0", "links")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"cil_from_netdev", "cil_to_netdev"} {
		if attachedDevice(root, "nkt0") {
			t.Fatal("accepted incomplete attachment")
		}
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if !attachedDevice(root, "nkt0") || attachedDevice(root, "nkt1") {
		t.Fatal("attachment must match the assignment device")
	}
	if err := os.Remove(filepath.Join(dir, "cil_from_netdev")); err != nil {
		t.Fatal(err)
	}
	if attachedDevice(root, "nkt0") {
		t.Fatal("accepted egress pin without ingress")
	}
}
