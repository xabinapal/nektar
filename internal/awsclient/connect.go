// Package awsclient reads existing Transit Gateway Connect resources.
package awsclient

import (
	"context"
	"fmt"
	"net/netip"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	corev1 "k8s.io/api/core/v1"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

// Connect deliberately exposes only paginated reads.
type Connect interface {
	ec2.DescribeTransitGatewayConnectsAPIClient
	ec2.DescribeTransitGatewayConnectPeersAPIClient
}

func tag(tags []types.Tag, name string) string {
	for _, t := range tags {
		if aws.ToString(t.Key) == api.GroupVersion.Group+"/"+name {
			return aws.ToString(t.Value)
		}
	}
	return ""
}

// Resolve returns a complete, unambiguous set or no assignments. Missing
// inventory never authorizes provisioning, replacement or cleanup.
func Resolve(ctx context.Context, client Connect, clusterUID string, g *api.NektarGateway, nodes []corev1.Node) ([]api.TunnelSpec, error) {
	owned := func(tags []types.Tag) bool {
		return tag(tags, "managed") == "true" && tag(tags, "cluster-uid") == clusterUID && tag(tags, "gateway-uid") == string(g.UID)
	}
	connections := ec2.NewDescribeTransitGatewayConnectsPaginator(client, &ec2.DescribeTransitGatewayConnectsInput{
		Filters: []types.Filter{{Name: aws.String("transit-gateway-id"), Values: []string{g.Spec.AWS.TransitGatewayID}}},
	})
	var id string
	for connections.HasMorePages() {
		page, err := connections.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, a := range page.TransitGatewayConnects {
			if !owned(a.Tags) {
				continue
			}
			if id != "" || a.State != "available" || a.Options == nil || a.Options.Protocol != "gre" ||
				aws.ToString(a.TransitGatewayId) != g.Spec.AWS.TransitGatewayID ||
				aws.ToString(a.TransportTransitGatewayAttachmentId) != g.Spec.AWS.TransportAttachmentID {
				return nil, fmt.Errorf("conflicting or unavailable Connect attachment")
			}
			id = aws.ToString(a.TransitGatewayAttachmentId)
		}
	}
	if id == "" {
		return nil, fmt.Errorf("no matching Connect attachment")
	}

	candidates := make(map[string]*corev1.Node)
	for i := range nodes {
		n := &nodes[i]
		if n.DeletionTimestamp == nil {
			candidates[fmt.Sprintf("%s/%s/%s/%d", g.Namespace, g.Name, n.UID, g.Generation)] = n
		}
	}
	peers := ec2.NewDescribeTransitGatewayConnectPeersPaginator(client, &ec2.DescribeTransitGatewayConnectPeersInput{
		Filters: []types.Filter{{Name: aws.String("transit-gateway-attachment-id"), Values: []string{id}}},
	})
	var assignments []api.TunnelSpec
	for peers.HasMorePages() {
		page, err := peers.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, p := range page.TransitGatewayConnectPeers {
			if !owned(p.Tags) {
				continue
			}
			key := tag(p.Tags, "assignment")
			n := candidates[key]
			if n == nil || aws.ToString(p.TransitGatewayAttachmentId) != id || p.State != "available" {
				return nil, fmt.Errorf("unmatched or unavailable Connect peer")
			}
			spec, err := assignment(g, n, p)
			if err != nil {
				return nil, err
			}
			for _, other := range assignments {
				if spec.AWS.ConnectPeerID == other.AWS.ConnectPeerID || spec.GRE.InsideCIDR == other.GRE.InsideCIDR || spec.AWS.ApplianceOuterAddress == other.AWS.ApplianceOuterAddress {
					return nil, fmt.Errorf("duplicate peer, subnet or gateway address")
				}
			}
			assignments = append(assignments, spec)
			delete(candidates, key)
		}
	}
	if len(assignments) != int(g.Spec.Placement.Replicas) {
		return nil, fmt.Errorf("expected %d bound peers, found %d", g.Spec.Placement.Replicas, len(assignments))
	}
	return assignments, nil
}

func assignment(g *api.NektarGateway, n *corev1.Node, p types.TransitGatewayConnectPeer) (api.TunnelSpec, error) {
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
		GatewayRef:           api.GatewayReference{Namespace: g.Namespace, Name: g.Name, UID: g.UID},
		NodeRef:              api.NodeReference{Name: n.Name, UID: n.UID},
		AssignmentGeneration: g.Generation,
		AWS:                  api.TunnelAWS{ConnectAttachmentID: aws.ToString(p.TransitGatewayAttachmentId), ConnectPeerID: aws.ToString(p.TransitGatewayConnectPeerId), ApplianceOuterAddress: local, TransitGatewayOuterAddress: outer.String()},
		GRE:                  api.TunnelGRE{InsideCIDR: inside.String(), LocalAddress: first.String(), RemoteAddresses: neighbors},
		BGP:                  api.TunnelBGP{LocalASN: g.Spec.BGP.LocalASN, RemoteASN: api.ASN(remoteASN)},
	}, nil
}
