// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package translate

import (
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/frans-hub-io/fastcluster/internal/names"
)

func gatewayPods() *networkingv1.NetworkPolicyPeer {
	return &networkingv1.NetworkPolicyPeer{
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: "gateways"}},
		PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"app": "proxy"}},
	}
}

func TestGatewayPolicy(t *testing.T) {
	opts := routeOptions()
	opts.Addresses.Pods = gatewayPods()
	virtual := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web", UID: "u"}, Spec: corev1.ServiceSpec{
		Selector: map[string]string{"app": "web"},
		Ports: []corev1.ServicePort{
			{Name: "number", Protocol: corev1.ProtocolTCP, Port: 80, TargetPort: intstr.FromInt32(8080)},
			{Name: "name", Protocol: corev1.ProtocolTCP, Port: 81, TargetPort: intstr.FromString("http")},
			{Name: "again", Protocol: corev1.ProtocolTCP, Port: 82, TargetPort: intstr.FromInt32(8080)},
			{Name: "udp", Protocol: corev1.ProtocolUDP, Port: 80, TargetPort: intstr.FromInt32(5353)},
			{Name: "admin", Protocol: corev1.ProtocolTCP, Port: 90, TargetPort: intstr.FromInt32(9090)},
		},
	}}
	host, _ := Service(virtual, opts)
	route := func(service string, ports ...gatewayv1.PortNumber) gatewayv1.HTTPRoute {
		r := gatewayv1.HTTPRoute{}
		for _, port := range ports {
			ref := routeBackend(service)
			ref.Port = &port
			r.Spec.Rules = append(r.Spec.Rules, gatewayv1.HTTPRouteRule{BackendRefs: []gatewayv1.HTTPBackendRef{routeBackend("other"), ref}})
		}
		return r
	}
	open := func(change func(*corev1.Service, *Options), routes ...gatewayv1.HTTPRoute) []string {
		t.Helper()
		service, opts := host.DeepCopy(), opts
		if change != nil {
			change(service, &opts)
		}
		p := GatewayPolicy(service, routes, opts)
		if p == nil {
			return nil
		}
		if p.Name != "gateway."+host.Name || p.Namespace != opts.Namespace || p.Annotations[AnnotationUID] != "u" || p.Labels[LabelNamespace] != NamespaceHash("shop") ||
			!equality.Semantic.DeepEqual(p.Spec.PodSelector, metav1.LabelSelector{MatchLabels: host.Spec.Selector}) || len(p.Spec.Ingress) != 1 ||
			!equality.Semantic.DeepEqual(p.Spec.Ingress[0].From, []networkingv1.NetworkPolicyPeer{*gatewayPods()}) ||
			!slices.Equal(p.Spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}) || p.Spec.Egress != nil {
			t.Errorf("policy %+v", p)
		}
		var out []string
		for _, port := range p.Spec.Ingress[0].Ports {
			if port.EndPort != nil {
				t.Errorf("port %+v", port)
			}
			out = append(out, string(*port.Protocol)+" "+port.Port.String())
		}
		return out
	}
	name := host.Name
	for what, c := range map[string]struct{ got, want []string }{
		"a number":            {open(nil, route(name, 80)), []string{"TCP 8080"}},
		"a name":              {open(nil, route(name, 81)), []string{"TCP http"}},
		"two routes":          {open(nil, route(name, 81), route(name, 80)), []string{"TCP 8080", "TCP http"}},
		"one target twice":    {open(nil, route(name, 82, 80)), []string{"TCP 8080"}},
		"no route":            {open(nil), nil},
		"another Service":     {open(nil, route("unknown", 80)), nil},
		"a port it lacks":     {open(nil, route(name, 8080)), nil},
		"no Gateway":          {open(func(_ *corev1.Service, o *Options) { o.Addresses.Pods = nil }, route(name, 80)), nil},
		"no virtual Service":  {open(func(s *corev1.Service, _ *Options) { delete(s.Annotations, AnnotationUID) }, route(name, 80)), nil},
		"a deleted Service":   {open(func(s *corev1.Service, _ *Options) { s.DeletionTimestamp = new(metav1.Now()) }, route(name, 80)), nil},
		"no selector":         {open(func(s *corev1.Service, _ *Options) { s.Spec.Selector = nil }, route(name, 80)), nil},
		"a selector that was": {open(func(s *corev1.Service, _ *Options) { s.Spec.Selector[labelNoPods] = "true" }, route(name, 80)), nil},
	} {
		if !slices.Equal(c.got, c.want) {
			t.Errorf("%s: %q, want %q", what, c.got, c.want)
		}
	}
	if service, ok := GatewayPolicyService(GatewayPolicyName(name)); !ok || service != name {
		t.Errorf("%q, %t", service, ok)
	}
	if _, ok := GatewayPolicyService(HostName("shop", "gateway.web")); ok {
		t.Error("a translated policy has the name of one for the Gateway")
	}
}

func TestNarrowSources(t *testing.T) {
	namespace := func(name string) networkingv1.NetworkPolicyPeer {
		return networkingv1.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: name}}, PodSelector: gatewayPods().PodSelector}
	}
	own := networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{names.LabelClusterUID: "uid-a"}}}
	rule := func(peers ...networkingv1.NetworkPolicyPeer) networkingv1.NetworkPolicyIngressRule {
		return networkingv1.NetworkPolicyIngressRule{From: peers, Ports: portList([]corev1.Protocol{corev1.ProtocolTCP}, 8080)}
	}
	wider := *gatewayPods()
	wider.PodSelector = &metav1.LabelSelector{}
	type rules = []networkingv1.NetworkPolicyIngressRule
	for name, c := range map[string]struct {
		in, want rules
		gateway  *networkingv1.NetworkPolicyPeer
		changed  bool
	}{
		"the Gateway":            {rules{rule(*gatewayPods())}, rules{rule(*gatewayPods())}, gatewayPods(), false},
		"no Gateway":             {rules{rule(*gatewayPods())}, nil, nil, true},
		"another one":            {rules{rule(namespace("old")), rule(own)}, rules{rule(own)}, gatewayPods(), true},
		"more Pods":              {rules{rule(wider)}, nil, gatewayPods(), true},
		"next to others":         {rules{rule(own, namespace("old"), namespace("vc-a-system"))}, rules{rule(own, namespace("vc-a-system"))}, nil, true},
		"every namespace":        {rules{rule(networkingv1.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{}})}, nil, gatewayPods(), true},
		"a rule without sources": {rules{rule()}, nil, gatewayPods(), true},
		"nothing":                {nil, nil, nil, false},
	} {
		if got, changed := NarrowSources(c.in, "vc-a-system", c.gateway); changed != c.changed || !equality.Semantic.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v, %t", name, got, changed)
		}
	}
}

// TestNoVirtualPolicyNamesTheGateway tries the selectors of the Gateway in a policy of a developer.
func TestNoVirtualPolicyNamesTheGateway(t *testing.T) {
	spaces := append(slices.Clone(virtualNamespaces), corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "gateways", Labels: map[string]string{corev1.LabelMetadataName: "gateways"}}})
	opts := policyOptions()
	opts.Addresses.Pods = gatewayPods()
	virtual := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "gateway.web", UID: "u"}, Spec: networkingv1.NetworkPolicySpec{
		Ingress: []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{*gatewayPods(), {NamespaceSelector: &metav1.LabelSelector{}}}}, {}},
	}}
	host, _ := NetworkPolicy(virtual, spaces, opts)
	checkNarrow(t, host.Spec)
	if len(host.Spec.Ingress) == 0 {
		t.Error("the policy has no rules")
	}
}
