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

// Exercise the actual SDK serializer, including EC2 field names and XML.
func TestConnectAPI(t *testing.T) {
	for _, lose := range []bool{false, true} {
		state := &serverState{fixture: fixture{Router: netip.MustParseAddr("10.0.0.2"), Nodes: []string{"10.0.0.1", "10.0.0.3"}, LoseResponses: lose}}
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
		interfaces, err := c.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{Filters: []types.Filter{
			{Name: aws.String("private-ip-address"), Values: []string{"10.0.0.1", "10.0.0.9", "10.0.0.3"}},
			{Name: aws.String("vpc-id"), Values: []string{vpcID}},
		}})
		if err != nil || len(interfaces.NetworkInterfaces) != 2 {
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
		attachments := func() []types.TransitGatewayConnect {
			out, err := c.DescribeTransitGatewayConnects(ctx, &ec2.DescribeTransitGatewayConnectsInput{
				Filters: []types.Filter{{Name: aws.String("transit-gateway-id"), Values: []string{gatewayID}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			return out.TransitGatewayConnects
		}
		if len(attachments()) != 1 {
			t.Fatal("missing or duplicate attachment")
		}
		conn := attachments()[0]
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
		remove := &ec2.DeleteTransitGatewayConnectInput{TransitGatewayAttachmentId: id}
		_, err = c.DeleteTransitGatewayConnect(ctx, remove)
		var apiErr smithy.APIError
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
		if attachments()[0].State != "deleting" || attachments()[0].State != "deleted" || len(attachments()) != 0 {
			t.Fatal("attachment leaked")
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
	state := &serverState{}
	server := httptest.NewServer(state)
	defer server.Close()
	client := ec2.New(ec2.Options{BaseEndpoint: aws.String(server.URL), Region: "eu-west-1", Credentials: aws.AnonymousCredentials{}, Retryer: aws.NopRetryer{}})
	const action = "DescribeTransitGateways"
	for _, code := range []string{"RequestLimitExceeded", "UnauthorizedOperation", ""} {
		res, err := http.PostForm(server.URL+"/fault", url.Values{"Action": {action}, "Code": {code}})
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusNoContent {
			t.Fatal(res.Status)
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
	if state.Requests[action] != 6 {
		t.Fatal(state.Requests)
	}
}
