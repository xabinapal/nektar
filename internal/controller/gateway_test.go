package controller

import (
	"testing"

	api "github.com/dvzrio/nektar/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestCurrentObservation(t *testing.T) {
	var tunnel api.NektarTunnel
	tunnel.Generation = 3
	tunnel.Spec.NodeRef.UID = "current"
	tunnel.Spec.AssignmentGeneration = 4
	tunnel.Status = api.TunnelStatus{
		NodeUID: "current", ObservedGeneration: 3, AssignmentGeneration: 4,
		Conditions: []metav1.Condition{{Type: "HostObserved", Status: metav1.ConditionTrue, ObservedGeneration: 3}},
	}
	if !observed(&tunnel) {
		t.Fatal("missing current observation")
	}
	for _, change := range []func(*api.TunnelStatus){
		func(s *api.TunnelStatus) { s.NodeUID = "previous" },
		func(s *api.TunnelStatus) { s.ObservedGeneration-- },
		func(s *api.TunnelStatus) { s.AssignmentGeneration-- },
		func(s *api.TunnelStatus) { s.Conditions[0].ObservedGeneration-- },
		func(s *api.TunnelStatus) { s.Conditions[0].Status = metav1.ConditionFalse },
	} {
		stale := tunnel.DeepCopy()
		change(&stale.Status)
		if observed(stale) {
			t.Fatalf("counted stale status %+v", stale.Status)
		}
	}
}
