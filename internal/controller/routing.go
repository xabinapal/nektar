package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/types"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	"github.com/dvzrio/nektar/internal/aws/tgwconnect"
)

func associationMatches(ref api.AttachmentStatus, want *api.RouteTables) bool {
	return ref.Association != "" && (want == nil || ref.Association == want.Association)
}

func tablesMatch(ref api.AttachmentStatus, want *api.RouteTables) bool {
	return associationMatches(ref, want) && len(ref.Propagation) > 0 &&
		(want == nil || slices.Equal(ref.Propagation, slices.Sorted(slices.Values(want.Propagation))))
}

// Only examine relationships on attachments whose tokens and identities
// matched this Gateway. Never change the underlying VPC attachment.
func (r *reconciler) routing(ctx context.Context, g *api.NektarGateway, found map[string]*tgwconnect.Attachment, owned map[types.UID]*api.NektarAddressLease, pending error) (map[string]bool, error) {
	spec := g.Spec.AWS.TransitGatewayConnect
	want := spec.RouteTables
	verified := make(map[string]bool)
	withdraw := func(id string) {
		for _, l := range owned {
			if l.Spec.ConnectAttachmentID == id {
				if err := r.bgp.Unpublish(ctx, l); err != nil {
					pending = errors.Join(pending, err)
				}
			}
		}
	}
	if err := r.cloud.ValidateTables(ctx, spec); err != nil {
		if errors.Is(err, tgwconnect.ErrRouteTables) {
			// The requested tables are invalid for every attachment. Invalidate
			// the saved proof as well so restriction retries during EC2 backoff.
			for i := range g.Status.Attachments {
				ref := &g.Status.Attachments[i]
				ref.Propagation = nil
				withdraw(ref.ID)
			}
		}
		return verified, errors.Join(err, pending)
	}
	var change *api.AttachmentStatus
	for i := range g.Status.Attachments {
		ref := &g.Status.Attachments[i]
		a := found[ref.Token]
		if ref.Retiring || a == nil || a.State != "available" {
			continue
		}
		stable, err := r.cloud.ObserveAssociation(ctx, spec.TransitGatewayID, ref)
		if err != nil {
			return verified, errors.Join(err, pending)
		}
		// Act on a wrong association before asking about propagation.
		associated := associationMatches(*ref, want)
		if !associated {
			withdraw(ref.ID)
		}
		if !stable {
			pending = errors.Join(pending, errPending)
			continue
		}
		stable, err = r.cloud.ObservePropagation(ctx, ref, want)
		if err != nil {
			if associated && !tablesMatch(*ref, want) {
				withdraw(ref.ID)
			}
			return verified, errors.Join(err, pending)
		}
		if stable && tablesMatch(*ref, want) {
			verified[ref.ID] = true
			continue
		}
		if associated {
			withdraw(ref.ID)
		}
		if !stable {
			pending = errors.Join(pending, errPending)
		} else if change == nil {
			change = ref
		}
	}
	if pending != nil || change == nil {
		return verified, pending
	}
	if want == nil {
		return verified, fmt.Errorf("%w: %s needs an association and propagation", tgwconnect.ErrRouteTables, change.ID)
	}
	if err := r.cloud.ApplyTables(ctx, *change, want); err != nil {
		return verified, err
	}
	return verified, errPending
}
