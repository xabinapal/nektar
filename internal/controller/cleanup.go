package controller

import (
	"context"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	"github.com/dvzrio/nektar/internal/aws/tgwconnect"
)

const (
	replacementGrace = 30 * time.Second
	withdrawalGrace  = 30 * time.Second
)

// Approval on the cluster-scoped reservation is bound
// to its UID so reusing a /29 cannot transfer authorization.
func approved(l *api.NektarAddressLease, action string) bool {
	return l.UID != "" && l.Annotations[api.GroupVersion.Group+"/"+action] == string(l.UID)
}

// An unreachable kubelet, a cordon or a missing Agent label is insufficient.
// Read the unfiltered Node immediately before exercising the exception.
func (r *reconciler) lostNode(ctx context.Context, l *api.NektarAddressLease) (bool, error) {
	if !approved(l, "abandon-node") {
		return false, nil
	}
	var node corev1.Node
	err := r.reader.Get(ctx, client.ObjectKey{Name: l.Spec.NodeRef.Name}, &node)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return node.UID != l.Spec.NodeRef.UID, nil
}

func (r *reconciler) removeLease(ctx context.Context, g *api.NektarGateway, inv *tgwconnect.Inventory, l *api.NektarAddressLease) error {
	p, err := r.cloud.Peer(inv, g, l)
	if err != nil {
		return err
	}
	// An unsent reservation has no host to drain. After a leader change
	// its tunnel name could even belong to the winner of the same generation.
	if !claimed(l) {
		if p != nil {
			return tgwconnect.ErrConflict
		}
		return r.releaseLease(ctx, l)
	}
	if l.Status.Creating {
		if p == nil {
			return errUncertain
		}
		return r.recordPeer(ctx, l, p)
	}
	since := l.Status.DrainingSince
	if since == nil {
		since = g.DeletionTimestamp
	}
	if since == nil {
		l.Status.DrainingSince = new(metav1.Now())
		if err := r.Status().Update(ctx, l); err != nil {
			return err
		}
		return errPending
	}
	lost, err := r.lostNode(ctx, l)
	if err != nil {
		return err
	}
	if lost {
		ctrl.LoggerFrom(ctx).Info("Explicitly abandoning unverified node cleanup", "node", l.Spec.NodeRef, "leaseUID", l.UID, "peer", l.Status.ConnectPeerID)
	}
	if err := r.withdraw(ctx, l, since.Time, lost); err != nil {
		return err
	}
	switch {
	case p == nil && l.Status.ConnectPeerID != "":
		gone, err := r.cloud.PeerGone(ctx, l.Status.ConnectPeerID)
		if err != nil {
			return err
		}
		if !gone {
			return errPending
		}
	case p != nil && p.State != "deleted":
		if p.State == "pending" || p.State == "deleting" {
			return errPending
		}
		if p.State != "available" || l.Status.ConnectPeerID == "" {
			return tgwconnect.ErrConflict
		}
		if err := r.cloud.DeletePeer(ctx, l.Status.ConnectPeerID); err != nil {
			return err
		}
		return errPending
	}
	return r.releaseLease(ctx, l)
}

func (r *reconciler) releaseLease(ctx context.Context, l *api.NektarAddressLease) error {
	var err error
	if l.DeletionTimestamp == nil {
		err = r.Delete(ctx, l, client.Preconditions{UID: &l.UID, ResourceVersion: &l.ResourceVersion})
	} else if controllerutil.RemoveFinalizer(l, finalizer) {
		err = r.Update(ctx, l)
	}
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	return errPending
}

func (r *reconciler) removeAttachment(ctx context.Context, g *api.NektarGateway, inv *tgwconnect.Inventory, found map[string]*tgwconnect.Attachment, index int) error {
	ref := g.Status.Attachments[index]
	id, a := ref.ID, found[ref.Token]
	if a == nil {
		// A new ID may not be visible yet. Only trust NotFound after an
		// observed attachment was durably marked for retirement.
		if !ref.Retiring {
			return errUncertain
		}
		gone, err := r.cloud.AttachmentGone(ctx, id)
		if err != nil {
			return err
		}
		if !gone {
			return errPending
		}
	}
	if a == nil || a.State == "deleted" {
		g.Status.Attachments = slices.Delete(g.Status.Attachments, index, index+1)
		return errPending
	}
	if a.State == "deleting" || a.State == "pending" {
		return errPending
	}
	if a.State != "available" || inv.Count(id) != 0 {
		return tgwconnect.ErrConflict
	}
	if !ref.Retiring {
		g.Status.Attachments[index].Retiring = true
		return errPending
	}
	if err := r.cloud.DeleteAttachment(ctx, id); err != nil {
		return err
	}
	return errPending
}

// Only consult a speaker on the original node with its verified address.
func (r *reconciler) checkWithdrawal(ctx context.Context, l *api.NektarAddressLease, t *api.NektarTunnel) error {
	var node corev1.Node
	if r.reader.Get(ctx, client.ObjectKey{Name: l.Spec.NodeRef.Name}, &node) != nil || !matchesHost(&node, l) {
		return nil
	}
	settings, err := r.bgp.Settings(ctx, r.ciliumNamespace)
	if err != nil {
		return nil
	}
	return settings.Metrics(ctx, l.Spec.ApplianceOuterAddress, l, t.Spec).CheckRoutes(node.Name, 0)
}

// Withdraw the selector, remove only this BGP instance, then wait for the
// Agent to acknowledge removal of the exact host assignment.
func (r *reconciler) withdraw(ctx context.Context, l *api.NektarAddressLease, since time.Time, lost bool) error {
	if err := r.bgp.Unpublish(ctx, l); err != nil {
		return err
	}
	var t api.NektarTunnel
	err := r.reader.Get(ctx, client.ObjectKey{Name: tunnelName(l)}, &t)
	if apierrors.IsNotFound(err) {
		return r.bgp.Remove(ctx, l, lost)
	}
	if err != nil {
		return err
	}
	if t.Spec.GatewayRef != l.Spec.GatewayRef || t.Spec.NodeRef != l.Spec.NodeRef ||
		t.Spec.AssignmentGeneration != l.Spec.AssignmentGeneration || t.Spec.GRE.InsideCIDR != l.Spec.InsideCIDR ||
		t.Spec.AWS.ConnectPeerID != l.Status.ConnectPeerID || t.Spec.AWS.ConnectAttachmentID != l.Spec.ConnectAttachmentID ||
		t.Spec.AWS.ApplianceOuterAddress != l.Spec.ApplianceOuterAddress || t.Spec.AWS.TransitGatewayOuterAddress != l.Status.TransitGatewayOuterAddress {
		return tgwconnect.ErrConflict
	}
	// Give a speaker still advertising prefixes time to drain. Closing
	// the BGP instance also withdraws routes if counters never converge.
	if !lost && t.Spec.DesiredState == "Present" && time.Since(since) < withdrawalGrace {
		if err := r.checkWithdrawal(ctx, l, &t); err != nil {
			return err
		}
	}
	if err := r.bgp.Remove(ctx, l, lost); err != nil {
		return err
	}
	switch {
	case t.Spec.DesiredState != "Absent":
		t.Spec.DesiredState = "Absent"
		err = r.Update(ctx, &t)
	case !lost && !current(&t, "HostStateRemoved"):
		return errPending
	case t.DeletionTimestamp == nil:
		err = r.Delete(ctx, &t, client.Preconditions{UID: &t.UID})
	case controllerutil.RemoveFinalizer(&t, finalizer):
		err = r.Update(ctx, &t)
	}
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	return errPending
}
