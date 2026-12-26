// Package controller reconciles gateway assignments from existing peers.
package controller

import (
	"context"
	"reflect"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	"github.com/dvzrio/nektar/internal/awsclient"
)

const finalizer = "nektar.dvzr.io/assignments"

type reconciler struct {
	client.Client
	reader     client.Reader
	connect    awsclient.Connect
	clusterUID string
}

func Setup(ctx context.Context, mgr ctrl.Manager) error {
	var system corev1.Namespace
	if err := mgr.GetAPIReader().Get(ctx, client.ObjectKey{Name: "kube-system"}, &system); err != nil {
		return err
	}
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return err
	}
	r := &reconciler{mgr.GetClient(), mgr.GetAPIReader(), ec2.NewFromConfig(cfg), string(system.UID)}
	return ctrl.NewControllerManagedBy(mgr).For(&api.NektarGateway{}).
		Watches(&api.NektarTunnel{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			ref := obj.(*api.NektarTunnel).Spec.GatewayRef
			return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}}}
		})).Complete(r)
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var g api.NektarGateway
	if err := r.Get(ctx, req.NamespacedName, &g); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !g.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &g)
	}
	if controllerutil.AddFinalizer(&g, finalizer) {
		return ctrl.Result{}, r.Update(ctx, &g)
	}
	status := *g.Status.DeepCopy()
	status.ObservedGeneration = g.Generation
	status.Assigned, status.Observed = 0, 0
	set := func(kind string, value metav1.ConditionStatus, reason, message string) {
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: kind, Status: value, Reason: reason, Message: message, ObservedGeneration: g.Generation})
	}
	selector, err := metav1.LabelSelectorAsSelector(&g.Spec.Placement.NodeSelector)
	switch {
	case err != nil || selector.Empty():
		set("AssignmentsResolved", metav1.ConditionFalse, "InvalidSelector", "An explicit gateway node selector is required")
	default:
		var nodes corev1.NodeList
		if err := r.reader.List(ctx, &nodes, client.MatchingLabelsSelector{Selector: selector}); err != nil {
			return ctrl.Result{}, err
		}
		specs, err := awsclient.Resolve(ctx, r.connect, r.clusterUID, &g, nodes.Items)
		if err != nil {
			ctrl.LoggerFrom(ctx).Info("Cannot resolve Connect inventory", "error", err.Error())
			set("AssignmentsResolved", metav1.ConditionUnknown, "InventoryUnavailable", "Cannot confirm a complete set of matching Connect peers")
			break
		}
		for _, spec := range specs {
			name := tunnelName(spec)
			var tunnel api.NektarTunnel
			err := r.Get(ctx, client.ObjectKey{Name: name}, &tunnel)
			if client.IgnoreNotFound(err) != nil {
				return ctrl.Result{}, err
			}
			if err != nil {
				tunnel.Name = name
				tunnel.Spec = spec
				if err := r.Create(ctx, &tunnel); err != nil {
					return ctrl.Result{}, err
				}
			}
			if !reflect.DeepEqual(tunnel.Spec, spec) || !tunnel.DeletionTimestamp.IsZero() {
				set("AssignmentsResolved", metav1.ConditionFalse, "AssignmentConflict", "Existing assignment does not match the peer and owner")
				break
			}
			status.Assigned++
			if observed(&tunnel) {
				status.Observed++
			}
		}
		if status.Assigned == g.Spec.Placement.Replicas {
			set("AssignmentsResolved", metav1.ConditionTrue, "PeersMatched", "All requested peers are assigned")
		}
	}
	if status.Observed == g.Spec.Placement.Replicas {
		set("HostsObserved", metav1.ConditionTrue, "TunnelsObserved", "Agents observed matching GRE links")
	} else {
		set("HostsObserved", metav1.ConditionFalse, "Pending", "Waiting for current tunnel observations")
	}
	if !reflect.DeepEqual(status, g.Status) {
		g.Status = status
		if err := r.Status().Update(ctx, &g); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
}

func observed(t *api.NektarTunnel) bool {
	s := t.Status
	observed := meta.FindStatusCondition(s.Conditions, "HostObserved")
	return s.NodeUID == t.Spec.NodeRef.UID && s.AssignmentGeneration == t.Spec.AssignmentGeneration &&
		s.ObservedGeneration == t.Generation && observed != nil && observed.ObservedGeneration == t.Generation && observed.Status == metav1.ConditionTrue
}

func tunnelName(spec api.TunnelSpec) string {
	return "tunnel-" + string(spec.GatewayRef.UID) + "-" + string(spec.NodeRef.UID)
}

// A namespaced Gateway cannot own cluster-scoped objects via ownerReferences.
// Check the full identity and use a UID precondition even on retries.
func (r *reconciler) finalize(ctx context.Context, g *api.NektarGateway) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(g, finalizer) {
		return ctrl.Result{}, nil
	}
	var tunnels api.NektarTunnelList
	if err := r.reader.List(ctx, &tunnels); err != nil {
		return ctrl.Result{}, err
	}
	owner := api.GatewayReference{Namespace: g.Namespace, Name: g.Name, UID: g.UID}
	pending := false
	for i := range tunnels.Items {
		t := &tunnels.Items[i]
		if t.Spec.GatewayRef != owner || t.Name != tunnelName(t.Spec) {
			continue
		}
		pending = true
		if t.DeletionTimestamp.IsZero() {
			if err := r.Delete(ctx, t, client.Preconditions{UID: &t.UID}); client.IgnoreNotFound(err) != nil {
				return ctrl.Result{}, err
			}
		}
	}
	if pending {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	controllerutil.RemoveFinalizer(g, finalizer)
	return ctrl.Result{}, r.Update(ctx, g)
}
