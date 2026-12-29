package tgwconnect

import (
	"context"
	"fmt"
	"net/netip"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

// Inventory is a snapshot for a single reconciliation. Inspect all Connect
// attachments on the TGW, including foreign peers that occupy inside networks.
type Inventory struct {
	Scope       string
	Cluster     string
	ASN         int64
	owner, vpc  string
	cidrs       []netip.Prefix
	attachments []types.TransitGatewayConnect
	peers       []types.TransitGatewayConnectPeer
}

func (c *Client) Inspect(ctx context.Context, g *api.NektarGateway) (*Inventory, error) {
	spec := g.Spec.AWS.TransitGatewayConnect
	gateways, err := c.ec2.DescribeTransitGateways(ctx, &ec2.DescribeTransitGatewaysInput{TransitGatewayIds: []string{spec.TransitGatewayID}})
	if err != nil {
		return nil, err
	}
	transports, err := c.ec2.DescribeTransitGatewayVpcAttachments(ctx, &ec2.DescribeTransitGatewayVpcAttachmentsInput{TransitGatewayAttachmentIds: []string{spec.TransportAttachmentID}})
	if err != nil {
		return nil, err
	}
	if len(gateways.TransitGateways) != 1 || len(transports.TransitGatewayVpcAttachments) != 1 {
		return nil, fmt.Errorf("missing transit gateway or VPC transport")
	}
	t, v := gateways.TransitGateways[0], transports.TransitGatewayVpcAttachments[0]
	inv := &Inventory{Cluster: c.cluster, owner: aws.ToString(t.OwnerId), vpc: aws.ToString(v.VpcId)}
	if t.State != "available" || v.State != "available" || t.Options == nil ||
		aws.ToString(t.TransitGatewayId) != spec.TransitGatewayID || aws.ToString(v.TransitGatewayId) != spec.TransitGatewayID ||
		aws.ToString(v.TransitGatewayAttachmentId) != spec.TransportAttachmentID || inv.owner == "" || inv.vpc == "" || aws.ToString(v.VpcOwnerId) != inv.owner {
		return nil, fmt.Errorf("expected an available same-account VPC attachment on the specified gateway")
	}
	inv.Scope = inv.owner + "/" + c.region + "/" + spec.TransitGatewayID
	inv.ASN = aws.ToInt64(t.Options.AmazonSideAsn)
	for _, block := range t.Options.TransitGatewayCidrBlocks {
		p, err := netip.ParsePrefix(block)
		if err == nil && p.Addr().Is4() {
			inv.cidrs = append(inv.cidrs, p)
		}
	}
	if len(inv.cidrs) == 0 || inv.ASN == 0 {
		return nil, fmt.Errorf("transit gateway requires a CIDR and ASN")
	}
	pages := ec2.NewDescribeTransitGatewayConnectsPaginator(c.ec2, &ec2.DescribeTransitGatewayConnectsInput{
		Filters: []types.Filter{{Name: aws.String("transit-gateway-id"), Values: []string{spec.TransitGatewayID}}},
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		inv.attachments = append(inv.attachments, page.TransitGatewayConnects...)
	}
	var ids []string
	for _, a := range inv.attachments {
		if a.State != "deleted" && a.State != "pending" {
			ids = append(ids, aws.ToString(a.TransitGatewayAttachmentId))
		}
	}
	for group := range slices.Chunk(ids, 100) {
		peers := ec2.NewDescribeTransitGatewayConnectPeersPaginator(c.ec2, &ec2.DescribeTransitGatewayConnectPeersInput{
			Filters: []types.Filter{{Name: aws.String("transit-gateway-attachment-id"), Values: group}},
		})
		for peers.HasMorePages() {
			page, err := peers.NextPage(ctx)
			if err != nil {
				return nil, err
			}
			inv.peers = append(inv.peers, page.TransitGatewayConnectPeers...)
		}
	}
	return inv, nil
}

// VerifyNodes checks primary addresses in batches instead of making an
// EC2 call per node on each reconciliation.
func (c *Client) VerifyNodes(ctx context.Context, inv *Inventory, addresses []string) error {
	for group := range slices.Chunk(addresses, 100) {
		want := make(map[string]bool)
		for _, address := range group {
			want[address] = true
		}
		pages := ec2.NewDescribeNetworkInterfacesPaginator(c.ec2, &ec2.DescribeNetworkInterfacesInput{Filters: []types.Filter{
			{Name: aws.String("vpc-id"), Values: []string{inv.vpc}},
			{Name: aws.String("private-ip-address"), Values: group},
		}})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return err
			}
			for _, eni := range page.NetworkInterfaces {
				ip := aws.ToString(eni.PrivateIpAddress)
				if !want[ip] || eni.Status != "in-use" || aws.ToString(eni.VpcId) != inv.vpc || aws.ToString(eni.OwnerId) != inv.owner {
					return fmt.Errorf("unexpected VPC interface for %s", ip)
				}
				delete(want, ip)
			}
		}
		if len(want) != 0 {
			return fmt.Errorf("missing primary VPC interface for selected nodes")
		}
	}
	return nil
}

// Reserve the possible outer addresses before creating an attachment or peer.
func (i *Inventory) CheckRoutes(spec api.GatewaySpec, nodes []string) error {
	excluded := slices.Clone(i.cidrs)
	pool, err := netip.ParsePrefix(spec.AWS.TransitGatewayConnect.InsidePool)
	if err != nil {
		return err
	}
	excluded = append(excluded, pool)
	for _, address := range nodes {
		ip, err := netip.ParseAddr(address)
		if err != nil {
			return err
		}
		excluded = append(excluded, netip.PrefixFrom(ip, 32))
	}
	_, err = spec.ReturnCIDRs.Prefixes(excluded...)
	return err
}

func (i *Inventory) Networks() ([]string, error) {
	var blocks []string
	for _, p := range i.peers {
		if p.State == "deleted" {
			continue
		}
		if p.ConnectPeerConfiguration == nil || len(p.ConnectPeerConfiguration.InsideCidrBlocks) == 0 {
			return nil, fmt.Errorf("incomplete peer inventory")
		}
		blocks = append(blocks, p.ConnectPeerConfiguration.InsideCidrBlocks...)
	}
	return blocks, nil
}

func (i *Inventory) Count(id string) int {
	n := 0
	for _, p := range i.peers {
		if p.State != "deleted" && aws.ToString(p.TransitGatewayAttachmentId) == id {
			n++
		}
	}
	return n
}

func (i *Inventory) gatewayAddress(address string) bool {
	a, err := netip.ParseAddr(address)
	return err == nil && slices.ContainsFunc(i.cidrs, func(p netip.Prefix) bool { return p.Contains(a) })
}
