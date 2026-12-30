// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// VirtualClusterSpec is the desired state, written only by the administrator.
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.team) || (has(self.team) && self.team == oldSelf.team)",message="team cannot change once it is set"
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

	// TTL is the lifetime counted from creation, in hours or days, for example 90d. Unset means no expiry.
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]{0,5}[hd]$`
	// +optional
	TTL string `json:"ttl,omitempty"`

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

// Budget is enforced with a ResourceQuota on the host.
type Budget struct {
	// CPU limits the sum of both CPU requests and CPU limits.
	CPU resource.Quantity `json:"cpu"`
	// Memory limits the sum of both memory requests and memory limits.
	Memory resource.Quantity `json:"memory"`
	// EphemeralStorage limits node disk used by containers and emptyDir volumes.
	// +kubebuilder:default="20Gi"
	EphemeralStorage resource.Quantity `json:"ephemeralStorage,omitempty"`
	// Storage limits the sum of PersistentVolumeClaim requests.
	Storage resource.Quantity `json:"storage"`
	// Pods limits the number of non-terminated Pods.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10000
	Pods int32 `json:"pods"`
}

// ControlPlane configures the virtual control plane.
type ControlPlane struct {
	// Storage configures the volume of the virtual cluster database.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="controlPlane.storage is immutable"
	// +optional
	Storage *ControlPlaneStorage `json:"storage,omitempty"`
}

// ControlPlaneStorage configures the database volume.
type ControlPlaneStorage struct {
	// ClassName is the host StorageClass. Unset means the host default.
	// +optional
	ClassName *string `json:"className,omitempty"`
	// Size of the volume.
	// +kubebuilder:default="5Gi"
	Size resource.Quantity `json:"size,omitempty"`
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
	ConditionNamespaceRetained = "NamespaceRetained"
	ConditionExpiring          = "Expiring"
	// ConditionDeletionPaused is true while the syncer does not write to the host, because the virtual database is not
	// the one that it knows.
	ConditionDeletionPaused = "DeletionPaused"
	// ConditionHostObjectsHeld is true while the host has objects that the virtual cluster does not know.
	ConditionHostObjectsHeld = "HostObjectsHeld"
)

// VirtualClusterStatus is the observed state.
type VirtualClusterStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	Phase Phase `json:"phase,omitempty"`
	// Endpoint is the URL of the virtual API server.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`
	// KubeconfigSecret names the host Secret with the developer kubeconfig, under the key kubeconfig.
	// +optional
	KubeconfigSecret *corev1.SecretReference `json:"kubeconfigSecret,omitempty"`
	// Used is the budget in use, copied from the host ResourceQuota.
	// +optional
	Used corev1.ResourceList `json:"used,omitempty"`
	// ExpiresAt is when the cluster will be deleted because of its TTL.
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`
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
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="CPU",type=string,JSONPath=`.spec.budget.cpu`
// +kubebuilder:printcolumn:name="Memory",type=string,JSONPath=`.spec.budget.memory`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 40",message="name must have at most 40 characters"
// +kubebuilder:validation:XValidation:rule="!self.metadata.name.contains('.')",message="name must not contain dots"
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
