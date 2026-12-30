// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"encoding/json"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

const syncerHealthPort = 8081

// OperatorBindings give the operator its rights inside the two namespaces and nowhere else.
func OperatorBindings(vc *v1alpha1.VirtualCluster, operator rbacv1.Subject) []*rbacv1.RoleBinding {
	return []*rbacv1.RoleBinding{
		binding(vc, names.SystemNamespace(vc.Name), "operator", names.RoleTenantOperator, operator),
		binding(vc, names.WorkloadNamespace(vc.Name), "operator", names.RoleTenantOperator, operator),
	}
}

// ConsoleBinding lets the console read the developer kubeconfig and no other Secret.
func ConsoleBinding(vc *v1alpha1.VirtualCluster, console rbacv1.Subject) *rbacv1.RoleBinding {
	return binding(vc, names.SystemNamespace(vc.Name), "console", names.RoleConsole, console)
}

// SyncerBindings give the syncer its rights in the two namespaces.
func SyncerBindings(vc *v1alpha1.VirtualCluster) []*rbacv1.RoleBinding {
	return []*rbacv1.RoleBinding{
		binding(vc, names.SystemNamespace(vc.Name), names.ComponentSyncer, names.RoleSyncerSystem, syncerSubject(vc)),
		binding(vc, names.WorkloadNamespace(vc.Name), names.ComponentSyncer, names.RoleSyncerWorkload, syncerSubject(vc)),
	}
}

// SyncerClusterBinding lets the syncer read nodes. The garbage collector removes it with the VirtualCluster.
func SyncerClusterBinding(vc *v1alpha1.VirtualCluster) *rbacv1.ClusterRoleBinding {
	m := meta(vc, "", "fastcluster-syncer-"+vc.Name, "")
	m.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: v1alpha1.GroupVersion.String(), Kind: "VirtualCluster", Name: vc.Name, UID: vc.UID,
	}}
	return &rbacv1.ClusterRoleBinding{
		ObjectMeta: m,
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: names.RoleSyncerCluster},
		Subjects:   []rbacv1.Subject{syncerSubject(vc)},
	}
}

func binding(vc *v1alpha1.VirtualCluster, namespace, name, role string, subject rbacv1.Subject) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: meta(vc, namespace, name, ""),
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
		Subjects:   []rbacv1.Subject{subject},
	}
}

func syncerSubject(vc *v1alpha1.VirtualCluster) rbacv1.Subject {
	return rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: names.SystemNamespace(vc.Name), Name: names.ComponentSyncer}
}

// SyncerServiceAccount is the host identity of the syncer.
func SyncerServiceAccount(vc *v1alpha1.VirtualCluster) *corev1.ServiceAccount {
	return &corev1.ServiceAccount{
		ObjectMeta:                   meta(vc, names.SystemNamespace(vc.Name), names.ComponentSyncer, ""),
		AutomountServiceAccountToken: new(false),
	}
}

// SyncerLease exists before the syncer, which may update it but not create Leases.
func SyncerLease(vc *v1alpha1.VirtualCluster) *coordinationv1.Lease {
	return &coordinationv1.Lease{ObjectMeta: meta(vc, names.SystemNamespace(vc.Name), names.ComponentSyncer, "")}
}

// SyncerState is the empty record of the syncer. The operator never writes to it again.
func SyncerState(vc *v1alpha1.VirtualCluster) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: meta(vc, names.SystemNamespace(vc.Name), names.StateConfigMap, "")}
}

// Syncer runs one replica. Recreate and the Lease keep two from working at the same time.
func Syncer(vc *v1alpha1.VirtualCluster, images Images, s Settings, egress []translate.Allowance, addresses Addresses, pkiHash string) *appsv1.Deployment {
	const pkiDir = "/etc/fastcluster/pki"
	labels := Labels(vc, names.ComponentSyncer)
	var classes []string
	defaultClass := ""
	for _, class := range vc.Spec.StorageClasses {
		classes = append(classes, class.Name)
		if class.Default {
			defaultClass = class.Name
		}
	}
	// Labels are strings, so this cannot fail. The keys are sorted.
	nodeSelector, _ := json.Marshal(vc.Spec.NodeSelector)
	command := []string{
		"/syncer",
		"--cluster=" + vc.Name,
		"--cluster-uid=" + string(vc.UID),
		"--virtual-kubeconfig=" + pkiDir + "/kubeconfig",
		"--api-address=" + addresses.API,
		"--dns-address=" + addresses.DNS,
		"--cluster-domain=" + ClusterDomain,
		"--node-address=" + addresses.Syncer,
		"--server-dir=" + pkiDir,
		"--storage-classes=" + strings.Join(classes, ","),
		"--default-storage-class=" + defaultClass,
		"--node-selector=" + string(nodeSelector),
	}
	command = slices.Concat(command, egressArgs(egress), routingArgs(vc, s))
	probe := func(path string) *corev1.Probe {
		return &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
				Path: path, Port: intstr.FromInt32(syncerHealthPort), Scheme: corev1.URISchemeHTTP,
			}},
			TimeoutSeconds: 5, PeriodSeconds: 5, FailureThreshold: 6, SuccessThreshold: 1,
		}
	}
	return &appsv1.Deployment{
		ObjectMeta: meta(vc, names.SystemNamespace(vc.Name), names.ComponentSyncer, names.ComponentSyncer),
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(1)),
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: map[string]string{names.AnnotationPKIHash: pkiHash}},
				Spec: corev1.PodSpec{
					ServiceAccountName:           names.ComponentSyncer,
					AutomountServiceAccountToken: new(true),
					EnableServiceLinks:           new(false),
					SecurityContext:              podContext(),
					Containers: []corev1.Container{{
						Name:            "syncer",
						Image:           images.Syncer,
						ImagePullPolicy: images.SyncerPullPolicy,
						Command:         command,
						Resources:       resources("50m", "96Mi", "1", "512Mi"),
						LivenessProbe:   probe("/healthz"),
						ReadinessProbe:  probe("/readyz"),
						VolumeMounts:    []corev1.VolumeMount{{Name: "pki", MountPath: pkiDir, ReadOnly: true}},
						SecurityContext: restrictedContext(),
					}},
					Volumes: []corev1.Volume{secretVolume("pki", names.ComponentSyncer)},
				},
			},
		},
	}
}
