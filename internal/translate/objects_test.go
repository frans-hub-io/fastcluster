// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package translate

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestSecretTypes(t *testing.T) {
	for in, want := range map[corev1.SecretType]corev1.SecretType{
		corev1.SecretTypeServiceAccountToken: corev1.SecretTypeOpaque,
		corev1.SecretTypeBootstrapToken:      corev1.SecretTypeOpaque,
		corev1.SecretTypeTLS:                 corev1.SecretTypeOpaque,
		corev1.SecretTypeDockerConfigJson:    corev1.SecretTypeDockerConfigJson,
	} {
		got := Secret(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "s", Annotations: map[string]string{corev1.ServiceAccountNameKey: "default"}},
			Type:       in,
		}, options())
		if got.Type != want {
			t.Errorf("%s became %s", in, got.Type)
		}
		if _, ok := got.Annotations[corev1.ServiceAccountNameKey]; ok {
			t.Error("a virtual annotation reached the host")
		}
	}
}
