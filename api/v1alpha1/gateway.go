package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Assigned",type=integer,JSONPath=".status.assigned"
// +kubebuilder:printcolumn:name="Observed",type=integer,JSONPath=".status.observed"

// NektarGateway identifies a Transit Gateway and the intended gateway nodes.
type NektarGateway struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              GatewaySpec   `json:"spec"`
	Status            GatewayStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type NektarGatewayList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NektarGateway `json:"items"`
}

type GatewaySpec struct {
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="attachment identity is immutable"
	AWS       GatewayAWS `json:"aws"`
	Placement Placement  `json:"placement"`
	BGP       GatewayBGP `json:"bgp"`
}

type GatewayAWS struct {
	// +kubebuilder:validation:Pattern="^tgw-[0-9a-f]{17}$"
	TransitGatewayID string `json:"transitGatewayID"`
	// +kubebuilder:validation:Pattern="^tgw-attach-[0-9a-f]{17}$"
	TransportAttachmentID string `json:"transportAttachmentID"`
}

type Placement struct {
	// +kubebuilder:default=2
	// +kubebuilder:validation:Minimum=2
	// +kubebuilder:validation:Maximum=4
	Replicas int32 `json:"replicas,omitempty"`
	// +kubebuilder:validation:XValidation:rule="has(self.matchLabels) && size(self.matchLabels) > 0",message="explicit gateway labels are required"
	NodeSelector metav1.LabelSelector `json:"nodeSelector"`
}

// +kubebuilder:validation:Minimum=1
// +kubebuilder:validation:Maximum=4294967294
// +kubebuilder:validation:XValidation:rule="self != 23456 && self != 65535",message="reserved ASN"
type ASN int64

type GatewayBGP struct {
	LocalASN ASN `json:"localASN"`
}

type GatewayStatus struct {
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	Assigned           int32 `json:"assigned"`
	// Observed counts current host observations. It does not imply forwarding.
	Observed int32 `json:"observed"`
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}
