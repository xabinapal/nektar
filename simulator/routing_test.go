package main

import (
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

func TestAttachmentRouting(t *testing.T) {
	id := "tgw-attach-00000000000000001"
	server := httptest.NewServer(&serverState{fixture: testFixture(), Attachments: []attachment{{Gateway: gatewayID, ID: id, State: "available", Association: tables[0], Propagation: []string{tables[0]}}}})
	defer server.Close()
	c := ec2.New(ec2.Options{BaseEndpoint: aws.String(server.URL), Region: "eu-west-1", Credentials: aws.AnonymousCredentials{}, Retryer: aws.NopRetryer{}})
	ctx := t.Context()
	out, err := c.DescribeTransitGatewayRouteTables(ctx, &ec2.DescribeTransitGatewayRouteTablesInput{Filters: []types.Filter{{Name: aws.String("transit-gateway-id"), Values: []string{gatewayID}}}})
	if err != nil || len(out.TransitGatewayRouteTables) != len(tables) {
		t.Fatalf("tables: %v %v", out, err)
	}
	if _, err := c.DisableTransitGatewayRouteTablePropagation(ctx, &ec2.DisableTransitGatewayRouteTablePropagationInput{TransitGatewayAttachmentId: &id, TransitGatewayRouteTableId: &tables[0]}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DisassociateTransitGatewayRouteTable(ctx, &ec2.DisassociateTransitGatewayRouteTableInput{TransitGatewayAttachmentId: &id, TransitGatewayRouteTableId: &tables[0]}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.AssociateTransitGatewayRouteTable(ctx, &ec2.AssociateTransitGatewayRouteTableInput{TransitGatewayAttachmentId: &id, TransitGatewayRouteTableId: &tables[1]}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.EnableTransitGatewayRouteTablePropagation(ctx, &ec2.EnableTransitGatewayRouteTablePropagationInput{TransitGatewayAttachmentId: &id, TransitGatewayRouteTableId: &tables[2]}); err != nil {
		t.Fatal(err)
	}
	a, err := c.DescribeTransitGatewayAttachments(ctx, &ec2.DescribeTransitGatewayAttachmentsInput{TransitGatewayAttachmentIds: []string{id}})
	if err != nil || len(a.TransitGatewayAttachments) != 1 || a.TransitGatewayAttachments[0].Association == nil || aws.ToString(a.TransitGatewayAttachments[0].Association.TransitGatewayRouteTableId) != tables[1] {
		t.Fatalf("association: %+v %v", a, err)
	}
	p, err := c.GetTransitGatewayAttachmentPropagations(ctx, &ec2.GetTransitGatewayAttachmentPropagationsInput{TransitGatewayAttachmentId: &id})
	if err != nil || len(p.TransitGatewayAttachmentPropagations) != 1 || aws.ToString(p.TransitGatewayAttachmentPropagations[0].TransitGatewayRouteTableId) != tables[2] {
		t.Fatalf("propagation: %+v %v", p, err)
	}
}
