// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package v1beta1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// VirtualClusterSpec is the desired state. Administrators of the host and the console write it.
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.team) || (has(self.team) && self.team == oldSelf.team)",message="team cannot change once it is set"
// +kubebuilder:validation:XValidation:rule="(has(self.controlPlane) && has(self.controlPlane.storage)) == (has(oldSelf.controlPlane) && has(oldSelf.controlPlane.storage))",message="controlPlane.storage cannot change after the creation"
// +kubebuilder:validation:XValidation:rule="self.owner.kind == 'User' || has(self.team)",message="an owner of the kind Team or Robot needs team"
// +kubebuilder:validation:XValidation:rule="self.owner.kind != 'Team' || !has(self.team) || self.team == self.owner.name",message="team must be the owner"
type VirtualClusterSpec struct {
	// Owner answers for the cluster.
	Owner Owner `json:"owner"`

	// Team is the team whose quota this cluster counts against. It gives nobody rights by itself. It can be set once and
	// never changes after that. The owner kinds Team and Robot need it.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +optional
	Team string `json:"team,omitempty"`

	// KubernetesVersion is the minor version of the virtual control plane.
	// +kubebuilder:validation:Enum="1.37"
	// +kubebuilder:default="1.37"
	KubernetesVersion string `json:"kubernetesVersion,omitempty"`

	// Budget limits what the developer's Pods and volumes may use on the host.
	Budget Budget `json:"budget"`

	// StorageClasses are the host StorageClasses that the developer may use. Unset means no volumes.
	// +kubebuilder:validation:MaxItems=20
	// +kubebuilder:validation:XValidation:rule="self.filter(c, has(c.default) && c.default).size() <= 1",message="only one class can be the default"
	// +listType=map
	// +listMapKey=name
	// +optional
	StorageClasses []StorageClass `json:"storageClasses,omitempty"`

	// NodeSelector limits the developer's Pods to host nodes with these labels. The virtual cluster shows no other nodes.
	// A change applies to new Pods.
	// +kubebuilder:validation:MaxProperties=16
	// +kubebuilder:validation:XValidation:rule="self.all(k, !format.qualifiedName().validate(k).hasValue())",message="a key must be a label key"
	// +optional
	NodeSelector map[string]LabelValue `json:"nodeSelector,omitempty"`

	// ControlPlane configures the virtual control plane.
	// +optional
	ControlPlane ControlPlane `json:"controlPlane,omitempty"`

	// Isolation configures host-side isolation of the developer's Pods.
	// +kubebuilder:default={podSecurity: "baseline"}
	Isolation Isolation `json:"isolation,omitempty"`

	// Access configures how developers reach the virtual API.
	// +optional
	Access Access `json:"access,omitempty"`

	// DNS configures name resolution inside the virtual cluster.
	// +optional
	DNS DNS `json:"dns,omitempty"`

	// Egress says what the developer's Pods may reach outside the cluster.
	// +kubebuilder:default={internet: true}
	Egress Egress `json:"egress,omitempty"`

	// Routing gives applications an address on a Gateway of the host.
	// +kubebuilder:default={gateway: "None"}
	Routing Routing `json:"routing,omitempty"`

	// Lifetime says when the cluster ends by itself.
	// +optional
	Lifetime Lifetime `json:"lifetime,omitempty"`

	// DeletionPolicy selects what survives deletion of the VirtualCluster.
	// +kubebuilder:default={persistentVolumeClaims: "Retain"}
	DeletionPolicy DeletionPolicy `json:"deletionPolicy,omitempty"`
}

// OwnerKind says what an owner is.
// +kubebuilder:validation:Enum=User;Team;Robot
type OwnerKind string

const (
	// OwnerUser is a person, named as the identity provider names them.
	OwnerUser OwnerKind = "User"
	// OwnerTeam is a whole team.
	OwnerTeam OwnerKind = "Team"
	// OwnerRobot is a named principal of a team that is not a person.
	OwnerRobot OwnerKind = "Robot"
)

// Owner answers for a cluster.
// +kubebuilder:validation:XValidation:rule="self.kind != 'User' || self.name.matches('^[A-Za-z0-9][A-Za-z0-9._%+@-]*$')",message="the name of a user has letters, digits and . _ % + @ - and starts with a letter or digit"
// +kubebuilder:validation:XValidation:rule="self.kind == 'User' || (size(self.name) <= 63 && self.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$'))",message="the name of a team or a robot is a DNS label"
type Owner struct {
	// Kind is User, Team or Robot.
	Kind OwnerKind `json:"kind"`
	// Name of the person, the team or the robot.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// LabelValue is the value of a label.
// +kubebuilder:validation:MaxLength=63
// +kubebuilder:validation:Pattern=`^([A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?)?$`
type LabelValue string

// StorageClass allows one host StorageClass.
type StorageClass struct {
	// Name of the host StorageClass. The virtual cluster has a class of the same name.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Name string `json:"name"`
	// Default makes it the default class of the virtual cluster.
	// +optional
	Default bool `json:"default,omitempty"`
}

// Budget is enforced with a ResourceQuota on the host. ephemeralStorage is left out of JSON when it is zero, so that a Go client gets the
// default.
type Budget struct {
	// CPU limits the sum of both CPU requests and CPU limits.
	// +kubebuilder:validation:XValidation:rule="quantity(string(self)).isGreaterThan(quantity('0'))",message="must be above zero"
	CPU resource.Quantity `json:"cpu"`
	// Memory limits the sum of both memory requests and memory limits.
	// +kubebuilder:validation:XValidation:rule="quantity(string(self)).isGreaterThan(quantity('0'))",message="must be above zero"
	Memory resource.Quantity `json:"memory"`
	// EphemeralStorage limits node disk used by containers and emptyDir volumes.
	// +kubebuilder:default="20Gi"
	// +kubebuilder:validation:XValidation:rule="quantity(string(self)).isGreaterThan(quantity('0'))",message="must be above zero"
	EphemeralStorage resource.Quantity `json:"ephemeralStorage,omitempty,omitzero"`
	// Storage limits the sum of PersistentVolumeClaim requests.
	// +kubebuilder:validation:XValidation:rule="!quantity(string(self)).isLessThan(quantity('0'))",message="must not be negative"
	Storage resource.Quantity `json:"storage"`
	// Pods limits the number of non-terminated Pods.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10000
	Pods int32 `json:"pods"`
}

// ControlPlane configures the virtual control plane.
type ControlPlane struct {
	// Storage configures the volume of the virtual cluster database. It cannot change after the creation.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="controlPlane.storage cannot change after the creation"
	// +optional
	Storage *ControlPlaneStorage `json:"storage,omitempty"`
}

// ControlPlaneStorage configures the database volume.
type ControlPlaneStorage struct {
	// ClassName is the host StorageClass. Unset means the host default.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +optional
	ClassName *string `json:"className,omitempty"`
	// Size of the volume.
	// +kubebuilder:default="5Gi"
	// +kubebuilder:validation:XValidation:rule="quantity(string(self)).isGreaterThan(quantity('0'))",message="must be above zero"
	Size resource.Quantity `json:"size,omitempty,omitzero"`
}

// PodSecurityLevel is a Pod Security Standards level.
// +kubebuilder:validation:Enum=baseline;restricted
type PodSecurityLevel string

// Isolation configures host-side isolation.
type Isolation struct {
	// PodSecurity is the Pod Security Admission level enforced on the host.
	// +kubebuilder:default=baseline
	PodSecurity PodSecurityLevel `json:"podSecurity,omitempty"`
}

// Access configures access to the virtual API.
type Access struct {
	// Hostname is the external name of the virtual API server. Unset means it is reachable only inside the host cluster.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +optional
	Hostname string `json:"hostname,omitempty"`
}

// DNS configures name resolution.
type DNS struct {
	// Upstreams are the addresses of the resolvers for names outside the virtual cluster. Unset means the resolvers of
	// the node.
	// +kubebuilder:validation:MaxItems=3
	// +kubebuilder:validation:items:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="self.all(a, isIP(a))",message="an upstream must be an IP address"
	// +listType=set
	// +optional
	Upstreams []string `json:"upstreams,omitempty"`
}

// Egress opens addresses outside the cluster.
type Egress struct {
	// Internet opens every address outside the private, link-local and similar ranges.
	// +kubebuilder:default=true
	// +optional
	Internet *bool `json:"internet,omitempty"`
	// Allow opens single ranges, private ones included.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Allow []EgressRange `json:"allow,omitempty"`
}

// EgressRange opens one range of addresses.
type EgressRange struct {
	// CIDR is a network address in canonical form.
	// +kubebuilder:validation:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="isCIDR(self) && string(cidr(self).masked()) == self",message="must be a network address in canonical form, for example 198.51.100.0/24"
	// +kubebuilder:validation:XValidation:rule="!isCIDR(self) || ['0.0.0.0/8', '127.0.0.0/8', '169.254.0.0/16', '224.0.0.0/4', '240.0.0.0/4', '::/128', '::1/128', 'fe80::/10', 'ff00::/8'].all(r, !cidr(r).containsCIDR(self) && !cidr(self).containsCIDR(r))",message="unspecified, loopback, link-local, multicast and reserved addresses are never opened"
	CIDR string `json:"cidr"`
	// Ports limits the range to these ports. Empty means every port.
	// +kubebuilder:validation:MaxItems=8
	// +optional
	Ports []EgressPort `json:"ports,omitempty"`
}

// EgressPort is a port or a range of ports.
// +kubebuilder:validation:XValidation:rule="!has(self.endPort) || self.endPort >= self.port",message="endPort must not be below port"
type EgressPort struct {
	// Protocol is TCP or UDP.
	// +kubebuilder:validation:Enum=TCP;UDP
	Protocol corev1.Protocol `json:"protocol"`
	// Port is the port, or the first one of a range.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
	// EndPort is the last port of a range.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	EndPort *int32 `json:"endPort,omitempty"`
}

// Last returns the last port of the range.
func (p EgressPort) Last() int32 {
	if p.EndPort == nil {
		return p.Port
	}
	return *p.EndPort
}

// RoutingGateway selects the Gateway for application addresses.
// +kubebuilder:validation:Enum=None;Shared
type RoutingGateway string

const (
	// RoutingNone gives applications no address.
	RoutingNone RoutingGateway = "None"
	// RoutingShared uses the Gateway that all clusters share.
	RoutingShared RoutingGateway = "Shared"
)

// Routing configures application addresses.
type Routing struct {
	// Gateway is None or Shared.
	// +kubebuilder:default=None
	Gateway RoutingGateway `json:"gateway,omitempty"`
}

// ObservedLifetime is a lifetime and when it was changed.
type ObservedLifetime struct {
	Lifetime `json:",inline"`
	// ChangedAt is when the operator first saw this lifetime on a cluster that was created with another one. The cluster
	// is not deleted in the 24 hours after it.
	// +optional
	ChangedAt *metav1.Time `json:"changedAt,omitempty"`
}

// Period is a time in hours or days, for example 12h or 30d.
// +kubebuilder:validation:MaxLength=7
// +kubebuilder:validation:Pattern=`^[1-9][0-9]{0,5}[hd]$`
type Period string

// Lifetime says when a cluster ends by itself. Without a field set it does not.
// +kubebuilder:validation:XValidation:rule="!has(self.idleTimeout) || !has(self.maxAge) || int(self.idleTimeout.substring(0, size(self.idleTimeout) - 1)) * (self.idleTimeout.endsWith('d') ? 24 : 1) <= int(self.maxAge.substring(0, size(self.maxAge) - 1)) * (self.maxAge.endsWith('d') ? 24 : 1)",message="idleTimeout must not be above maxAge"
type Lifetime struct {
	// IdleTimeout ends the cluster after this time without activity and a notice period.
	// +optional
	IdleTimeout Period `json:"idleTimeout,omitempty"`
	// MaxAge ends the cluster at this age.
	// +optional
	MaxAge Period `json:"maxAge,omitempty"`
}

// RetentionPolicy selects whether volumes are kept.
// +kubebuilder:validation:Enum=Retain;Delete
type RetentionPolicy string

const (
	// Retain keeps the PersistentVolumeClaims and their namespace.
	Retain RetentionPolicy = "Retain"
	// Delete removes everything.
	Delete RetentionPolicy = "Delete"
)

// DeletionPolicy selects what survives deletion.
type DeletionPolicy struct {
	// PersistentVolumeClaims applies to the developer's volumes and to the database volume.
	// +kubebuilder:default=Retain
	PersistentVolumeClaims RetentionPolicy `json:"persistentVolumeClaims,omitempty"`
}

// Phase is a summary for display. Use conditions in automation.
type Phase string

// Phases.
const (
	PhaseProvisioning Phase = "Provisioning"
	PhaseReady        Phase = "Ready"
	PhaseBlocked      Phase = "Blocked"
	PhaseDeleting     Phase = "Deleting"
)

// Condition types.
const (
	ConditionReady             = "Ready"
	ConditionControlPlaneReady = "ControlPlaneReady"
	ConditionQuotaApplied      = "QuotaApplied"
	// ConditionNamespaceConflict is true while a namespace of the cluster exists already and belongs to something else, for
	// example with the retained volumes of a deleted cluster.
	ConditionNamespaceConflict = "NamespaceConflict"
	ConditionExpiring          = "Expiring"
	// ConditionSyncPaused is true while the syncer creates and deletes nothing on the host, because the virtual database is
	// not the one that it knows.
	ConditionSyncPaused = "SyncPaused"
	// ConditionHostObjectsHeld is true while the host has objects that the virtual cluster does not know.
	ConditionHostObjectsHeld = "HostObjectsHeld"
	// ConditionEgressApplied is true when spec.egress is in force for every Pod of the cluster.
	ConditionEgressApplied = "EgressApplied"
	// ConditionControlPlaneCurrent is false while the control plane waits for an update or is in one.
	ConditionControlPlaneCurrent = "ControlPlaneCurrent"
	// ConditionRoutingReady is true while applications can get addresses.
	ConditionRoutingReady = "RoutingReady"
)

// ExpiryReason says which rule ends a cluster.
// +kubebuilder:validation:Enum=MaxAge;Idle
type ExpiryReason string

const (
	// ExpiryMaxAge is the end at a fixed age.
	ExpiryMaxAge ExpiryReason = "MaxAge"
	// ExpiryIdle is the end after a time without activity.
	ExpiryIdle ExpiryReason = "Idle"
)

// RoutingStatus lists the addresses of applications.
type RoutingStatus struct {
	// Hostnames of accepted routes, at most 20 of them.
	// +kubebuilder:validation:MaxItems=20
	// +kubebuilder:validation:items:MaxLength=253
	// +optional
	Hostnames []string `json:"hostnames,omitempty"`
	// Count of all host names of accepted routes.
	// +optional
	Count int32 `json:"count,omitempty"`
}

// RefusedField is a field of the virtual cluster that the host does not take.
type RefusedField struct {
	// Kind of the objects.
	// +kubebuilder:validation:MaxLength=63
	Kind string `json:"kind"`
	// Field is the path, with [*] in place of an index.
	// +kubebuilder:validation:MaxLength=253
	Field string `json:"field"`
	// Count of the objects.
	Count int32 `json:"count"`
}

// VirtualClusterStatus is the observed state.
type VirtualClusterStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	Phase Phase `json:"phase,omitempty"`
	// Endpoint is the URL of the virtual API server.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`
	// CertificateAuthority is the certificate, as PEM, that signs the virtual API server. A kubeconfig needs it.
	// +optional
	CertificateAuthority []byte `json:"certificateAuthority,omitempty"`
	// KubeconfigSecret names the host Secret with the administrator kubeconfig, under the key kubeconfig.
	// +optional
	KubeconfigSecret *corev1.SecretReference `json:"kubeconfigSecret,omitempty"`
	// Used is the budget in use, copied from the host ResourceQuota.
	// +optional
	Used corev1.ResourceList `json:"used,omitempty"`
	// ExpiresAt is when the lifetime of the cluster is over. An idle cluster is deleted later when its notice period is
	// not over by then.
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`
	// ExpiryReason says which rule sets expiresAt.
	// +optional
	ExpiryReason ExpiryReason `json:"expiryReason,omitempty"`
	// LastActivity is when somebody last used the cluster.
	// +optional
	LastActivity *metav1.Time `json:"lastActivity,omitempty"`
	// IdleNoticeSince is when the notice period before a deletion for idleness began.
	// +optional
	IdleNoticeSince *metav1.Time `json:"idleNoticeSince,omitempty"`
	// Lifetime is the lifetime that the operator has seen last.
	// +optional
	Lifetime *ObservedLifetime `json:"lifetime,omitempty"`
	// Routing lists the addresses of applications.
	// +optional
	Routing *RoutingStatus `json:"routing,omitempty"`
	// Refused lists the fields that the host refuses now.
	// +kubebuilder:validation:MaxItems=20
	// +optional
	Refused []RefusedField `json:"refused,omitempty"`
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// VirtualCluster is a Kubernetes cluster for one developer inside the host cluster.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:metadata:annotations="helm.sh/resource-policy=keep"
// +kubebuilder:resource:scope=Cluster,shortName=vc
// +kubebuilder:printcolumn:name="Owner",type=string,JSONPath=`.spec.owner.name`
// +kubebuilder:printcolumn:name="Team",type=string,JSONPath=`.spec.team`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="CPU",type=string,JSONPath=`.spec.budget.cpu`
// +kubebuilder:printcolumn:name="Memory",type=string,JSONPath=`.spec.budget.memory`
// +kubebuilder:printcolumn:name="Expires",type=string,JSONPath=`.status.expiresAt`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:printcolumn:name="Current",type=string,JSONPath=`.status.conditions[?(@.type=="ControlPlaneCurrent")].status`,priority=1
// +kubebuilder:printcolumn:name="Paused",type=string,JSONPath=`.status.conditions[?(@.type=="SyncPaused")].status`,priority=1
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 40",message="name must have at most 40 characters"
// +kubebuilder:validation:XValidation:rule="!self.metadata.name.contains('.')",message="name must not contain dots"
// +kubebuilder:validation:XValidation:rule="!self.metadata.name.contains('--')",message="name must not contain two hyphens in a row"
// +kubebuilder:validation:XValidation:rule="!self.metadata.name.endsWith('-system')",message="name must not end with -system"
type VirtualCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   VirtualClusterSpec   `json:"spec"`
	Status VirtualClusterStatus `json:"status,omitempty"`
}

// VirtualClusterList is a list of VirtualCluster.
// +kubebuilder:object:root=true
type VirtualClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VirtualCluster `json:"items"`
}
