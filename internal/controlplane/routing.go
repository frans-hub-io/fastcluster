// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	_ "embed" // For the definition of HTTPRoute.
	"sync"

	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/names"
)

// Routed reports whether applications of this cluster can get an address.
func Routed(vc *v1alpha1.VirtualCluster, s Settings) bool {
	return s.AppGateway.Enabled() && vc.Spec.Routing.Gateway == v1alpha1.RoutingShared
}

// routingPolicies open the developer's Pods to the shared Gateway, also those that a virtual NetworkPolicy closes.
func routingPolicies(vc *v1alpha1.VirtualCluster, s Settings) []*networkingv1.NetworkPolicy {
	if !Routed(vc, s) {
		return nil
	}
	return []*networkingv1.NetworkPolicy{{
		ObjectMeta: meta(vc, names.WorkloadNamespace(vc.Name), names.GatewayPolicy, ""),
		Spec: networkingv1.NetworkPolicySpec{
			Ingress:     []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{inNamespace(s.AppGateway.PodNamespace, s.AppGateway.Pods)}}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
		},
	}}
}

// routingAnnotations tell the host admission policy the domain and the Gateway.
func routingAnnotations(vc *v1alpha1.VirtualCluster, s Settings) map[string]string {
	if !Routed(vc, s) {
		return nil
	}
	return map[string]string{names.AnnotationRouteDomain: s.AppGateway.Domain, names.AnnotationRouteParent: s.AppGateway.Listener.String()}
}

// routingArgs pass the Gateway to the syncer. Without them it handles no routes.
func routingArgs(vc *v1alpha1.VirtualCluster, s Settings) []string {
	if !Routed(vc, s) {
		return nil
	}
	return []string{"--app-gateway=" + s.AppGateway.Listener.String(), "--app-domain=" + s.AppGateway.Domain}
}

//go:embed crds/httproutes.yaml
var routeCRD []byte

// RouteCRD returns the definition of HTTPRoute for virtual clusters.
var RouteCRD = sync.OnceValues(func() (*unstructured.Unstructured, error) {
	crd := &unstructured.Unstructured{}
	return crd, yaml.Unmarshal(routeCRD, &crd.Object)
})

// routePolicy keeps the kind that the syncer watches. A collection is deleted without a name in the request.
const routePolicy = `---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: route-crd.static.k8s.io
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
    - apiGroups: [apiextensions.k8s.io]
      apiVersions: [v1]
      operations: [UPDATE, DELETE]
      resources: [customresourcedefinitions]
  matchConditions:
  - name: httproutes
    expression: "oldObject.metadata.name == 'httproutes.gateway.networking.k8s.io'"
  - name: serves-v1
    expression: "oldObject.spec.versions.exists(v, v.name == 'v1' && v.served)"
  validations:
  - expression: "object != null && object.spec.versions.exists(v, v.name == 'v1' && v.served)"
    message: addresses of applications need HTTPRoute v1
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: route-crd.static.k8s.io
spec:
  policyName: route-crd.static.k8s.io
  validationActions: [Deny]
`
