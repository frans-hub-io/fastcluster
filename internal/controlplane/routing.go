// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	networkingv1 "k8s.io/api/networking/v1"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
)

// routed reports whether applications of this cluster can get an address.
func routed(vc *v1alpha1.VirtualCluster, s Settings) bool {
	return s.AppGateway.Enabled() && vc.Spec.Routing.Gateway == v1alpha1.RoutingShared
}

// routingPolicies will open the developer's Pods to the shared Gateway.
func routingPolicies(_ *v1alpha1.VirtualCluster, _ Settings) []*networkingv1.NetworkPolicy {
	return nil
}

// routingAnnotations will tell the host admission policy the domain and the Gateway.
func routingAnnotations(_ *v1alpha1.VirtualCluster, _ Settings) map[string]string { return nil }

// routingArgs pass the Gateway to the syncer. Without them it handles no routes.
func routingArgs(vc *v1alpha1.VirtualCluster, s Settings) []string {
	if !routed(vc, s) {
		return nil
	}
	return []string{"--app-gateway=" + s.AppGateway.Listener.String(), "--app-domain=" + s.AppGateway.Domain}
}
