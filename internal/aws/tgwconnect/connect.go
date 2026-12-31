// Package tgwconnect manages Transit Gateway Connect resources.
package tgwconnect

import (
	"fmt"
	"net/netip"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	corev1 "k8s.io/api/core/v1"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

func tag(tags []types.Tag, name string) string {
	for _, t := range tags {
		if aws.ToString(t.Key) == api.GroupVersion.Group+"/"+name {
			return aws.ToString(t.Value)
		}
	}
	return ""
}

// Established returns the remote view of an already verified assignment.
// A missing status differs from two neighbors explicitly reported down.
func (peer *Peer) Established() []string {
	up := make([]string, 0, 2)
	for _, b := range peer.raw.ConnectPeerConfiguration.BgpConfigurations {
		switch b.BgpStatus {
		case types.BgpStatusUp:
			up = append(up, aws.ToString(b.TransitGatewayAddress))
		case types.BgpStatusDown:
		default:
			return nil
		}
	}
	slices.Sort(up)
	return up
}

// Assignment uses the two neighbors returned by EC2, independent of their order.
func (peer *Peer) Assignment(g *api.NektarGateway, n *corev1.Node, lease api.AddressLeaseSpec) (api.TunnelSpec, error) {
	p := peer.raw
	var spec api.TunnelSpec
	c := p.ConnectPeerConfiguration
	if c == nil || c.Protocol != "gre" || len(c.InsideCidrBlocks) != 1 || len(c.BgpConfigurations) != 2 || aws.ToString(p.TransitGatewayConnectPeerId) == "" {
		return spec, fmt.Errorf("incomplete GRE peer for %s", n.Name)
	}
	local := aws.ToString(c.PeerAddress)
	outer, err := netip.ParseAddr(aws.ToString(c.TransitGatewayAddress))
	if err != nil || !outer.Is4() || outer.String() == local || !slices.Contains(n.Status.Addresses, corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: local}) {
		return spec, fmt.Errorf("invalid outer addresses for %s", n.Name)
	}
	inside, err := netip.ParsePrefix(c.InsideCidrBlocks[0])
	if err != nil || !inside.Addr().Is4() || !inside.Addr().IsLinkLocalUnicast() || inside.Bits() != 29 || inside != inside.Masked() {
		return spec, fmt.Errorf("invalid inside subnet for %s", n.Name)
	}
	first := inside.Addr().Next()
	remoteASN := aws.ToInt64(c.BgpConfigurations[0].TransitGatewayAsn)
	var neighbors []string
	for _, b := range c.BgpConfigurations {
		addr, err := netip.ParseAddr(aws.ToString(b.TransitGatewayAddress))
		if err != nil || !inside.Contains(addr) || addr == inside.Addr() || addr == first || !inside.Contains(addr.Next()) ||
			aws.ToString(b.PeerAddress) != first.String() || aws.ToInt64(b.PeerAsn) != int64(g.Spec.BGP.LocalASN) ||
			remoteASN == 0 || aws.ToInt64(b.TransitGatewayAsn) != remoteASN || slices.Contains(neighbors, addr.String()) {
			return spec, fmt.Errorf("inconsistent BGP neighbors for %s", n.Name)
		}
		neighbors = append(neighbors, addr.String())
	}
	slices.Sort(neighbors)
	return api.TunnelSpec{
		DesiredState:         "Present",
		ReturnCIDRs:          g.Spec.ReturnCIDRs,
		GatewayRef:           lease.GatewayRef,
		NodeRef:              lease.NodeRef,
		AssignmentGeneration: lease.AssignmentGeneration,
		AWS:                  api.TunnelAWS{ConnectAttachmentID: aws.ToString(p.TransitGatewayAttachmentId), ConnectPeerID: aws.ToString(p.TransitGatewayConnectPeerId), ApplianceOuterAddress: local, TransitGatewayOuterAddress: outer.String()},
		GRE:                  api.TunnelGRE{InsideCIDR: inside.String(), LocalAddress: first.String(), RemoteAddresses: neighbors},
		BGP:                  api.TunnelBGP{LocalASN: g.Spec.BGP.LocalASN, RemoteASN: api.ASN(remoteASN)},
	}, nil
}
