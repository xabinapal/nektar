package tgwconnect

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

var ErrRouteTables = errors.New("invalid transit gateway routing")

// Validate before creating an attachment or changing any routing relationship.
func (c *Client) ValidateTables(ctx context.Context, spec api.TransitGatewayConnect) error {
	if spec.RouteTables == nil {
		return nil
	}
	tables := map[string]bool{}
	pages := ec2.NewDescribeTransitGatewayRouteTablesPaginator(c.ec2, &ec2.DescribeTransitGatewayRouteTablesInput{
		Filters: []types.Filter{{Name: aws.String("transit-gateway-id"), Values: []string{spec.TransitGatewayID}}},
	})
	for pages.HasMorePages() {
		out, err := pages.NextPage(ctx)
		if err != nil {
			return err
		}
		for _, t := range out.TransitGatewayRouteTables {
			if t.State == "available" && aws.ToString(t.TransitGatewayId) == spec.TransitGatewayID {
				tables[aws.ToString(t.TransitGatewayRouteTableId)] = true
			}
		}
	}
	for _, id := range append(slices.Clone(spec.RouteTables.Propagation), spec.RouteTables.Association) {
		if !tables[id] {
			return fmt.Errorf("%w: %s is unavailable on %s", ErrRouteTables, id, spec.TransitGatewayID)
		}
	}
	return nil
}

// An in-flight change must settle before another write or publication.
func (c *Client) ObserveAssociation(ctx context.Context, tgw string, ref *api.AttachmentStatus) (bool, error) {
	out, err := c.ec2.DescribeTransitGatewayAttachments(ctx, &ec2.DescribeTransitGatewayAttachmentsInput{
		TransitGatewayAttachmentIds: []string{ref.ID},
	})
	if err != nil {
		return false, err
	}
	if len(out.TransitGatewayAttachments) != 1 {
		return false, ErrConflict
	}
	a := out.TransitGatewayAttachments[0]
	if aws.ToString(a.TransitGatewayId) != tgw || aws.ToString(a.TransitGatewayAttachmentId) != ref.ID || a.ResourceType != "connect" {
		return false, ErrConflict
	}
	stable := a.State == "available"
	association := ""
	if v := a.Association; v != nil && v.State != "disassociated" {
		association = aws.ToString(v.TransitGatewayRouteTableId)
		stable = stable && v.State == "associated" && association != ""
	}
	ref.Association = association
	if !stable {
		ref.Association = ""
	}
	return stable, nil
}

func (c *Client) ObservePropagation(ctx context.Context, ref *api.AttachmentStatus, want *api.RouteTables) (bool, error) {
	var propagation []string
	stable := true
	pages := ec2.NewGetTransitGatewayAttachmentPropagationsPaginator(c.ec2, &ec2.GetTransitGatewayAttachmentPropagationsInput{
		TransitGatewayAttachmentId: &ref.ID,
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return false, err
		}
		for _, p := range page.TransitGatewayAttachmentPropagations {
			if p.State == "disabled" {
				continue
			}
			id := aws.ToString(p.TransitGatewayRouteTableId)
			stable = stable && p.State == "enabled" && id != ""
			// A later page may fail. Invalidate proven drift immediately,
			// without treating an incomplete list as the desired state.
			if !stable || want != nil && !slices.Contains(want.Propagation, id) {
				ref.Propagation = nil
			}
			propagation = append(propagation, id)
		}
	}
	if !stable {
		propagation = nil
	}
	slices.Sort(propagation)
	ref.Propagation = propagation
	return stable, nil
}

// Change one relationship on a verified Connect attachment. Remove extra
// propagation first. The caller must observe each change through EC2.
func (c *Client) ApplyTables(ctx context.Context, ref api.AttachmentStatus, want *api.RouteTables) error {
	for _, id := range ref.Propagation {
		if !slices.Contains(want.Propagation, id) {
			_, err := c.ec2.DisableTransitGatewayRouteTablePropagation(ctx, &ec2.DisableTransitGatewayRouteTablePropagationInput{
				TransitGatewayAttachmentId: &ref.ID, TransitGatewayRouteTableId: &id,
			}, once)
			return err
		}
	}
	if ref.Association == "" {
		_, err := c.ec2.AssociateTransitGatewayRouteTable(ctx, &ec2.AssociateTransitGatewayRouteTableInput{
			TransitGatewayAttachmentId: &ref.ID, TransitGatewayRouteTableId: &want.Association,
		}, once)
		return err
	}
	if ref.Association != want.Association {
		_, err := c.ec2.DisassociateTransitGatewayRouteTable(ctx, &ec2.DisassociateTransitGatewayRouteTableInput{
			TransitGatewayAttachmentId: &ref.ID, TransitGatewayRouteTableId: &ref.Association,
		}, once)
		return err
	}
	for _, id := range want.Propagation {
		if !slices.Contains(ref.Propagation, id) {
			_, err := c.ec2.EnableTransitGatewayRouteTablePropagation(ctx, &ec2.EnableTransitGatewayRouteTablePropagationInput{
				TransitGatewayAttachmentId: &ref.ID, TransitGatewayRouteTableId: &id,
			}, once)
			return err
		}
	}
	return nil
}
