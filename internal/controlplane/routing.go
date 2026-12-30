// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	_ "embed" // For the definition of HTTPRoute.
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/names"
)

// Routed reports whether applications of this cluster can get an address.
func Routed(vc *v1alpha1.VirtualCluster, s Settings) bool {
	return s.AppGateway.Enabled() && vc.Spec.Routing.Gateway == v1alpha1.RoutingShared
}

// GatewayPeer returns the Pods of the shared Gateway as a source of traffic, or nil when the cluster has no addresses for
// applications.
func GatewayPeer(vc *v1alpha1.VirtualCluster, s Settings) *networkingv1.NetworkPolicyPeer {
	if !Routed(vc, s) {
		return nil
	}
	return new(inNamespace(s.AppGateway.PodNamespace, s.AppGateway.Pods))
}

// routingAnnotations tell the host admission policies the domain, the Gateway and its Pods. They are empty when the
// cluster has no addresses for applications, and the host refuses new routes and sources then.
func routingAnnotations(vc *v1alpha1.VirtualCluster, s Settings) map[string]string {
	out := map[string]string{names.AnnotationRouteDomain: "", names.AnnotationRouteParent: "", names.AnnotationRoutePods: ""}
	if peer := GatewayPeer(vc, s); peer != nil {
		out[names.AnnotationRouteDomain], out[names.AnnotationRouteParent] = s.AppGateway.Domain, s.AppGateway.Listener.String()
		out[names.AnnotationRoutePods] = podsText(s.AppGateway.PodNamespace, peer.PodSelector)
	}
	return out
}

// podsText is <namespace>;<requirement>;... for CEL, which cannot read JSON. A requirement is <key>=<value> or
// <key> <operator> <values>, with commas between the values.
func podsText(namespace string, pods *metav1.LabelSelector) string {
	parts := []string{namespace}
	for _, key := range slices.Sorted(maps.Keys(pods.MatchLabels)) {
		parts = append(parts, key+"="+pods.MatchLabels[key])
	}
	for _, e := range pods.MatchExpressions {
		parts = append(parts, e.Key+" "+string(e.Operator)+" "+strings.Join(e.Values, ","))
	}
	return strings.Join(parts, ";")
}

// routingArgs pass the Gateway to the syncer. Without them it handles no routes.
func routingArgs(vc *v1alpha1.VirtualCluster, s Settings) []string {
	peer := GatewayPeer(vc, s)
	if peer == nil {
		return nil
	}
	pods, _ := json.Marshal(peer) // Strings only.
	return []string{"--app-gateway=" + s.AppGateway.Listener.String(), "--app-domain=" + s.AppGateway.Domain, "--app-gateway-pods=" + string(pods)}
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
