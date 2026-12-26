// Package v1alpha1 defines Nektar's gateway intent and node assignments.
// +kubebuilder:object:generate=true
// +groupName=nektar.dvzr.io
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var GroupVersion = schema.GroupVersion{Group: "nektar.dvzr.io", Version: "v1alpha1"}

func AddToScheme(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &NektarGateway{}, &NektarGatewayList{}, &NektarTunnel{}, &NektarTunnelList{}, &NektarAddressLease{}, &NektarAddressLeaseList{})
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}
