package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
)

const (
	gatewayID   = "tgw-0123456789abcdef0"
	transportID = "tgw-attach-0123456789abcdef0"
	secondID    = "tgw-0123456789abcdef1"
)

var tables = []string{
	"tgw-rtb-00000000000000001", // AWS default
	"tgw-rtb-00000000000000002", // return traffic
	"tgw-rtb-00000000000000003", // production
	"tgw-rtb-00000000000000004", // shared
}

func testFixture() fixture {
	return fixture{Nodes: []string{"10.0.0.1", "10.0.0.3"}, Gateways: []gateway{{
		ID: gatewayID, Transport: transportID, Router: netip.MustParseAddr("10.0.0.2"), CIDR: netip.MustParsePrefix("10.0.0.0/24"),
		ASN: 64512, Tables: tables, Subnets: []string{"subnet-01", "subnet-02"},
	}, {
		ID: secondID, Transport: "tgw-attach-0123456789abcdef1", Router: netip.MustParseAddr("10.50.0.2"), CIDR: netip.MustParsePrefix("10.50.0.0/24"),
		ASN: 64530, Tables: []string{"tgw-rtb-10000000000000001"}, Subnets: []string{"subnet-03"},
	}}}
}

// Exercise the actual SDK serializer, including EC2 field names and XML.
func TestConnectAPI(t *testing.T) {
	for _, lose := range []bool{false, true} {
		state := &serverState{fixture: testFixture()}
		state.Gateways[0].LoseResponses = lose
		server := httptest.NewServer(state)
		t.Cleanup(server.Close)
		c := ec2.New(ec2.Options{BaseEndpoint: aws.String(server.URL), Region: "eu-west-1", Credentials: aws.AnonymousCredentials{}, Retryer: aws.NopRetryer{}})
		ctx := t.Context()
		gateways, err := c.DescribeTransitGateways(ctx, &ec2.DescribeTransitGatewaysInput{TransitGatewayIds: []string{gatewayID}})
		if err != nil || len(gateways.TransitGateways) != 1 || len(gateways.TransitGateways[0].Options.TransitGatewayCidrBlocks) != 1 {
			t.Fatalf("transit gateway: %v %v", gateways, err)
		}
		vpc, err := c.DescribeTransitGatewayVpcAttachments(ctx, &ec2.DescribeTransitGatewayVpcAttachmentsInput{TransitGatewayAttachmentIds: []string{transportID}})
		if err != nil || len(vpc.TransitGatewayVpcAttachments) != 1 || aws.ToString(vpc.TransitGatewayVpcAttachments[0].VpcOwnerId) != owner {
			t.Fatalf("transport: %v %v", vpc, err)
		}
		subnets, err := c.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{SubnetIds: vpc.TransitGatewayVpcAttachments[0].SubnetIds})
		if err != nil || len(subnets.Subnets) != 2 || aws.ToString(subnets.Subnets[1].AvailabilityZone) != "zone-1" {
			t.Fatalf("transport zones: %v %v", subnets, err)
		}
		interfaces, err := c.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{Filters: []types.Filter{
			{Name: aws.String("private-ip-address"), Values: []string{"10.0.0.1", "10.0.0.9", "10.0.0.3"}},
			{Name: aws.String("vpc-id"), Values: []string{vpcID}},
		}})
		if err != nil || len(interfaces.NetworkInterfaces) != 2 || aws.ToString(interfaces.NetworkInterfaces[0].AvailabilityZone) != "zone-0" || interfaces.NetworkInterfaces[0].Attachment == nil {
			t.Fatalf("node interfaces: %v %v", interfaces, err)
		}
		tags := []types.Tag{{Key: aws.String("nektar.dvzr.io/managed"), Value: aws.String("true")}}
		if _, err := c.DescribeTransitGatewayConnects(ctx, &ec2.DescribeTransitGatewayConnectsInput{
			Filters: []types.Filter{{Name: aws.String("wrong"), Values: []string{gatewayID}}},
		}); err == nil {
			t.Fatal("accepted unknown filter")
		}
		request := &ec2.CreateTransitGatewayConnectInput{
			TransportTransitGatewayAttachmentId: aws.String(transportID),
			Options:                             &types.CreateTransitGatewayConnectRequestOptions{Protocol: "gre"},
			TagSpecifications:                   []types.TagSpecification{{ResourceType: "transit-gateway-attachment", Tags: tags}},
		}
		request.TagSpecifications[0].ResourceType = "transit-gateway-connect-peer"
		if _, err := c.CreateTransitGatewayConnect(ctx, request); err == nil {
			t.Fatal("accepted wrong tag resource")
		}
		request.TagSpecifications[0].ResourceType = "transit-gateway-attachment"
		a, err := c.CreateTransitGatewayConnect(ctx, request)
		if (err != nil) != lose || (!lose && a.TransitGatewayConnect.State != "pending") {
			t.Fatalf("create attachment: %v %v", a, err)
		}
		attachments := func(gateway string) []types.TransitGatewayConnect {
			out, err := c.DescribeTransitGatewayConnects(ctx, &ec2.DescribeTransitGatewayConnectsInput{
				Filters: []types.Filter{{Name: aws.String("transit-gateway-id"), Values: []string{gateway}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			return out.TransitGatewayConnects
		}
		if len(attachments(gatewayID)) != 1 {
			t.Fatal("missing or duplicate attachment")
		}
		conn := attachments(gatewayID)[0]
		if conn.State != "available" || len(conn.Tags) != 1 {
			t.Fatalf("bad attachment: %+v", conn)
		}
		id := conn.TransitGatewayAttachmentId
		input := &ec2.CreateTransitGatewayConnectPeerInput{
			TransitGatewayAttachmentId: id, PeerAddress: aws.String("10.0.0.1"),
			InsideCidrBlocks: []string{"169.254.100.0/29"}, BgpOptions: &types.TransitGatewayConnectRequestBgpOptions{PeerAsn: aws.Int64(65010)},
			TagSpecifications: []types.TagSpecification{{ResourceType: "transit-gateway-connect-peer", Tags: tags}},
		}
		p, err := c.CreateTransitGatewayConnectPeer(ctx, input)
		if (err != nil) != lose || (!lose && p.TransitGatewayConnectPeer.State != "pending") {
			t.Fatalf("create peer: %v %v", p, err)
		}
		if _, err := c.CreateTransitGatewayConnectPeer(ctx, input); err == nil {
			t.Fatal("accepted duplicate")
		}
		peers := func(ids ...string) []types.TransitGatewayConnectPeer {
			out, err := c.DescribeTransitGatewayConnectPeers(ctx, &ec2.DescribeTransitGatewayConnectPeersInput{Filters: []types.Filter{{Name: aws.String("transit-gateway-attachment-id"), Values: ids}}})
			if err != nil {
				t.Fatal(err)
			}
			return out.TransitGatewayConnectPeers
		}
		if len(peers("unrelated")) != 0 || len(peers("unrelated", *id)) != 1 {
			t.Fatal("missing or duplicate peer")
		}
		peer := peers(*id)[0]
		cfg := peer.ConnectPeerConfiguration
		if peer.State != "available" || len(peer.Tags) != 1 || cfg == nil || len(cfg.BgpConfigurations) != 2 || cfg.InsideCidrBlocks[0] != input.InsideCidrBlocks[0] || aws.ToString(cfg.BgpConfigurations[1].TransitGatewayAddress) != "169.254.100.3" {
			t.Fatalf("invalid peer: %+v %+v", peer, cfg)
		}
		// The same appliance and /29 can be used independently on a second TGW.
		other := state.Gateways[1]
		request.TransportTransitGatewayAttachmentId = &other.Transport
		request.TagSpecifications[0].Tags = []types.Tag{{Key: aws.String("side"), Value: aws.String("b")}}
		if _, err := c.CreateTransitGatewayConnect(ctx, request); err != nil {
			t.Fatal(err)
		}
		if len(attachments(other.ID)) != 1 || len(attachments(gatewayID)) != 1 {
			t.Fatal("cross-gateway inventory")
		}
		second := attachments(other.ID)[0].TransitGatewayAttachmentId
		input.TransitGatewayAttachmentId = second
		input.TagSpecifications[0].Tags = request.TagSpecifications[0].Tags
		kept, err := c.CreateTransitGatewayConnectPeer(ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.AssociateTransitGatewayRouteTable(ctx, &ec2.AssociateTransitGatewayRouteTableInput{
			TransitGatewayAttachmentId: second, TransitGatewayRouteTableId: &tables[0]})
		var apiErr smithy.APIError
		if !errors.As(err, &apiErr) || apiErr.ErrorCode() != "InvalidRouteTableID.NotFound" {
			t.Fatalf("cross-gateway association: %v", err)
		}
		remove := &ec2.DeleteTransitGatewayConnectInput{TransitGatewayAttachmentId: id}
		_, err = c.DeleteTransitGatewayConnect(ctx, remove)
		if !errors.As(err, &apiErr) || apiErr.ErrorCode() != "DependencyViolation" {
			t.Fatalf("nonempty attachment: %v", err)
		}
		if _, err := c.DeleteTransitGatewayConnectPeer(ctx, &ec2.DeleteTransitGatewayConnectPeerInput{TransitGatewayConnectPeerId: peer.TransitGatewayConnectPeerId}); err != nil {
			t.Fatal(err)
		}
		if peers(*id)[0].State != "deleting" || peers(*id)[0].State != "deleted" || len(peers(*id)) != 0 {
			t.Fatal("peer leaked")
		}
		if _, err := c.DeleteTransitGatewayConnect(ctx, remove); err != nil {
			t.Fatal(err)
		}
		if attachments(gatewayID)[0].State != "deleting" || attachments(gatewayID)[0].State != "deleted" || len(attachments(gatewayID)) != 0 {
			t.Fatal("attachment leaked")
		}
		remaining := attachments(other.ID)
		if len(remaining) != 1 || *remaining[0].TransitGatewayAttachmentId != *second || *remaining[0].Tags[0].Value != "b" || len(peers(*second)) != 1 {
			t.Fatal("deleted the other inventory")
		}
		b := peers(*second)[0]
		cfg = b.ConnectPeerConfiguration
		if *b.TransitGatewayConnectPeerId != *kept.TransitGatewayConnectPeer.TransitGatewayConnectPeerId || b.State != "available" ||
			*b.Tags[0].Value != "b" || *cfg.TransitGatewayAddress != other.Router.String() || *cfg.BgpConfigurations[0].TransitGatewayAsn != other.ASN {
			t.Fatalf("changed other peer: %+v", b)
		}
		_, err = c.DescribeTransitGatewayConnectPeers(ctx, &ec2.DescribeTransitGatewayConnectPeersInput{TransitGatewayConnectPeerIds: []string{*peer.TransitGatewayConnectPeerId}})
		if !errors.As(err, &apiErr) || apiErr.ErrorCode() != "InvalidTransitGatewayConnectPeerID.NotFound" {
			t.Fatalf("missing peer: %v", err)
		}
		_, err = c.DescribeTransitGatewayConnects(ctx, &ec2.DescribeTransitGatewayConnectsInput{TransitGatewayAttachmentIds: []string{*id}})
		if !errors.As(err, &apiErr) || apiErr.ErrorCode() != "InvalidTransitGatewayAttachmentID.NotFound" {
			t.Fatalf("missing attachment: %v", err)
		}
	}
}

func TestFaultRecovery(t *testing.T) {
	state := &serverState{fixture: testFixture()}
	server := httptest.NewServer(state)
	defer server.Close()
	client := ec2.New(ec2.Options{BaseEndpoint: aws.String(server.URL), Region: "eu-west-1", Credentials: aws.AnonymousCredentials{}, Retryer: aws.NopRetryer{}})
	const action = "DescribeTransitGateways"
	res, err := http.PostForm(server.URL+"/fault", url.Values{"Gateway": {gatewayID}, "Action": {"DescribeSubnets"}, "Code": {"UnauthorizedOperation"}})
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatal("accepted a VPC-wide fault")
	}
	for _, code := range []string{"RequestLimitExceeded", "UnauthorizedOperation", ""} {
		res, err := http.PostForm(server.URL+"/fault", url.Values{"Gateway": {gatewayID}, "Action": {action}, "Code": {code}})
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusNoContent {
			t.Fatal(res.Status)
		}
		if _, err := client.DescribeTransitGateways(t.Context(), &ec2.DescribeTransitGatewaysInput{TransitGatewayIds: []string{secondID}}); err != nil {
			t.Fatalf("fault crossed gateways: %v", err)
		}
		for range 2 {
			_, err = client.DescribeTransitGateways(t.Context(), &ec2.DescribeTransitGatewaysInput{TransitGatewayIds: []string{gatewayID}})
			var apiErr smithy.APIError
			if code == "" && err != nil || code != "" && (!errors.As(err, &apiErr) || apiErr.ErrorCode() != code) {
				t.Fatalf("wanted %q, got %v", code, err)
			}
		}
	}
	state.Lock()
	defer state.Unlock()
	if state.Requests[action] != 9 {
		t.Fatal(state.Requests)
	}
}
