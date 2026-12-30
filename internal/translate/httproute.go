// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package translate

import (
	"encoding/json"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	strictjson "sigs.k8s.io/json"
)

const maxHostnames = 16

// SharedGateway is the parent that a virtual route names to get an address. The virtual cluster has no such object.
var SharedGateway = gatewayv1.ParentReference{
	Group: new(gatewayv1.Group(gatewayv1.GroupName)), Kind: new(gatewayv1.Kind("Gateway")), Namespace: new(gatewayv1.Namespace("fastcluster")), Name: "shared",
}

// Addresses say where the applications of a cluster get their host names.
type Addresses struct {
	// Cluster and Domain are the end of every host name.
	Cluster, Domain string
	// Parent is the listener on the host.
	Parent gatewayv1.ParentReference
	// Pods are those of the Gateway on the host.
	Pods *networkingv1.NetworkPolicyPeer
}

// OwnsHostname reports whether a host name belongs to a cluster: <cluster>.<domain> or <label>--<cluster>.<domain>. The
// name of a cluster never contains two hyphens in a row, so no host name belongs to two clusters. Names that start with
// xn-- are shown as other characters by browsers.
func OwnsHostname(hostname, cluster, domain string) bool {
	first, ok := strings.CutSuffix(hostname, "."+domain)
	if !ok || cluster == "" || domain == "" || len(hostname) > validation.DNS1123SubdomainMaxLength ||
		len(validation.IsDNS1123Label(first)) > 0 || strings.HasPrefix(first, "xn--") {
		return false
	}
	if first == cluster {
		return true
	}
	label, ok := strings.CutSuffix(first, "--"+cluster)
	return ok && len(validation.IsDNS1123Label(label)) == 0
}

// wantsAddress reads the parents before anything else, because the rest of a route for another parent is not our business.
func wantsAddress(virtual *unstructured.Unstructured) bool {
	parents, _, _ := unstructured.NestedSlice(virtual.Object, "spec", "parentRefs")
	return slices.ContainsFunc(parents, func(parent any) bool {
		ref, _ := parent.(map[string]any)
		is := func(key, want string, optional bool) bool {
			value, found := ref[key]
			return !found && optional || value == want
		}
		return is("name", string(SharedGateway.Name), false) && is("namespace", string(*SharedGateway.Namespace), false) &&
			is("group", string(*SharedGateway.Group), true) && is("kind", string(*SharedGateway.Kind), true)
	})
}

// HTTPRoute returns the host route and the names of the Services that it needs, or the fields that are refused. All of
// them are empty for a route that does not ask for an address. The route comes without a Go type, because the developer can
// replace its definition, and a typed object would lose unknown fields without a word.
func HTTPRoute(virtual *unstructured.Unstructured, opts Options) (*gatewayv1.HTTPRoute, []string, field.ErrorList) {
	if !wantsAddress(virtual) {
		return nil, nil, nil
	}
	path := field.NewPath("spec")
	t := &translator{opts: opts}
	var in gatewayv1.HTTPRouteSpec
	data, err := json.Marshal(virtual.Object["spec"])
	if err != nil {
		return nil, nil, field.ErrorList{field.Forbidden(path, "cannot be read")}
	}
	unknown, err := strictjson.UnmarshalStrict(data, &in)
	if err != nil {
		return nil, nil, field.ErrorList{field.Forbidden(path, "cannot be read")}
	}
	for _, err := range unknown {
		at := path.String()
		if e, ok := err.(strictjson.FieldError); ok {
			at += "." + e.FieldPath()
		}
		t.errs = append(t.errs, &field.Error{Type: field.ErrorTypeForbidden, Field: at, Detail: "unknown field"})
	}
	host := &gatewayv1.HTTPRoute{ObjectMeta: opts.objectMeta(virtual)}
	var backends []string
	host.Spec, backends = t.route(path, virtual.GetNamespace(), in)
	if tooLarge(host.Spec) {
		t.deny(path, tooLargeText)
	}
	if len(t.errs) > 0 {
		return nil, nil, t.errs
	}
	return host, backends, nil
}

func (t *translator) route(path *field.Path, namespace string, in gatewayv1.HTTPRouteSpec) (gatewayv1.HTTPRouteSpec, []string) {
	addresses := t.opts.Addresses
	if parents := take(&in.ParentRefs); len(parents) != 1 {
		t.deny(path.Child("parentRefs"), "a route with an address has exactly one parent")
	} else {
		parent := parents[0]
		parent.Group, parent.Kind, parent.Namespace, parent.Name = nil, nil, nil, "" // Checked by wantsAddress.
		t.leftovers(path.Child("parentRefs").Index(0), parent)
	}
	out := gatewayv1.HTTPRouteSpec{Hostnames: take(&in.Hostnames)}
	out.ParentRefs = []gatewayv1.ParentReference{addresses.Parent}
	if len(out.Hostnames) == 0 || len(out.Hostnames) > maxHostnames {
		// Without a name a route takes every name of the listener.
		t.deny(path.Child("hostnames"), "1 to 16 host names are needed")
	}
	for i, hostname := range out.Hostnames {
		if !OwnsHostname(string(hostname), addresses.Cluster, addresses.Domain) {
			t.deny(path.Child("hostnames").Index(i), "must be <cluster>.<domain> or <label>--<cluster>.<domain>")
		}
	}
	var backends []string
	for i, rule := range take(&in.Rules) {
		p := path.Child("rules").Index(i)
		r := gatewayv1.HTTPRouteRule{Timeouts: take(&rule.Timeouts)}
		for j, match := range take(&rule.Matches) {
			r.Matches = append(r.Matches, t.routeMatch(p.Child("matches").Index(j), match))
		}
		for j, filter := range take(&rule.Filters) {
			r.Filters = append(r.Filters, t.routeFilter(p.Child("filters").Index(j), filter))
		}
		for j, ref := range take(&rule.BackendRefs) {
			name, backend := t.routeBackend(p.Child("backendRefs").Index(j), namespace, ref)
			r.BackendRefs = append(r.BackendRefs, backend)
			if !slices.Contains(backends, name) {
				backends = append(backends, name)
			}
		}
		t.leftovers(p, rule)
		out.Rules = append(out.Rules, r)
	}
	t.leftovers(path, in)
	return out, backends
}

// gatewayPolicyPrefix has a dot, which no name of a translated NetworkPolicy has.
const gatewayPolicyPrefix = "gateway."

// GatewayPolicyName is the host NetworkPolicy that opens the Pods of a host Service to the shared Gateway.
func GatewayPolicyName(service string) string { return gatewayPolicyPrefix + service }

// GatewayPolicyService returns the host Service of such a policy.
func GatewayPolicyService(policy string) (string, bool) {
	return strings.CutPrefix(policy, gatewayPolicyPrefix)
}

// GatewayPolicy opens the Pods that a host Service selects to the shared Gateway, on the target ports of the Service ports
// that the host routes name. It returns nil when there is nothing to open.
func GatewayPolicy(service *corev1.Service, routes []gatewayv1.HTTPRoute, opts Options) *networkingv1.NetworkPolicy {
	identity := map[string]string{}
	for _, key := range []string{AnnotationName, AnnotationNamespace, AnnotationUID} {
		identity[key] = service.Annotations[key]
	}
	if opts.Addresses.Pods == nil || identity[AnnotationUID] == "" || !service.DeletionTimestamp.IsZero() ||
		service.Spec.Selector[LabelNamespace] == "" || service.Spec.Selector[labelNoPods] != "" {
		return nil
	}
	var ports []networkingv1.NetworkPolicyPort
	for _, p := range service.Spec.Ports {
		if p.Protocol != corev1.ProtocolTCP || !slices.ContainsFunc(routes, func(r gatewayv1.HTTPRoute) bool { return namesPort(&r, service.Name, p.Port) }) {
			continue
		}
		port := networkingv1.NetworkPolicyPort{Protocol: new(corev1.ProtocolTCP), Port: new(p.TargetPort)}
		if !slices.ContainsFunc(ports, func(known networkingv1.NetworkPolicyPort) bool { return *known.Port == *port.Port }) {
			ports = append(ports, port)
		}
	}
	if len(ports) == 0 {
		return nil
	}
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: opts.Namespace, Name: GatewayPolicyName(service.Name),
			Labels: Labels(opts.OwnerLabels, identity[AnnotationNamespace], nil), Annotations: identity,
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: service.Spec.Selector},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{*opts.Addresses.Pods}, Ports: ports}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
		},
	}
}

// Backends returns the host Services that a host route names.
func Backends(route *gatewayv1.HTTPRoute) []string {
	var out []string
	for _, rule := range route.Spec.Rules {
		for _, ref := range rule.BackendRefs {
			if name := string(ref.Name); !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	return out
}

func namesPort(route *gatewayv1.HTTPRoute, service string, port int32) bool {
	return slices.ContainsFunc(route.Spec.Rules, func(rule gatewayv1.HTTPRouteRule) bool {
		return slices.ContainsFunc(rule.BackendRefs, func(ref gatewayv1.HTTPBackendRef) bool {
			return string(ref.Name) == service && ref.Port != nil && int32(*ref.Port) == port
		})
	})
}

// kindOf returns the type of a match. No regular expression of a developer runs in a proxy that others use too.
func kindOf[T ~string](t *translator, path *field.Path, in *T, allowed ...T) *T {
	if in == nil {
		return &allowed[0]
	}
	t.denyIf(!slices.Contains(allowed, *in), path.Child("type"))
	return in
}

func (t *translator) routeMatch(path *field.Path, in gatewayv1.HTTPRouteMatch) gatewayv1.HTTPRouteMatch {
	out := gatewayv1.HTTPRouteMatch{Method: take(&in.Method)}
	if match := take(&in.Path); match != nil {
		p := path.Child("path")
		out.Path = &gatewayv1.HTTPPathMatch{
			Type:  kindOf(t, p, take(&match.Type), gatewayv1.PathMatchPathPrefix, gatewayv1.PathMatchExact),
			Value: take(&match.Value),
		}
		t.leftovers(p, *match)
	}
	for i, match := range take(&in.Headers) {
		p := path.Child("headers").Index(i)
		out.Headers = append(out.Headers, gatewayv1.HTTPHeaderMatch{
			Type: kindOf(t, p, take(&match.Type), gatewayv1.HeaderMatchExact), Name: take(&match.Name), Value: take(&match.Value),
		})
		t.leftovers(p, match)
	}
	for i, match := range take(&in.QueryParams) {
		p := path.Child("queryParams").Index(i)
		out.QueryParams = append(out.QueryParams, gatewayv1.HTTPQueryParamMatch{
			Type: kindOf(t, p, take(&match.Type), gatewayv1.QueryParamMatchExact), Name: take(&match.Name), Value: take(&match.Value),
		})
		t.leftovers(p, match)
	}
	t.leftovers(path, in)
	return out
}

func (t *translator) routeFilter(path *field.Path, in gatewayv1.HTTPRouteFilter) gatewayv1.HTTPRouteFilter {
	out := gatewayv1.HTTPRouteFilter{Type: take(&in.Type)}
	switch out.Type {
	case gatewayv1.HTTPRouteFilterRequestHeaderModifier:
		out.RequestHeaderModifier = take(&in.RequestHeaderModifier)
	case gatewayv1.HTTPRouteFilterResponseHeaderModifier:
		out.ResponseHeaderModifier = take(&in.ResponseHeaderModifier)
	case gatewayv1.HTTPRouteFilterRequestRedirect:
		out.RequestRedirect = take(&in.RequestRedirect)
	case gatewayv1.HTTPRouteFilterURLRewrite:
		out.URLRewrite = take(&in.URLRewrite)
	default:
		t.deny(path.Child("type"), "not allowed")
	}
	t.leftovers(path, in)
	return out
}

// routeBackend returns the name of the virtual Service and the reference to its host Service.
func (t *translator) routeBackend(path *field.Path, namespace string, in gatewayv1.HTTPBackendRef) (string, gatewayv1.HTTPBackendRef) {
	name := string(take(&in.Name))
	group, kind, from, port := take(&in.Group), take(&in.Kind), take(&in.Namespace), take(&in.Port)
	t.denyIf(group != nil && *group != corev1.GroupName, path.Child("group"))
	t.denyIf(kind != nil && *kind != "Service", path.Child("kind"))
	t.denyIf(from != nil && string(*from) != namespace, path.Child("namespace"))
	t.denyIf(len(validation.IsDNS1123Label(name)) > 0, path.Child("name"))
	if port == nil {
		t.deny(path.Child("port"), "a port is needed")
	}
	out := gatewayv1.HTTPBackendRef{BackendRef: gatewayv1.BackendRef{
		BackendObjectReference: gatewayv1.BackendObjectReference{
			Group: new(gatewayv1.Group(corev1.GroupName)), Kind: new(gatewayv1.Kind("Service")), Name: gatewayv1.ObjectName(ServiceName(namespace, name, true)), Port: port,
		},
		Weight: take(&in.Weight),
	}}
	t.leftovers(path, in)
	return name, out
}
