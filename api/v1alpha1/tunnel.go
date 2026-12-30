package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:selectablefield:JSONPath=".spec.nodeRef.name"
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=".spec.nodeRef.name"
// +kubebuilder:printcolumn:name="Peer",type=string,JSONPath=".spec.aws.connectPeerID"

// NektarTunnel is an internal assignment. Only the Controller writes its spec.
type NektarTunnel struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              TunnelSpec   `json:"spec"`
	Status            TunnelStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type NektarTunnelList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NektarTunnel `json:"items"`
}

type TunnelSpec struct {
	// +kubebuilder:validation:Enum=Present;Absent
	// +kubebuilder:default=Present
	DesiredState string       `json:"desiredState,omitempty"`
	ReturnCIDRs  IPv4Networks `json:"returnCIDRs"`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="gateway reference is immutable"
	GatewayRef GatewayReference `json:"gatewayRef"`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="node reference is immutable"
	NodeRef NodeReference `json:"nodeRef"`
	// +kubebuilder:validation:Minimum=1
	AssignmentGeneration int64     `json:"assignmentGeneration"`
	AWS                  TunnelAWS `json:"aws"`
	GRE                  TunnelGRE `json:"gre"`
	BGP                  TunnelBGP `json:"bgp"`
}

type GatewayReference struct {
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MinLength=1
	UID types.UID `json:"uid"`
}

type NodeReference struct {
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MinLength=1
	UID types.UID `json:"uid"`
}

type TunnelAWS struct {
	// +kubebuilder:validation:Pattern="^tgw-attach-[0-9a-f]{17}$"
	ConnectAttachmentID string `json:"connectAttachmentID"`
	// +kubebuilder:validation:Pattern="^tgw-connect-peer-[0-9a-f]{17}$"
	ConnectPeerID string `json:"connectPeerID"`
	// +kubebuilder:validation:Format=ipv4
	ApplianceOuterAddress string `json:"applianceOuterAddress"`
	// +kubebuilder:validation:Format=ipv4
	TransitGatewayOuterAddress string `json:"transitGatewayOuterAddress"`
}

type TunnelGRE struct {
	// +kubebuilder:validation:Pattern="^169[.]254[.][0-9]{1,3}[.][0-9]{1,3}/29$"
	InsideCIDR string `json:"insideCIDR"`
	// +kubebuilder:validation:Format=ipv4
	LocalAddress string `json:"localAddress"`
	// +kubebuilder:validation:MinItems=2
	// +kubebuilder:validation:MaxItems=2
	// +kubebuilder:validation:items:Format=ipv4
	// +kubebuilder:validation:XValidation:rule="self[0] != self[1]",message="neighbors must be distinct"
	RemoteAddresses []string `json:"remoteAddresses"`
}

type TunnelBGP struct {
	LocalASN  ASN `json:"localASN"`
	RemoteASN ASN `json:"remoteASN"`
}

type TunnelStatus struct {
	// LastChecked records the latest Agent check of a present assignment.
	LastChecked          *metav1.Time `json:"lastChecked,omitempty"`
	ObservedGeneration   int64        `json:"observedGeneration,omitempty"`
	AssignmentGeneration int64        `json:"assignmentGeneration,omitempty"`
	NodeUID              types.UID    `json:"nodeUID,omitempty"`
	Interface            string       `json:"interface,omitempty"`
	MTU                  int32        `json:"mtu,omitempty"`
	Routes               []string     `json:"routes,omitempty"`
	// RPFilter reports the effective IPv4 reverse-path filter on the GRE device.
	RPFilter string `json:"rpFilter,omitempty"`
	// CiliumIngress reports a TCFilter or TCXPin when visible on ingress.
	CiliumIngress string `json:"ciliumIngress,omitempty"`
	// CiliumEgress reports a TCFilter or TCXPin when visible on egress.
	CiliumEgress string `json:"ciliumEgress,omitempty"`
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}
