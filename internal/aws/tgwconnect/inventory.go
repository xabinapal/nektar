package tgwconnect

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"path"
	"slices"
	"strings"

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
	VPCID       string
	Underlays   map[string][]netip.Prefix
	owner       string
	subnets     []string
	attachments []types.TransitGatewayConnect
	peers       []types.TransitGatewayConnectPeer
}

func (c *Client) gateway(ctx context.Context, id string) (*Inventory, error) {
	gateways, err := c.ec2.DescribeTransitGateways(ctx, &ec2.DescribeTransitGatewaysInput{TransitGatewayIds: []string{id}})
	if err != nil {
		return nil, err
	}
	if len(gateways.TransitGateways) != 1 {
		return nil, fmt.Errorf("missing transit gateway %s", id)
	}
	t := gateways.TransitGateways[0]
	inv := &Inventory{Cluster: c.cluster, owner: aws.ToString(t.OwnerId)}
	if t.State != "available" || t.Options == nil || aws.ToString(t.TransitGatewayId) != id || inv.owner == "" {
		return nil, fmt.Errorf("expected available transit gateway %s", id)
	}
	inv.Scope = inv.owner + "/" + c.region + "/" + id
	inv.ASN = aws.ToInt64(t.Options.AmazonSideAsn)
	var blocks []netip.Prefix
	for _, block := range t.Options.TransitGatewayCidrBlocks {
		p, err := netip.ParsePrefix(block)
		if err != nil || p != p.Masked() {
			return nil, ErrConflict
		}
		if p.Addr().Is4() {
			blocks = append(blocks, p)
		}
	}
	if len(blocks) == 0 || inv.ASN == 0 {
		return nil, fmt.Errorf("transit gateway requires a CIDR and ASN")
	}
	inv.Underlays = map[string][]netip.Prefix{inv.Scope: blocks}
	return inv, nil
}

// InspectUnderlay reads each additional TGW on candidate nodes only once.
func (c *Client) InspectUnderlay(ctx context.Context, inv *Inventory, scope string) error {
	if inv.Underlays[scope] != nil {
		return nil
	}
	id, ok := strings.CutPrefix(scope, inv.owner+"/"+c.region+"/")
	if !ok {
		return ErrConflict
	}
	other, err := c.gateway(ctx, id)
	if err != nil {
		return err
	}
	if other.Scope != scope {
		return ErrConflict
	}
	inv.Underlays[scope] = other.Underlays[scope]
	return nil
}

func (c *Client) Inspect(ctx context.Context, g *api.NektarGateway) (*Inventory, error) {
	spec := g.Spec.AWS.TransitGatewayConnect
	inv, err := c.gateway(ctx, spec.TransitGatewayID)
	if err != nil {
		return nil, err
	}
	transports, err := c.ec2.DescribeTransitGatewayVpcAttachments(ctx, &ec2.DescribeTransitGatewayVpcAttachmentsInput{TransitGatewayAttachmentIds: []string{spec.TransportAttachmentID}})
	if err != nil {
		return nil, err
	}
	if len(transports.TransitGatewayVpcAttachments) != 1 {
		return nil, fmt.Errorf("missing VPC transport")
	}
	v := transports.TransitGatewayVpcAttachments[0]
	inv.VPCID, inv.subnets = aws.ToString(v.VpcId), v.SubnetIds
	if v.State != "available" || aws.ToString(v.TransitGatewayId) != spec.TransitGatewayID ||
		aws.ToString(v.TransitGatewayAttachmentId) != spec.TransportAttachmentID || inv.VPCID == "" || aws.ToString(v.VpcOwnerId) != inv.owner {
		return nil, fmt.Errorf("expected an available same-account VPC attachment on the specified gateway")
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

// OuterCIDRs is the sorted IPv4 underlay recorded with each reservation.
func (i *Inventory) OuterCIDRs(scope string) api.IPv4Networks {
	blocks := make(api.IPv4Networks, len(i.Underlays[scope]))
	for j, p := range i.Underlays[scope] {
		blocks[j] = p.String()
	}
	slices.Sort(blocks)
	return blocks
}

// An unknown interface cannot justify replacing a working assignment.
type Transport uint8

const (
	Unverified Transport = iota
	OutsideTransport
	Covered
)

// VerifyNodes distinguishes a verified primary outside the served zones
// from missing or incomplete interface evidence.
func (c *Client) VerifyNodes(ctx context.Context, inv *Inventory, providers map[string]string) (map[string]Transport, error) {
	if len(inv.subnets) == 0 {
		return nil, fmt.Errorf("no VPC transport subnets")
	}
	subnets, err := c.ec2.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{SubnetIds: inv.subnets})
	if err != nil {
		return nil, err
	}
	zones := make(map[string]bool)
	remaining := make(map[string]bool)
	for _, id := range inv.subnets {
		remaining[id] = true
	}
	for _, subnet := range subnets.Subnets {
		id, zone := aws.ToString(subnet.SubnetId), aws.ToString(subnet.AvailabilityZone)
		if !remaining[id] || zone == "" || aws.ToString(subnet.VpcId) != inv.VPCID || aws.ToString(subnet.OwnerId) != inv.owner || subnet.State != "available" {
			return nil, ErrConflict
		}
		zones[zone] = true
		delete(remaining, id)
	}
	if len(remaining) != 0 {
		return nil, fmt.Errorf("missing VPC transport subnets")
	}
	verified := make(map[string]Transport)
	for group := range slices.Chunk(slices.Sorted(maps.Keys(providers)), 100) {
		pages := ec2.NewDescribeNetworkInterfacesPaginator(c.ec2, &ec2.DescribeNetworkInterfacesInput{Filters: []types.Filter{
			{Name: aws.String("vpc-id"), Values: []string{inv.VPCID}},
			{Name: aws.String("private-ip-address"), Values: group},
		}})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return nil, err
			}
			for _, eni := range page.NetworkInterfaces {
				ip := aws.ToString(eni.PrivateIpAddress)
				if _, seen := verified[ip]; seen || !slices.Contains(group, ip) || aws.ToString(eni.VpcId) != inv.VPCID || aws.ToString(eni.OwnerId) != inv.owner {
					return nil, ErrConflict
				}
				a, zone := eni.Attachment, aws.ToString(eni.AvailabilityZone)
				verified[ip] = Unverified
				if eni.Status == "in-use" && zone != "" && a != nil && a.Status == "attached" &&
					a.DeviceIndex != nil && *a.DeviceIndex == 0 && aws.ToString(a.InstanceId) != "" {
					// Kubeadm can leave providerID empty. On AWS the last
					// component identifies the instance even across overlapping VPCs.
					if provider, ok := strings.CutPrefix(providers[ip], "aws://"); ok {
						if id := path.Base(provider); strings.HasPrefix(id, "i-") && id != *a.InstanceId {
							continue
						}
					}
					if zones[zone] {
						verified[ip] = Covered
					} else {
						verified[ip] = OutsideTransport
					}
				}
			}
		}
	}
	return verified, nil
}

// Reserve the possible outer addresses before creating an attachment or peer.
func (i *Inventory) CheckRoutes(spec api.GatewaySpec, nodes []string) error {
	excluded := slices.Clone(i.Underlays[i.Scope])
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

// ApplianceInUse covers every attachment on this TGW. Only the exact
// peer recovered from this inventory can exempt its own address.
func (i *Inventory) ApplianceInUse(address string, current *Peer) bool {
	for n := range i.peers {
		p := &i.peers[n]
		if p.State == "deleted" || current != nil && current.raw == p {
			continue
		}
		if cfg := p.ConnectPeerConfiguration; cfg != nil && aws.ToString(cfg.PeerAddress) == address {
			return true
		}
	}
	return false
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

func (i *Inventory) Covers(address string) bool {
	a, err := netip.ParseAddr(address)
	return err == nil && slices.ContainsFunc(i.Underlays[i.Scope], func(p netip.Prefix) bool { return p.Contains(a) })
}
