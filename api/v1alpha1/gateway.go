package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Desired",type=integer,JSONPath=".status.desired"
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
	// Services selects IPv4 addresses to advertise. Omit it to publish no routes.
	Services *GatewayServices `json:"services,omitempty"`
	// ReturnCIDRs lists external client networks routed over each assigned tunnel.
	// +kubebuilder:validation:XValidation:rule="self.all(a, self.filter(b, cidr(a).containsCIDR(cidr(b))).size() == 1)",message="return networks must be disjoint"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="return networks are immutable"
	ReturnCIDRs ReturnCIDRs `json:"returnCIDRs"`
}

// +kubebuilder:validation:MinItems=1
// +kubebuilder:validation:MaxItems=16
// +kubebuilder:validation:items:MaxLength=18
// +kubebuilder:validation:XValidation:rule="self.all(c, isCIDR(c) && cidr(c).ip().family() == 4 && cidr(c).prefixLength() > 0 && cidr(c) == cidr(c).masked())",message="only explicit aligned IPv4 networks are allowed"
type ReturnCIDRs []string

type GatewayAWS struct {
	TransitGatewayConnect TransitGatewayConnect `json:"transitGatewayConnect"`
}

type TransitGatewayConnect struct {
	// InsidePool optionally restricts peer allocation to a dedicated range.
	// +kubebuilder:default="169.254.0.0/16"
	// +kubebuilder:validation:MaxLength=18
	// +kubebuilder:validation:XValidation:rule="isCIDR(self) && cidr('169.254.0.0/16').containsCIDR(cidr(self)) && cidr(self).prefixLength() <= 28 && cidr(self) == cidr(self).masked()",message="use an aligned IPv4 link-local pool with at least two /29s"
	InsidePool string `json:"insidePool,omitempty"`
	// +kubebuilder:validation:Pattern="^tgw-[0-9a-f]{17}$"
	TransitGatewayID string `json:"transitGatewayID"`
	// +kubebuilder:validation:Pattern="^tgw-attach-[0-9a-f]{17}$"
	TransportAttachmentID string `json:"transportAttachmentID"`
	// RouteTables applies to each managed Connect attachment. Omit to observe AWS defaults.
	RouteTables *RouteTables `json:"routeTables,omitempty"`
}

type RouteTables struct {
	// +kubebuilder:validation:Pattern="^tgw-rtb-[0-9a-f]{17}$"
	Association string `json:"association"`
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:Pattern="^tgw-rtb-[0-9a-f]{17}$"
	Propagation []string `json:"propagation"`
}

// +kubebuilder:validation:XValidation:rule="self.mode != 'All' || !has(self.replicas)",message="omit replicas when selecting all gateway nodes"
type Placement struct {
	// +kubebuilder:default=Fixed
	// +kubebuilder:validation:Enum=Fixed;All
	Mode string `json:"mode,omitempty"`
	// Fixed selects three nodes by default, leaving one spare Connect peer slot.
	// +kubebuilder:validation:Minimum=2
	Replicas int32 `json:"replicas,omitempty"`
	// +kubebuilder:validation:XValidation:rule="(has(self.matchLabels) && size(self.matchLabels) > 0) || (has(self.matchExpressions) && size(self.matchExpressions) > 0)",message="an explicit gateway selector is required"
	NodeSelector metav1.LabelSelector `json:"nodeSelector"`
}

// +kubebuilder:validation:Minimum=1
// +kubebuilder:validation:Maximum=4294967294
// +kubebuilder:validation:XValidation:rule="self != 23456 && self != 65535",message="reserved ASN"
type ASN int64

type GatewayBGP struct {
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="local ASN is immutable"
	LocalASN ASN `json:"localASN"`
}

// AttachmentStatus records a unique ownership tag before each EC2 create.
// An empty ID means the outcome still requires confirmation.
type AttachmentStatus struct {
	Token string `json:"token"`
	ID    string `json:"id,omitempty"`
	// Retiring records removal of an observed attachment before issuing the delete.
	Retiring bool `json:"retiring,omitempty"`
	// Observed routing on this attachment, including AWS-managed defaults.
	Association string   `json:"association,omitempty"`
	Propagation []string `json:"propagation,omitempty"`
}

type GatewayServices struct {
	// Namespaces authorizes Services in exactly these namespaces.
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:MaxLength=63
	// +kubebuilder:validation:items:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"
	Namespaces []string `json:"namespaces"`
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:Enum=ClusterIP;LoadBalancerIP
	Addresses []string `json:"addresses"`
	// +kubebuilder:validation:XValidation:rule="!has(self.matchLabels) || !('io.kubernetes.service.name' in self.matchLabels || 'io.kubernetes.service.namespace' in self.matchLabels)",message="Service name and namespace labels are reserved"
	// +kubebuilder:validation:XValidation:rule="!has(self.matchExpressions) || self.matchExpressions.all(e, !(e.key in ['io.kubernetes.service.name','io.kubernetes.service.namespace']))",message="Service name and namespace expressions are reserved"
	// +kubebuilder:validation:XValidation:rule="has(self.matchLabels) && size(self.matchLabels) > 0",message="provide at least one Service match label"
	// +kubebuilder:validation:XValidation:rule="!has(self.matchExpressions) || self.matchExpressions.all(e, e.operator in ['In','NotIn'] ? has(e.values) && size(e.values) > 0 : e.operator in ['Exists','DoesNotExist'] && (!has(e.values) || size(e.values) == 0))",message="use In or NotIn with values, or Exists or DoesNotExist without values"
	Selector metav1.LabelSelector `json:"selector"`
}

type ServiceStatus struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	// +kubebuilder:validation:Enum=ClusterIP;LoadBalancerIP
	AddressType string   `json:"addressType"`
	Policy      string   `json:"policy"`
	IPv4        []string `json:"ipv4,omitempty"`
	// Eligible counts distinct selected nodes with usable endpoints.
	Eligible int32 `json:"eligible"`
	// ConfiguredPaths counts eligible peers with a live session and an active
	// selector. Only an external observer can confirm VIP membership.
	ConfiguredPaths int32  `json:"configuredPaths"`
	Reason          string `json:"reason"`
}

type PendingPlacement struct {
	Nodes []string    `json:"nodes"`
	Since metav1.Time `json:"since"`
}

type BGPStatus struct {
	Node string `json:"node"`
	// Each neighbor has an independent session on the same path.
	Established   []string `json:"established,omitempty"`
	ExpectedIPv4  int32    `json:"expectedIPv4"`
	RoutesMatched bool     `json:"routesMatched"`
}

type GatewayStatus struct {
	// UnavailableNodes retain their reservations independently of live capacity.
	UnavailableNodes []string `json:"unavailableNodes,omitempty"`
	// +listType=map
	// +listMapKey=node
	BGP              []BGPStatus       `json:"bgp,omitempty"`
	PendingPlacement *PendingPlacement `json:"pendingPlacement,omitempty"`
	// +listType=map
	// +listMapKey=namespace
	// +listMapKey=name
	// +listMapKey=addressType
	Services                 []ServiceStatus    `json:"services,omitempty"`
	Attachments              []AttachmentStatus `json:"attachments,omitempty"`
	Desired                  int32              `json:"desired"`
	LastAssignmentGeneration int64              `json:"lastAssignmentGeneration,omitempty"`
	ObservedGeneration       int64              `json:"observedGeneration,omitempty"`
	Assigned                 int32              `json:"assigned"`
	// Observed counts current host observations. It does not imply forwarding.
	Observed int32 `json:"observed"`
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}
