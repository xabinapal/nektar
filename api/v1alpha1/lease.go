package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="CIDR",type=string,JSONPath=".spec.insideCIDR"
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=".spec.nodeRef.name"
// +kubebuilder:printcolumn:name="Peer",type=string,JSONPath=".status.connectPeerID"

// NektarAddressLease reserves a /29 before EC2 can create a peer.
// The Controller retains it until EC2 confirms the peer is gone.
type NektarAddressLease struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="reservation identity is immutable"
	Spec   AddressLeaseSpec   `json:"spec"`
	Status AddressLeaseStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type NektarAddressLeaseList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NektarAddressLease `json:"items"`
}

type AddressLeaseSpec struct {
	// Scope identifies the AWS account, region and transit gateway.
	// +kubebuilder:validation:MinLength=1
	Scope string `json:"scope"`
	// +kubebuilder:validation:Pattern="^vpc-([0-9a-f]{8}|[0-9a-f]{17})$"
	VPCID string `json:"vpcID"`
	// Reserve the client and underlay networks before any peer is created.
	ReturnCIDRs         IPv4Networks     `json:"returnCIDRs"`
	TransitGatewayCIDRs IPv4Networks     `json:"transitGatewayCIDRs"`
	GatewayRef          GatewayReference `json:"gatewayRef"`
	NodeRef             NodeReference    `json:"nodeRef"`
	// +kubebuilder:validation:Minimum=1
	AssignmentGeneration int64  `json:"assignmentGeneration"`
	ConnectAttachmentID  string `json:"connectAttachmentID"`
	// +kubebuilder:validation:Format=ipv4
	ApplianceOuterAddress string `json:"applianceOuterAddress"`
	LocalASN              ASN    `json:"localASN"`
	// +kubebuilder:validation:Pattern="^169[.]254[.][0-9]{1,3}[.][0-9]{1,3}/29$"
	InsideCIDR string `json:"insideCIDR"`
}

type AddressLeaseStatus struct {
	// UnavailableSince starts the replacement grace period, never a deletion deadline.
	UnavailableSince *metav1.Time `json:"unavailableSince,omitempty"`
	// Published requires a live withdrawal observation before BGP teardown.
	Published bool `json:"published,omitempty"`
	// Once retirement starts it must finish, even if placement changes again.
	Draining                   bool   `json:"draining,omitempty"`
	Creating                   bool   `json:"creating,omitempty"`
	ConnectPeerID              string `json:"connectPeerID,omitempty"`
	TransitGatewayOuterAddress string `json:"transitGatewayOuterAddress,omitempty"`
}
