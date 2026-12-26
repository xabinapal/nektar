// Package agent records node-local observations without changing the host.
package agent

import (
	"context"
	"fmt"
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
	if err := r.Get(ctx, req.NamespacedName, &t); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if t.Spec.NodeRef.Name != r.node || !t.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	var node corev1.Node
	if err := r.reader.Get(ctx, client.ObjectKey{Name: r.node}, &node); err != nil {
		return ctrl.Result{}, err
	}
	if node.UID != t.Spec.NodeRef.UID || !node.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	status, err := observe(t.Spec)
	status.NodeUID = node.UID
	status.ObservedGeneration = t.Generation
	status.AssignmentGeneration = t.Spec.AssignmentGeneration
	status.Conditions = slices.Clone(t.Status.Conditions)
	condition := metav1.Condition{Type: "HostObserved", ObservedGeneration: t.Generation,
		Status: metav1.ConditionTrue, Reason: "LinkMatched", Message: "Observed the GRE endpoints and inside address"}
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Cannot inspect host")
		condition.Status, condition.Reason, condition.Message = metav1.ConditionUnknown, "InspectionFailed", "Cannot read host networking"
	} else if status.Interface == "" {
		condition.Status, condition.Reason, condition.Message = metav1.ConditionFalse, "LinkMissing", "No matching active GRE link and inside address"
	}
	meta.SetStatusCondition(&status.Conditions, condition)
	if !reflect.DeepEqual(t.Status, status) {
		t.Status = status
		// Update carries resourceVersion so a changed assignment invalidates this observation.
		if err := r.Status().Update(ctx, &t); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
}
