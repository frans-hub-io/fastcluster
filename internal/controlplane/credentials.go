// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	networkingv1 "k8s.io/api/networking/v1"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
)

const (
	// KeysPort is where the syncer will publish the key that signs credentials of the console.
	KeysPort = 9444

	// AdminGroup is cluster-admin in every virtual cluster.
	AdminGroup = "fastcluster:admins"
	// KubeconfigUser is the name in the certificate of the Secret kubeconfig. It is the same for every owner.
	KubeconfigUser = "fastcluster:kubeconfig"
)

// authenticationConfig says whom the virtual API server accepts. Anonymous access is limited to the probe endpoints.
func authenticationConfig(_ *v1alpha1.VirtualCluster, _ Settings) []byte {
	return []byte(`apiVersion: apiserver.config.k8s.io/v1
kind: AuthenticationConfiguration
anonymous:
  enabled: true
  conditions:
  - path: /livez
  - path: /readyz
`)
}

// credentialPolicies will open the key port of the syncer and the API server to the Gateway for API addresses.
func credentialPolicies(_ *v1alpha1.VirtualCluster, _ Settings) []*networkingv1.NetworkPolicy {
	return nil
}
