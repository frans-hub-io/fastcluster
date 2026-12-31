// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

// Package names holds the names and labels shared by all components.
package names

import "fmt"

const (
	// Prefix is the prefix of every label, annotation and finalizer.
	Prefix = "fastcluster.franshub.io/"

	// LabelCluster holds the VirtualCluster name.
	LabelCluster = Prefix + "cluster"
	// LabelClusterUID holds the VirtualCluster UID and decides ownership.
	LabelClusterUID = Prefix + "cluster-uid"
	// LabelComponent holds the control plane component name.
	LabelComponent = Prefix + "component"
	// LabelWorkload marks the namespaces that the host admission policies guard.
	LabelWorkload = Prefix + "workload"
	// LabelSystem marks the namespaces from which the Gateway for API addresses accepts routes.
	LabelSystem = Prefix + "system"
	// LabelRetained marks a namespace kept for its volumes.
	LabelRetained = Prefix + "retained"
	// AnnotationOwner records the owner, as kind/name, on a retained namespace.
	AnnotationOwner = Prefix + "owner"
	// AnnotationSyncerRevoked is on the workload namespace of a deleted cluster and says when its syncer lost its rights there.
	AnnotationSyncerRevoked = Prefix + "syncer-revoked"
	// AnnotationLastActivity is when somebody last used a VirtualCluster. The console or an administrator writes it.
	AnnotationLastActivity = Prefix + "last-activity"
	// AnnotationRouteDomain and AnnotationRouteParent, as <namespace>/<name>/<listener>, are on the namespace of a cluster with
	// application addresses. The host admission policy compares routes with them.
	AnnotationRouteDomain = Prefix + "route-domain"
	AnnotationRouteParent = Prefix + "route-parent"
	// AnnotationRoutePods is next to them and names the Pods of the Gateway. The host admission policy for NetworkPolicies
	// compares sources with it.
	AnnotationRoutePods = Prefix + "route-pods"
	// AnnotationSpecHash records the hash of the desired object.
	AnnotationSpecHash = Prefix + "spec-hash"
	// AnnotationPKIHash rolls Pods when their certificates change.
	AnnotationPKIHash = Prefix + "pki-hash"
	// AnnotationRevision is on the API server and records the hash of the Pod templates of the whole control plane.
	AnnotationRevision = Prefix + "revision"
	// AnnotationInputs is next to it and tells a change of the cluster from a change of the operator.
	AnnotationInputs = Prefix + "inputs"
	// AnnotationEgress lists on the workload namespace what the developer's Pods may reach outside the cluster. The host
	// admission policy for NetworkPolicies reads it.
	AnnotationEgress = Prefix + "egress"
	// AnnotationReleasePlace on a VirtualCluster, with the value true, frees the place that the cluster holds while it is
	// stalled after an update. An administrator writes it.
	AnnotationReleasePlace = Prefix + "release-update-place"
	// Finalizer blocks removal of a VirtualCluster until the host is clean.
	Finalizer = Prefix + "cleanup"

	// HostFinalizer keeps a virtual object until its host object is gone.
	HostFinalizer = Prefix + "host"

	// ComponentAPIServer is the virtual API server with its database.
	ComponentAPIServer = "apiserver"
	// ComponentControllerManager is the virtual controller manager.
	ComponentControllerManager = "controller-manager"
	// ComponentSyncer copies Pods to the host and their status back. Its ServiceAccount, Lease, Secret and bindings
	// have the same name.
	ComponentSyncer = "syncer"
	// ComponentDNS is the virtual DNS server.
	ComponentDNS = "coredns"

	// APIService is the Service of the virtual API server.
	APIService = "kube-apiserver"
	// WorkloadServiceAccount is the powerless ServiceAccount of developer Pods.
	WorkloadServiceAccount = "workload"
	// EgressPolicy is the NetworkPolicy of the operator with the addresses outside the cluster that Pods may reach. The
	// syncer reads them there.
	EgressPolicy = "workload-egress"
	// StatePVC is the database volume.
	StatePVC = "state"
	// PKISecret holds the CA keys. No Pod mounts it.
	PKISecret = "pki"
	// CredentialKeySecret holds the key that signs credentials, in the namespace of the operator. The console mounts it.
	CredentialKeySecret = "fastcluster-credential-key"
	// KubeconfigSecret holds the kubeconfig for administrators of the host.
	KubeconfigSecret = "kubeconfig"
	// StateConfigMap is the record of the syncer. Nobody configures anything through it.
	StateConfigMap = "syncer-state"
	// StoreConfigMap is the record of the database in the virtual kube-system. Only the syncer writes it.
	StoreConfigMap = "fastcluster-store"
	// These are the keys of StateConfigMap that the operator reads.
	StatePaused    = "paused"
	StateHeld      = "held"
	StateHeldCount = "heldCount"
	StateRefused   = "refused"
	StateRoutes    = "routes"
	// RoutesUnreadable is the only value of StateRoutes.
	RoutesUnreadable = "unreadable"
	// MaxRefused is the largest number of lines in StateRefused, each with a kind, a number of objects and a field.
	MaxRefused = 20
	// GatewayPolicy is a NetworkPolicy of earlier versions of the operator. It must not exist any more.
	GatewayPolicy = "workload-gateway"
	// DNSService is the Service of the virtual DNS server.
	DNSService = "kube-dns"

	// The ClusterRoles come with the chart. The operator may bind these and no others.
	RoleTenantOperator = "fastcluster-tenant-operator"
	RoleSyncerWorkload = "fastcluster-syncer-workload"
	RoleSyncerSystem   = "fastcluster-syncer-system"
	RoleSyncerCluster  = "fastcluster-syncer-cluster"
)

// WorkloadNamespace is the host namespace of the developer's Pods.
func WorkloadNamespace(cluster string) string { return "vc-" + cluster }

// SystemNamespace is the host namespace of the control plane.
func SystemNamespace(cluster string) string { return "vc-" + cluster + "-system" }

// APIHost is the in-cluster DNS name of the virtual API server.
func APIHost(cluster string) string {
	return fmt.Sprintf("%s.%s.svc", APIService, SystemNamespace(cluster))
}
