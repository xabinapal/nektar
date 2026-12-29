// Package agent reconciles the GRE link and scoped routes of each local assignment.
package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/dvzrio/nektar/api/v1alpha1"
)

var errReversePath = errors.New("strict rp_filter conflicts with the observed reverse route on the GRE interface")
var errConverging = errors.New("waiting for GRE configuration")

type reconciler struct {
	client.Client
	reader client.Reader
	node   string
}

func Setup(mgr ctrl.Manager, node string) error {
	if node == "" {
		return fmt.Errorf("NODE_NAME is required")
	}
	return ctrl.NewControllerManagedBy(mgr).For(&api.NektarTunnel{}).Complete(&reconciler{mgr.GetClient(), mgr.GetAPIReader(), node})
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var t api.NektarTunnel
	if err := r.reader.Get(ctx, req.NamespacedName, &t); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	// Deletion can advance generation. Reconfirm an explicit removal,
	// but never provision a terminating assignment.
	if t.Spec.NodeRef.Name != r.node || !slices.Contains(t.Finalizers, "nektar.dvzr.io/assignments") ||
		(!t.DeletionTimestamp.IsZero() && t.Spec.DesiredState != "Absent") {
		return ctrl.Result{}, nil
	}
	var node corev1.Node
	if err := r.reader.Get(ctx, client.ObjectKey{Name: r.node}, &node); err != nil {
		return ctrl.Result{}, err
	}
	if node.UID != t.Spec.NodeRef.UID || !node.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	status, err := apply(t.Spec)
	delay := 10 * time.Second
	status.NodeUID = node.UID
	status.ObservedGeneration = t.Generation
	status.AssignmentGeneration = t.Spec.AssignmentGeneration
	status.Conditions = slices.Clone(t.Status.Conditions)
	condition := metav1.Condition{Type: "HostObserved", ObservedGeneration: t.Generation,
		Status: metav1.ConditionTrue, Reason: "Configured", Message: "GRE and scoped routes configured"}
	if t.Spec.DesiredState == "Absent" {
		meta.RemoveStatusCondition(&status.Conditions, "HostObserved")
		condition.Type, condition.Reason, condition.Message = "HostStateRemoved", "Removed", "Owned host state removed"
	}
	if errors.Is(err, errConverging) {
		delay = time.Second
		condition.Status, condition.Reason, condition.Message = metav1.ConditionFalse, "Configuring", errConverging.Error()
	} else if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Cannot reconcile tunnel")
		condition.Status, condition.Reason, condition.Message = metav1.ConditionFalse, "HostUnavailable", "Cannot reconcile host networking"
		if errors.Is(err, errReversePath) {
			condition.Reason, condition.Message = "ReversePathConflict", errReversePath.Error()
		}
		if errors.Is(err, errConflict) {
			condition.Reason, condition.Message = "OwnershipConflict", errConflict.Error()
		}
	}
	meta.SetStatusCondition(&status.Conditions, condition)
	if t.Spec.DesiredState == "Absent" {
		meta.RemoveStatusCondition(&status.Conditions, "CiliumAttached")
	} else {
		attached := metav1.Condition{Type: "CiliumAttached", ObservedGeneration: t.Generation,
			Status: metav1.ConditionFalse, Reason: "DeviceNotAttached", Message: "Waiting for Cilium ingress and egress links"}
		if err == nil && attachedDevice("/run/cilium-devices", status.Interface) {
			attached.Status, attached.Reason, attached.Message = metav1.ConditionTrue, "LinksObserved", "Observed both Cilium device link pins"
		} else if err == nil {
			delay = 2 * time.Second
		}
		meta.SetStatusCondition(&status.Conditions, attached)
	}
	if updateObservation(&t, status) {
		// Update carries resourceVersion so a changed assignment invalidates this observation.
		if err := r.Status().Update(ctx, &t); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: delay}, nil
}

// Refresh unchanged live observations every 30 seconds or after a clock correction.
func updateObservation(t *api.NektarTunnel, status api.TunnelStatus) bool {
	status.LastChecked = t.Status.LastChecked
	changed := !reflect.DeepEqual(t.Status, status)
	if t.Spec.DesiredState == "Present" {
		now := metav1.Now()
		if changed || status.LastChecked == nil || now.Before(status.LastChecked) || now.Sub(status.LastChecked.Time) >= 30*time.Second {
			status.LastChecked = &now
			changed = true
		}
	}
	t.Status = status
	return changed
}

// Observe the native TCX device pins without opening any program or map.
// The external traffic test separately verifies Service translation.
func attachedDevice(root, device string) bool {
	if device == "" {
		return false
	}
	for _, name := range []string{"cil_from_netdev", "cil_to_netdev"} {
		if _, err := os.Stat(filepath.Join(root, device, "links", name)); err != nil {
			return false
		}
	}
	return true
}
