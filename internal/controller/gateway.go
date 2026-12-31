// Package controller reconciles Transit Gateway Connect resources and assignments.
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/flowcontrol"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	"github.com/dvzrio/nektar/internal/allocator"
	"github.com/dvzrio/nektar/internal/aws/tgwconnect"
	"github.com/dvzrio/nektar/internal/cilium"
	"github.com/dvzrio/nektar/internal/services"
)

const finalizer = "nektar.dvzr.io/assignments"

var (
	errRoutes      = errors.New("invalid return networks")
	errDevice      = errors.New("the Cilium device filter excludes GRE interface")
	errPending     = errors.New("waiting for current Connect resources")
	errUncertain   = errors.New("waiting for confirmation of a previous create")
	errThrottled   = errors.New("EC2 throttled the request. Retrying with backoff")
	errDisruption  = errors.New("replacement requires disruption")
	errUnavailable = errors.New("gateway node unavailable, retaining its peer and subnet")
	errTransport   = errors.New("incompatible gateway underlay")
	errPlacement   = errors.New("cannot match the requested gateway nodes")
)

type reconciler struct {
	client.Client
	reader          client.Reader
	bgp             cilium.Client
	cloud           *tgwconnect.Client
	agentNodes      client.MatchingLabels
	ciliumNamespace string
	backoff         *flowcontrol.Backoff
}

func Setup(ctx context.Context, mgr ctrl.Manager) error {
	var system corev1.Namespace
	if err := mgr.GetAPIReader().Get(ctx, client.ObjectKey{Name: "kube-system"}, &system); err != nil {
		return err
	}
	cloud, err := tgwconnect.New(ctx, string(system.UID), func(operation string) {
		requests.WithLabelValues(operation).Inc()
	})
	if err != nil {
		return err
	}
	r := &reconciler{
		ciliumNamespace: os.Getenv("CILIUM_NAMESPACE"),
		Client:          mgr.GetClient(), reader: mgr.GetAPIReader(),
		cloud:   cloud,
		bgp:     cilium.Client{ClusterUID: system.UID, Reader: mgr.GetAPIReader(), Writer: mgr.GetClient()},
		backoff: flowcontrol.NewBackOffWithJitter(2*time.Second, 45*time.Second, 0.25),
	}
	if err := json.Unmarshal([]byte(os.Getenv("AGENT_NODE_SELECTOR")), &r.agentNodes); err != nil || len(r.agentNodes) == 0 {
		return fmt.Errorf("AGENT_NODE_SELECTOR requires explicit Agent node labels")
	}
	// Status checkpoints must not turn a rejected request into a hot loop.
	changes := predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		return e.ObjectOld.GetUID() != e.ObjectNew.GetUID() || e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() ||
			e.ObjectNew.GetDeletionTimestamp() != nil && e.ObjectOld.GetDeletionTimestamp() == nil
	}}
	// Enqueue only from the local cache. A resync still covers missed events.
	affected := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		var list api.NektarGatewayList
		if err := mgr.GetClient().List(ctx, &list); err != nil {
			return nil
		}
		var keys []reconcile.Request
		for i := range list.Items {
			g := &list.Items[i]
			if affectedBy(g.Spec.Services, obj) {
				keys = append(keys, reconcile.Request{NamespacedName: client.ObjectKey{Name: g.Name}})
			}
		}
		return keys
	})
	nodeChanges := predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		a, b := e.ObjectOld.(*corev1.Node), e.ObjectNew.(*corev1.Node)
		return a.UID != b.UID || readyNode(a) != readyNode(b) || internalIP(a) != internalIP(b) ||
			a.Spec.Unschedulable != b.Spec.Unschedulable || !reflect.DeepEqual(a.Labels, b.Labels)
	}}
	return ctrl.NewControllerManagedBy(mgr).WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		For(&api.NektarGateway{}, builder.WithPredicates(changes)).
		Watches(&corev1.Node{}, affected, builder.WithPredicates(nodeChanges)).
		Watches(&corev1.Service{}, affected).
		Watches(&discovery.EndpointSlice{}, affected).
		Watches(&api.NektarTunnel{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			ref := obj.(*api.NektarTunnel).Spec.GatewayRef
			return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: ref.Name}}}
		}), builder.WithPredicates(predicate.Funcs{UpdateFunc: tunnelChanged})).Complete(r)
}

// The map handler checks both objects on update. Even a Service outside
// the selected namespaces can claim or release an advertised address.
func affectedBy(intent *api.GatewayServices, obj client.Object) bool {
	switch obj.(type) {
	case *corev1.Service:
		return intent != nil
	case *discovery.EndpointSlice:
		return intent != nil && slices.Contains(intent.Namespaces, obj.GetNamespace())
	default:
		return true
	}
}

// Healthy heartbeats and hook diagnostics need no EC2 inventory.
// The periodic reconcile detects expiry even when the Agent is silent.
func tunnelChanged(e event.UpdateEvent) bool {
	a, b := e.ObjectOld.(*api.NektarTunnel), e.ObjectNew.(*api.NektarTunnel)
	before, after := a.Status, b.Status
	before.LastChecked, after.LastChecked = nil, nil
	before.CiliumIngress, after.CiliumIngress = "", ""
	before.CiliumEgress, after.CiliumEgress = "", ""
	return a.Generation != b.Generation || !reflect.DeepEqual(a.Finalizers, b.Finalizers) ||
		!reflect.DeepEqual(a.DeletionTimestamp, b.DeletionTimestamp) ||
		stale(a) != stale(b) || !reflect.DeepEqual(before, after)
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var g api.NektarGateway
	if err := r.reader.Get(ctx, req.NamespacedName, &g); err != nil {
		if client.IgnoreNotFound(err) == nil {
			forgetMetrics(req.Name)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	deleting := !g.DeletionTimestamp.IsZero()
	if !deleting && controllerutil.AddFinalizer(&g, finalizer) {
		return ctrl.Result{RequeueAfter: time.Second}, r.Update(ctx, &g)
	}
	if !controllerutil.ContainsFinalizer(&g, finalizer) {
		return ctrl.Result{}, nil
	}
	before := *g.Status.DeepCopy()
	g.Status.ObservedGeneration = g.Generation
	g.Status.Assigned, g.Status.Observed = 0, 0
	g.Status.Services = nil
	g.Status.BGP = nil
	g.Status.UnavailableNodes = nil
	err := r.sync(ctx, &g)
	key := string(g.UID)
	if tgwconnect.Rejection(err) == "AWSRateLimited" {
		r.backoff.GC()
		r.backoff.Next(key, time.Now())
		err = errThrottled
	} else if err == nil {
		r.backoff.Reset(key)
	}
	if deleting && err == nil {
		controllerutil.RemoveFinalizer(&g, finalizer)
		return ctrl.Result{}, r.Update(ctx, &g)
	}
	delay := 15 * time.Second
	condition := metav1.Condition{Type: "AssignmentsResolved", ObservedGeneration: g.Generation, Status: metav1.ConditionFalse}
	switch {
	case err == nil:
		condition.Status, condition.Reason, condition.Message = metav1.ConditionTrue, "PeersMatched", "All requested peers are assigned"
	case errors.Is(err, errPending), errors.Is(err, cilium.ErrPending):
		delay = time.Second
		condition.Reason, condition.Message = "Progressing", err.Error()
	case errors.Is(err, cilium.ErrObservation):
		delay = 2 * time.Second
		condition.Status, condition.Reason, condition.Message = metav1.ConditionUnknown, "WaitingForRoutes", err.Error()
	case errors.Is(err, errUncertain):
		condition.Status, condition.Reason, condition.Message = metav1.ConditionUnknown, "CreateUnconfirmed", errUncertain.Error()
	case errors.Is(err, cilium.ErrConflict):
		condition.Reason, condition.Message = "BGPConflict", cilium.ErrConflict.Error()
	case errors.Is(err, tgwconnect.ErrConflict):
		condition.Reason, condition.Message = "OwnershipConflict", tgwconnect.ErrConflict.Error()
	case errors.Is(err, errDisruption):
		condition.Reason, condition.Message = "DisruptionRequired", err.Error()
	case errors.Is(err, allocator.ErrExhausted):
		condition.Reason, condition.Message = "CapacityBlocked", err.Error()
	case errors.Is(err, tgwconnect.ErrRouteTables):
		condition.Reason, condition.Message = "InvalidRouteTables", err.Error()
	case errors.Is(err, errRoutes):
		condition.Reason, condition.Message = "InvalidReturnNetworks", err.Error()
	case errors.Is(err, errDevice):
		condition.Reason, condition.Message = "CiliumDeviceExcluded", err.Error()
	case errors.Is(err, services.ErrSelector):
		condition.Reason, condition.Message = "InvalidServiceSelector", services.ErrSelector.Error()
	case errors.Is(err, errUnavailable):
		condition.Reason, condition.Message = "NodeUnavailable", err.Error()
	case errors.Is(err, errPlacement), errors.Is(err, errTransport):
		condition.Reason, condition.Message = "PlacementBlocked", err.Error()
	case errors.Is(err, errThrottled):
		condition.Reason, condition.Message = "AWSRateLimited", errThrottled.Error()
		delay = r.backoff.Get(key)
	case tgwconnect.Rejection(err) != "":
		condition.Reason = tgwconnect.Rejection(err)
		switch condition.Reason {
		case "AWSAccessDenied":
			condition.Message = "EC2 denied the request. Check Controller permissions"
			delay = time.Minute
		case "CapacityBlocked":
			condition.Message = "EC2 rejected the request due to a Connect quota"
		default:
			condition.Message = "EC2 rejected a parameter. Refreshing inventory"
		}
	default:
		condition.Status, condition.Reason, condition.Message = metav1.ConditionUnknown, "InventoryUnavailable", "Cannot reconcile Connect resources"
		ctrl.LoggerFrom(ctx).Error(err, "Reconciliation blocked")
	}
	meta.SetStatusCondition(&g.Status.Conditions, condition)
	hosts := metav1.Condition{Type: "HostsObserved", ObservedGeneration: g.Generation, Status: metav1.ConditionFalse, Reason: "Pending", Message: "Waiting for current tunnel observations"}
	if err == nil && g.Status.Desired >= 2 && g.Status.Observed == g.Status.Desired {
		hosts.Status, hosts.Reason, hosts.Message = metav1.ConditionTrue, "TunnelsObserved", "Agents observed matching GRE links and routes"
	}
	meta.SetStatusCondition(&g.Status.Conditions, hosts)
	if deleting {
		g.Status.PendingPlacement = nil
		meta.SetStatusCondition(&g.Status.Conditions, metav1.Condition{Type: "ServiceCoverage", ObservedGeneration: g.Generation, Status: metav1.ConditionFalse, Reason: "Draining", Message: "Withdrawing advertisements before removing peers"})
	} else {
		updatePublication(&g, err)
		if err == nil && g.Status.PendingPlacement != nil {
			delay = 2 * time.Second
		}
	}
	// The API omits empty neighbor lists. SessionSource distinguishes
	// a missing observation from a confirmed loss of both sessions.
	if !equality.Semantic.DeepEqual(g.Status, before) {
		if err := r.Status().Update(ctx, &g); err != nil {
			return ctrl.Result{}, err
		}
	}
	observeGateway(&g, condition, before)
	return ctrl.Result{RequeueAfter: delay}, nil
}

func gatewayRef(g *api.NektarGateway) api.GatewayReference {
	return api.GatewayReference{Name: g.Name, UID: g.UID}
}

func tunnelName(l *api.NektarAddressLease) string {
	return fmt.Sprintf("tunnel-%s-%s-%d", l.Spec.GatewayRef.UID, l.Spec.NodeRef.UID, l.Spec.AssignmentGeneration)
}

// A present assignment needs a recent observation, even if its conditions have not changed.
func stale(t *api.NektarTunnel) bool {
	if t.Status.LastChecked == nil {
		return true
	}
	age := time.Since(t.Status.LastChecked.Time)
	return age > 90*time.Second || age < -30*time.Second
}

func current(t *api.NektarTunnel, kind string) bool {
	if kind != "HostStateRemoved" && stale(t) {
		return false
	}
	s := t.Status
	observed := meta.FindStatusCondition(s.Conditions, kind)
	return s.NodeUID == t.Spec.NodeRef.UID && s.AssignmentGeneration == t.Spec.AssignmentGeneration &&
		s.ObservedGeneration == t.Generation && observed != nil && observed.ObservedGeneration == t.Generation && observed.Status == metav1.ConditionTrue
}

func updatePublication(g *api.NektarGateway, err error) {
	c := metav1.Condition{Type: "ServiceCoverage", ObservedGeneration: g.Generation, Status: metav1.ConditionTrue, Reason: "MultiplePaths", Message: "Multiple configured peers per Service. Verify prefixes on the external router"}
	for i := range g.Status.Services {
		s := &g.Status.Services[i]
		switch {
		case s.Eligible == 0 || s.Reason == "PlacementPending":
			continue
		case err != nil:
			s.Reason = "Reconciling"
		case s.ConfiguredPaths == 0:
			s.Reason = "WaitingForBGP"
		case s.ConfiguredPaths == 1:
			s.Reason = "SinglePath"
		default:
			s.Reason = "MultiplePaths"
		}
	}
	switch {
	case err != nil:
		c.Status, c.Reason, c.Message = metav1.ConditionUnknown, "Reconciling", "Waiting for current assignments"
	case len(g.Status.Services) == 0:
		c.Status, c.Reason, c.Message = metav1.ConditionFalse, "NoServices", "No matching Services"
	default:
		worst := g.Status.Services[0]
		for _, s := range g.Status.Services[1:] {
			if s.ConfiguredPaths < worst.ConfiguredPaths {
				worst = s
			}
		}
		if worst.ConfiguredPaths < 2 {
			c.Status, c.Reason = metav1.ConditionFalse, worst.Reason
			c.Message = fmt.Sprintf("Service %s/%s (%s) has %d configured paths", worst.Namespace, worst.Name, worst.AddressType, worst.ConfiguredPaths)
		}
	}
	meta.SetStatusCondition(&g.Status.Conditions, c)
}
