package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	ktypes "k8s.io/apimachinery/pkg/types"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	"github.com/dvzrio/nektar/internal/awsclient"
)

func tablesMatch(ref api.AttachmentStatus, want *api.RouteTables) bool {
	if want == nil {
		return ref.Association != "" && len(ref.Propagation) != 0
	}
	return ref.Association == want.Association && slices.Equal(ref.Propagation, slices.Sorted(slices.Values(want.Propagation)))
}

// Only examine relationships on attachments whose tokens and identities
// matched this Gateway. Never change the underlying VPC attachment.
func (r *reconciler) routing(ctx context.Context, g *api.NektarGateway, found map[string]*types.TransitGatewayConnect, owned map[ktypes.UID]*api.NektarAddressLease) error {
	want := g.Spec.AWS.RouteTables
	validation := r.cloud.ValidateTables(ctx, g.Spec.AWS)
	if validation != nil && !errors.Is(validation, awsclient.ErrRouteTables) {
		return validation
	}
	var change *api.AttachmentStatus
	var waiting bool
	for i := range g.Status.Attachments {
		ref := &g.Status.Attachments[i]
		a := found[ref.Token]
		if a == nil || a.State != "available" {
			continue
		}
		stable, err := r.cloud.ObserveTables(ctx, g.Spec.AWS.TransitGatewayID, ref)
		if err != nil {
			return err
		}
		if validation == nil && stable && tablesMatch(*ref, want) {
			continue
		}
		// Stop publishing through this attachment on policy drift. Other
		// attachments keep their existing paths during repair.
		for _, l := range owned {
			if l.Spec.ConnectAttachmentID == ref.ID {
				if err := r.deleteConfig(ctx, l, advertisement); err != nil && !errors.Is(err, errPending) {
					return err
				}
			}
		}
		waiting = true
		if stable && change == nil {
			change = ref
		}
	}
	if validation != nil {
		return validation
	}
	if change != nil {
		if want == nil {
			return fmt.Errorf("%w: %s needs an association and propagation", awsclient.ErrRouteTables, change.ID)
		}
		if err := r.cloud.ApplyTables(ctx, *change, want); err != nil {
			return err
		}
	}
	if waiting {
		return errPending
	}
	return nil
}
