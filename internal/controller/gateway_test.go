package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/smithy-go"
	"k8s.io/apimachinery/pkg/types"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/dvzrio/nektar/internal/awsclient"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestTunnelHeartbeat(t *testing.T) {
	old, now := metav1.NewTime(time.Now().Add(-30*time.Second)), metav1.Now()
	a, b := new(api.NektarTunnel), new(api.NektarTunnel)
	a.Status.LastChecked, b.Status.LastChecked = &old, &now
	e := event.UpdateEvent{ObjectOld: a, ObjectNew: b}
	if tunnelChanged(e) || a.Status.LastChecked == nil || b.Status.LastChecked == nil {
		t.Fatal("healthy heartbeat should not enqueue a Gateway or modify cached status")
	}
	old = metav1.NewTime(time.Now().Add(-2 * time.Minute))
	if !tunnelChanged(e) {
		t.Fatal("missed recovery from a stale observation")
	}
	old = now
	b.Status.Interface = "nkt1"
	if !tunnelChanged(e) {
		t.Fatal("missed changed host observation")
	}
}

func TestCurrentObservation(t *testing.T) {
	var tunnel api.NektarTunnel
	tunnel.Generation = 3
	tunnel.Spec.NodeRef.UID = "current"
	tunnel.Spec.AssignmentGeneration = 4
	tunnel.Status = api.TunnelStatus{
		NodeUID: "current", ObservedGeneration: 3, AssignmentGeneration: 4,
		Conditions: []metav1.Condition{{Type: "HostObserved", Status: metav1.ConditionTrue, ObservedGeneration: 3}},
	}
	if !current(&tunnel, "HostObserved") {
		t.Fatal("missing current observation")
	}
	for _, change := range []func(*api.TunnelStatus){
		func(s *api.TunnelStatus) {
			old := metav1.NewTime(time.Now().Add(-2 * time.Minute))
			s.LastChecked = &old
		},
		func(s *api.TunnelStatus) { s.NodeUID = "previous" },
		func(s *api.TunnelStatus) { s.ObservedGeneration-- },
		func(s *api.TunnelStatus) { s.AssignmentGeneration-- },
		func(s *api.TunnelStatus) { s.Conditions[0].ObservedGeneration-- },
		func(s *api.TunnelStatus) { s.Conditions[0].Status = metav1.ConditionFalse },
	} {
		stale := tunnel.DeepCopy()
		change(&stale.Status)
		if current(stale, "HostObserved") {
			t.Fatalf("counted stale status %+v", stale.Status)
		}
	}
	if current(&tunnel, "HostStateRemoved") {
		t.Fatal("observation is not a removal acknowledgement")
	}
	tunnel.Status.Conditions[0].Type = "HostStateRemoved"
	if !current(&tunnel, "HostStateRemoved") {
		t.Fatal("missing removal acknowledgement")
	}
	tunnel.Spec.AssignmentGeneration++
	if current(&tunnel, "HostStateRemoved") {
		t.Fatal("accepted removal of a previous assignment")
	}
}

type failedCheckpoint struct{ client.Client }
type failedStatus struct{ client.SubResourceWriter }

func (failedCheckpoint) Status() client.SubResourceWriter { return failedStatus{} }
func (failedStatus) Update(context.Context, client.Object, ...client.SubResourceUpdateOption) error {
	return context.DeadlineExceeded
}

func TestAttachmentCheckpoints(t *testing.T) {
	r := reconciler{Client: failedCheckpoint{}}
	g := &api.NektarGateway{}
	ctx := t.Context()
	if err := r.addAttachment(ctx, g); !errors.Is(err, context.DeadlineExceeded) || len(g.Status.Attachments) != 0 {
		t.Fatalf("failed checkpoint leaked an unsent create: %+v, %v", g.Status, err)
	}
	g.Status.Attachments = []api.AttachmentStatus{{Token: "token", ID: "created"}}
	inv := &awsclient.Inventory{}
	if err := r.removeAttachment(ctx, g, inv, nil, 0); !errors.Is(err, errUncertain) || len(g.Status.Attachments) != 1 {
		t.Fatal("forgot an initially invisible create")
	}
	found := map[string]*ec2types.TransitGatewayConnect{"token": {State: "available"}}
	if err := r.removeAttachment(ctx, g, inv, found, 0); !errors.Is(err, errPending) || !g.Status.Attachments[0].Retiring {
		t.Fatal("did not checkpoint retirement before deletion")
	}
}

type nodeReader struct {
	client.Reader
	node corev1.Node
	err  error
}

func (n nodeReader) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	*obj.(*corev1.Node) = n.node
	return n.err
}
func TestAbandonmentRequiresIndependentNodeIdentity(t *testing.T) {
	l := &api.NektarAddressLease{}
	l.UID = "current"
	l.Spec.NodeRef = api.NodeReference{Name: "node", UID: "original"}
	l.Annotations = map[string]string{"nektar.dvzr.io/abandon-node": "previous"}
	r := reconciler{}
	if lost, err := r.lostNode(t.Context(), l); lost || err != nil {
		t.Fatal("inherited approval")
	}
	l.Annotations["nektar.dvzr.io/abandon-node"] = "current"
	for _, tc := range []struct {
		reader nodeReader
		want   bool
	}{
		{nodeReader{node: corev1.Node{ObjectMeta: metav1.ObjectMeta{UID: "original"}}}, false},
		{nodeReader{err: context.DeadlineExceeded}, false},
		{nodeReader{node: corev1.Node{ObjectMeta: metav1.ObjectMeta{UID: "replacement"}}}, true},
		{nodeReader{err: apierrors.NewNotFound(corev1.Resource("nodes"), "node")}, true},
	} {
		r.reader = tc.reader
		if got, err := r.lostNode(t.Context(), l); got != tc.want || (errors.Is(tc.reader.err, context.DeadlineExceeded) && err == nil) {
			t.Fatalf("unexpected abandonment %v, %v", got, err)
		}
	}
}

func TestRejectionAndDisruption(t *testing.T) {
	for code, reason := range map[string]string{
		"UnauthorizedOperation":                  "AWSAccessDenied",
		"RequestLimitExceeded":                   "AWSRateLimited",
		"TransitGatewayConnectPeerLimitExceeded": "CapacityBlocked",
		"TransitGatewayAttachmentLimitExceeded":  "CapacityBlocked",
		"InternalError":                          "",
	} {
		err := &smithy.GenericAPIError{Code: code}
		if awsclient.Rejection(err) != reason || awsclient.Rejected(err) != (reason != "") {
			t.Fatal(code)
		}
	}
	_, nodes := cluster()
	chosen := []*corev1.Node{&nodes[0], &nodes[2]}
	owned := map[types.UID]*api.NektarAddressLease{}
	for _, n := range nodes[:2] {
		owned[n.UID] = &api.NektarAddressLease{ObjectMeta: metav1.ObjectMeta{UID: n.UID, Annotations: map[string]string{"nektar.dvzr.io/allow-disruption": string(nodes[0].UID)}}}
	}
	candidate := disruptiveCandidate(chosen, owned, "")
	if candidate != owned[nodes[1].UID] || approved(candidate, "allow-disruption") {
		t.Fatal("unsafe approval")
	}
	candidate.Annotations["nektar.dvzr.io/allow-disruption"] = string(candidate.UID)
	if !approved(candidate, "allow-disruption") {
		t.Fatal("missing exact approval")
	}
	candidate.Spec.ConnectAttachmentID = "a"
	if disruptiveCandidate(chosen, owned, "a") != nil {
		t.Fatal("unbound lease cannot free a peer slot")
	}
	candidate.Status.ConnectPeerID = "peer"
	if disruptiveCandidate(chosen, owned, "a") != candidate || disruptiveCandidate(chosen, owned, "b") != nil {
		t.Fatal("wrong attachment for peer rejection")
	}
	delete(owned, candidate.UID)
	if disruptiveCandidate(chosen, owned, "") != nil {
		t.Fatal("would sacrifice a selected peer")
	}
}
