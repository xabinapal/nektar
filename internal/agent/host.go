package agent

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

var errConflict = errors.New("network object has conflicting ownership or identity")

// The name fits IFNAMSIZ. Always verify the full alias and endpoints too.
func identity(s api.TunnelSpec) (string, string) {
	alias := fmt.Sprintf("nektar:%s:%s:%d:%s", s.GatewayRef.UID, s.NodeRef.UID, s.AssignmentGeneration, s.AWS.ConnectPeerID)
	digest := sha256.Sum256([]byte(alias))
	return fmt.Sprintf("nkt%x", digest[:6]), alias
}

func networks(s api.TunnelSpec) ([]netip.Prefix, error) {
	inside, err := netip.ParsePrefix(s.GRE.InsideCIDR)
	if err != nil || !inside.Addr().Is4() || !inside.Addr().IsLinkLocalUnicast() || inside.Bits() != 29 || inside.Masked() != inside || inside.Addr().Next().String() != s.GRE.LocalAddress {
		return nil, fmt.Errorf("invalid inside network")
	}
	local, err := netip.ParseAddr(s.AWS.ApplianceOuterAddress)
	if err != nil || !local.Is4() || !local.IsGlobalUnicast() {
		return nil, fmt.Errorf("invalid local address")
	}
	remote, err := netip.ParseAddr(s.AWS.TransitGatewayOuterAddress)
	if err != nil || !remote.Is4() || !remote.IsGlobalUnicast() || local == remote {
		return nil, fmt.Errorf("invalid remote address")
	}
	return s.ReturnCIDRs.Prefixes(inside, netip.PrefixFrom(local, 32), netip.PrefixFrom(remote, 32))
}
