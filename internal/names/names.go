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
	// LabelRetained marks a namespace kept for its volumes.
	LabelRetained = Prefix + "retained"
	// AnnotationOwner records the owner on a retained namespace.
	AnnotationOwner = Prefix + "owner"
	// AnnotationSpecHash records the hash of the desired object.
	AnnotationSpecHash = Prefix + "spec-hash"
	// AnnotationPKIHash rolls Pods when their certificates change.
	AnnotationPKIHash = Prefix + "pki-hash"
	// Finalizer blocks removal of a VirtualCluster until the host is clean.
	Finalizer = Prefix + "cleanup"

	// ComponentAPIServer is the virtual API server with its database.
	ComponentAPIServer = "apiserver"
	// ComponentControllerManager is the virtual controller manager.
	ComponentControllerManager = "controller-manager"

	// APIService is the Service of the virtual API server.
	APIService = "kube-apiserver"
	// WorkloadServiceAccount is the powerless ServiceAccount of developer Pods.
	WorkloadServiceAccount = "workload"
	// StatePVC is the database volume.
	StatePVC = "state"
	// PKISecret holds the CA keys. No Pod mounts it.
	PKISecret = "pki"
	// KubeconfigSecret holds the developer kubeconfig.
	KubeconfigSecret = "kubeconfig"
)

// WorkloadNamespace is the host namespace of the developer's Pods.
func WorkloadNamespace(cluster string) string { return "vc-" + cluster }

// SystemNamespace is the host namespace of the control plane.
func SystemNamespace(cluster string) string { return "vc-" + cluster + "-system" }

// APIHost is the in-cluster DNS name of the virtual API server.
func APIHost(cluster string) string {
	return fmt.Sprintf("%s.%s.svc", APIService, SystemNamespace(cluster))
}
