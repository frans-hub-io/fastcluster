// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package translate

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func (o Options) objectMeta(virtual metav1.Object) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Namespace:   o.Namespace,
		Name:        HostName(virtual.GetNamespace(), virtual.GetName()),
		Labels:      Labels(o.OwnerLabels, virtual.GetNamespace(), nil),
		Annotations: Identity(virtual),
	}
}

// Secret returns the host copy. Only the types that the kubelet reads for image pulls survive. Any other type becomes
// Opaque, above all kubernetes.io/service-account-token, which the host would fill with a token of its own.
func Secret(virtual *corev1.Secret, opts Options) *corev1.Secret {
	kind := corev1.SecretTypeOpaque
	switch virtual.Type {
	case corev1.SecretTypeDockerConfigJson, corev1.SecretTypeDockercfg:
		kind = virtual.Type
	}
	return &corev1.Secret{ObjectMeta: opts.objectMeta(virtual), Type: kind, Data: virtual.Data}
}

// ConfigMap returns the host copy.
func ConfigMap(virtual *corev1.ConfigMap, opts Options) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: opts.objectMeta(virtual), Data: virtual.Data, BinaryData: virtual.BinaryData}
}
