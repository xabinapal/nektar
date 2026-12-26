package main

import (
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
)

// Exercise the actual Query serializer and XML decoder against loopback.
func TestConnectAPI(t *testing.T) {
	p := peer{ID: "tgw-connect-peer-00000000000000001", Assignment: "default/test/node/1", Outer: "10.0.0.1", Inside: "169.254.100.0/29", Local: "169.254.100.1", Neighbors: [2]string{"169.254.100.2", "169.254.100.3"}}
	server := httptest.NewServer(fixture{ClusterUID: "cluster", GatewayUID: "gateway", Router: "10.0.0.2", Peers: []peer{p}})
	defer server.Close()
	client := ec2.New(ec2.Options{BaseEndpoint: aws.String(server.URL), Region: "eu-west-1", Credentials: aws.AnonymousCredentials{}})
	ctx := t.Context()
	connections, err := client.DescribeTransitGatewayConnects(ctx, &ec2.DescribeTransitGatewayConnectsInput{
		Filters: []types.Filter{{Name: aws.String("transit-gateway-id"), Values: []string{gatewayID}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(connections.TransitGatewayConnects) != 1 {
		t.Fatal("expected one attachment")
	}
	conn := connections.TransitGatewayConnects[0]
	if aws.ToString(conn.TransitGatewayAttachmentId) != attachmentID || conn.State != "available" || len(conn.Tags) != 3 {
		t.Fatalf("bad attachment: %+v", conn)
	}
	input := &ec2.DescribeTransitGatewayConnectPeersInput{Filters: []types.Filter{{Name: aws.String("transit-gateway-attachment-id"), Values: []string{attachmentID}}}}
	peers, err := client.DescribeTransitGatewayConnectPeers(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if len(peers.TransitGatewayConnectPeers) != 1 {
		t.Fatal("expected one peer")
	}
	got := peers.TransitGatewayConnectPeers[0]
	c := got.ConnectPeerConfiguration
	if aws.ToString(got.TransitGatewayConnectPeerId) != p.ID || len(got.Tags) != 4 || c == nil || len(c.InsideCidrBlocks) != 1 || c.InsideCidrBlocks[0] != p.Inside || len(c.BgpConfigurations) != 2 {
		t.Fatalf("bad peer: %+v %+v", got, c)
	}
	for i, b := range c.BgpConfigurations {
		if aws.ToString(b.TransitGatewayAddress) != p.Neighbors[i] || aws.ToString(b.PeerAddress) != p.Local || aws.ToInt64(b.TransitGatewayAsn) != 64512 || aws.ToInt64(b.PeerAsn) != 65010 {
			t.Fatalf("bad neighbor: %+v", b)
		}
	}
	input.Filters[0].Values = []string{"tgw-attach-00000000000000002"}
	empty, err := client.DescribeTransitGatewayConnectPeers(ctx, input)
	if err != nil || len(empty.TransitGatewayConnectPeers) != 0 {
		t.Fatalf("unrelated attachment: %v %v", empty, err)
	}
	_, err = client.DeleteTransitGatewayConnectPeer(ctx, &ec2.DeleteTransitGatewayConnectPeerInput{TransitGatewayConnectPeerId: aws.String(p.ID)})
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) || apiErr.ErrorCode() != "InvalidAction" {
		t.Fatalf("expected rejected mutation, got %v", err)
	}
}
