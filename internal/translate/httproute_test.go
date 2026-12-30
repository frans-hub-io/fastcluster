// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package translate

import (
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const routeDomain = "apps.example.com"

func routeOptions() Options {
	opts := options()
	opts.Addresses = Addresses{Cluster: "demo", Domain: routeDomain, Parent: gatewayv1.ParentReference{
		Group: new(gatewayv1.Group(gatewayv1.GroupName)), Kind: new(gatewayv1.Kind("Gateway")),
		Namespace: new(gatewayv1.Namespace("gateways")), Name: "public", SectionName: new(gatewayv1.SectionName("https")),
	}}
	return opts
}

func routeSpec(change func(*gatewayv1.HTTPRouteSpec)) gatewayv1.HTTPRouteSpec {
	spec := gatewayv1.HTTPRouteSpec{
		CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{Namespace: new(gatewayv1.Namespace("fastcluster")), Name: "shared"}}},
		Hostnames:       []gatewayv1.Hostname{"web--demo." + routeDomain},
		Rules:           []gatewayv1.HTTPRouteRule{{BackendRefs: []gatewayv1.HTTPBackendRef{routeBackend("web")}}},
	}
	if change != nil {
		change(&spec)
	}
	return spec
}

func routeBackend(name string) gatewayv1.HTTPBackendRef {
	ref := gatewayv1.HTTPBackendRef{}
	ref.Name, ref.Port = gatewayv1.ObjectName(name), new(gatewayv1.PortNumber(80))
	return ref
}

func virtualRoute(t *testing.T, spec gatewayv1.HTTPRouteSpec) *unstructured.Unstructured {
	t.Helper()
	object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "shop", Name: "web", UID: "u1", Labels: map[string]string{"app": "web"}, Annotations: map[string]string{"example.com/snippet": "x"},
		},
		Spec: spec,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &unstructured.Unstructured{Object: object}
}

func paths(problems field.ErrorList) []string {
	var out []string
	for _, p := range problems {
		out = append(out, p.Field)
	}
	return out
}

func TestHTTPRoute(t *testing.T) {
	spec := routeSpec(func(s *gatewayv1.HTTPRouteSpec) {
		s.Hostnames = append(s.Hostnames, "demo."+routeDomain)
		s.Rules[0].Matches = []gatewayv1.HTTPRouteMatch{{Path: &gatewayv1.HTTPPathMatch{Value: new("/a")}, Headers: []gatewayv1.HTTPHeaderMatch{{Name: "a", Value: "b"}}}}
		s.Rules[0].BackendRefs = append(s.Rules[0].BackendRefs, routeBackend("api"), routeBackend("web"))
		s.Rules[0].BackendRefs[0].Namespace = new(gatewayv1.Namespace("shop"))
		s.Rules[0].BackendRefs[1].Weight = new(int32(3))
	})
	host, backends, problems := HTTPRoute(virtualRoute(t, spec), routeOptions())
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	if !slices.Equal(backends, []string{"web", "api"}) {
		t.Errorf("backends %v", backends)
	}
	if host.Namespace != "vc-a" || host.Name != HostName("shop", "web") || len(host.Labels) != 2 || host.Labels["owner"] != "a" || len(host.Annotations) != 3 || host.Annotations[AnnotationUID] != "u1" {
		t.Errorf("metadata %+v", host.ObjectMeta)
	}
	if !reflect.DeepEqual(host.Spec.ParentRefs, []gatewayv1.ParentReference{routeOptions().Addresses.Parent}) || !slices.Equal(host.Spec.Hostnames, spec.Hostnames) {
		t.Errorf("spec %+v", host.Spec)
	}
	refs := host.Spec.Rules[0].BackendRefs
	if string(refs[0].Name) != HostName("shop", "web") || refs[0].Namespace != nil || string(refs[1].Name) != HostName("shop", "api") || *refs[1].Weight != 3 || *refs[1].Port != 80 {
		t.Errorf("backends %+v", refs)
	}
	if match := host.Spec.Rules[0].Matches[0]; *match.Path.Type != gatewayv1.PathMatchPathPrefix || *match.Path.Value != "/a" || *match.Headers[0].Type != gatewayv1.HeaderMatchExact {
		t.Errorf("match %+v", match)
	}
}

func TestRoutesForOthersAreLeftAlone(t *testing.T) {
	for name, change := range map[string]func(*gatewayv1.ParentReference){
		"another name":      func(p *gatewayv1.ParentReference) { p.Name = "own" },
		"another namespace": func(p *gatewayv1.ParentReference) { p.Namespace = new(gatewayv1.Namespace("shop")) },
		"no namespace":      func(p *gatewayv1.ParentReference) { p.Namespace = nil },
		"a Service": func(p *gatewayv1.ParentReference) {
			p.Group, p.Kind = new(gatewayv1.Group("")), new(gatewayv1.Kind("Service"))
		},
	} {
		// The host names would be refused.
		route := virtualRoute(t, routeSpec(func(s *gatewayv1.HTTPRouteSpec) { s.Hostnames = nil; change(&s.ParentRefs[0]) }))
		if host, _, problems := HTTPRoute(route, routeOptions()); host != nil || len(problems) > 0 {
			t.Errorf("%s: %v %v", name, host, problems)
		}
	}
	for name, object := range map[string]map[string]any{"no spec": {}, "text": {"spec": "x"}, "text in the list": {"spec": map[string]any{"parentRefs": []any{"shared", nil}}}} {
		if host, _, problems := HTTPRoute(&unstructured.Unstructured{Object: object}, routeOptions()); host != nil || len(problems) > 0 {
			t.Errorf("%s: %v %v", name, host, problems)
		}
	}
}

func TestRefusedRoutes(t *testing.T) {
	filter := func(f gatewayv1.HTTPRouteFilter) func(*gatewayv1.HTTPRouteSpec) {
		return func(s *gatewayv1.HTTPRouteSpec) { s.Rules[0].Filters = []gatewayv1.HTTPRouteFilter{f} }
	}
	backend := func(change func(*gatewayv1.HTTPBackendRef)) func(*gatewayv1.HTTPRouteSpec) {
		return func(s *gatewayv1.HTTPRouteSpec) { change(&s.Rules[0].BackendRefs[0]) }
	}
	parent := func(change func(*gatewayv1.ParentReference)) func(*gatewayv1.HTTPRouteSpec) {
		return func(s *gatewayv1.HTTPRouteSpec) { change(&s.ParentRefs[0]) }
	}
	match := func(m gatewayv1.HTTPRouteMatch) func(*gatewayv1.HTTPRouteSpec) {
		return func(s *gatewayv1.HTTPRouteSpec) { s.Rules[0].Matches = []gatewayv1.HTTPRouteMatch{m} }
	}
	for name, c := range map[string]struct {
		change func(*gatewayv1.HTTPRouteSpec)
		want   string
	}{
		"a second parent": {func(s *gatewayv1.HTTPRouteSpec) {
			s.ParentRefs = append(s.ParentRefs, gatewayv1.ParentReference{Name: "own"})
		}, "spec.parentRefs"},
		"a listener":        {parent(func(p *gatewayv1.ParentReference) { p.SectionName = new(gatewayv1.SectionName("api")) }), "spec.parentRefs[0].sectionName"},
		"a port":            {parent(func(p *gatewayv1.ParentReference) { p.Port = new(gatewayv1.PortNumber(443)) }), "spec.parentRefs[0].port"},
		"no host name":      {func(s *gatewayv1.HTTPRouteSpec) { s.Hostnames = nil }, "spec.hostnames"},
		"17 host names":     {func(s *gatewayv1.HTTPRouteSpec) { s.Hostnames = slices.Repeat(s.Hostnames, 17) }, "spec.hostnames"},
		"another cluster":   {func(s *gatewayv1.HTTPRouteSpec) { s.Hostnames = append(s.Hostnames, "web--other."+routeDomain) }, "spec.hostnames[1]"},
		"a wildcard":        {func(s *gatewayv1.HTTPRouteSpec) { s.Hostnames[0] = "*." + routeDomain }, "spec.hostnames[0]"},
		"an address":        {func(s *gatewayv1.HTTPRouteSpec) { s.Hostnames[0] = "192.0.2.1" }, "spec.hostnames[0]"},
		"a path pattern":    {match(gatewayv1.HTTPRouteMatch{Path: &gatewayv1.HTTPPathMatch{Type: new(gatewayv1.PathMatchRegularExpression)}}), "spec.rules[0].matches[0].path.type"},
		"a header pattern":  {match(gatewayv1.HTTPRouteMatch{Headers: []gatewayv1.HTTPHeaderMatch{{Type: new(gatewayv1.HeaderMatchRegularExpression)}}}), "spec.rules[0].matches[0].headers[0].type"},
		"a query pattern":   {match(gatewayv1.HTTPRouteMatch{QueryParams: []gatewayv1.HTTPQueryParamMatch{{Type: new(gatewayv1.QueryParamMatchRegularExpression)}}}), "spec.rules[0].matches[0].queryParams[0].type"},
		"a mirror":          {filter(gatewayv1.HTTPRouteFilter{Type: gatewayv1.HTTPRouteFilterRequestMirror}), "spec.rules[0].filters[0].type"},
		"an extension":      {filter(gatewayv1.HTTPRouteFilter{Type: gatewayv1.HTTPRouteFilterExtensionRef}), "spec.rules[0].filters[0].type"},
		"CORS":              {filter(gatewayv1.HTTPRouteFilter{Type: gatewayv1.HTTPRouteFilterCORS}), "spec.rules[0].filters[0].type"},
		"external auth":     {filter(gatewayv1.HTTPRouteFilter{Type: gatewayv1.HTTPRouteFilterExternalAuth}), "spec.rules[0].filters[0].type"},
		"an unknown filter": {filter(gatewayv1.HTTPRouteFilter{Type: "Later"}), "spec.rules[0].filters[0].type"},
		"a mirror under another type": {filter(gatewayv1.HTTPRouteFilter{Type: gatewayv1.HTTPRouteFilterURLRewrite, RequestMirror: &gatewayv1.HTTPRequestMirrorFilter{}}),
			"spec.rules[0].filters[0].requestMirror"},
		"another namespace": {backend(func(b *gatewayv1.HTTPBackendRef) { b.Namespace = new(gatewayv1.Namespace("other")) }), "spec.rules[0].backendRefs[0].namespace"},
		"another group":     {backend(func(b *gatewayv1.HTTPBackendRef) { b.Group = new(gatewayv1.Group("example.com")) }), "spec.rules[0].backendRefs[0].group"},
		"another kind":      {backend(func(b *gatewayv1.HTTPBackendRef) { b.Kind = new(gatewayv1.Kind("Pod")) }), "spec.rules[0].backendRefs[0].kind"},
		"no port":           {backend(func(b *gatewayv1.HTTPBackendRef) { b.Port = nil }), "spec.rules[0].backendRefs[0].port"},
		"a strange name":    {backend(func(b *gatewayv1.HTTPBackendRef) { b.Name = "../web" }), "spec.rules[0].backendRefs[0].name"},
		"a filter on a backend": {backend(func(b *gatewayv1.HTTPBackendRef) {
			b.Filters = []gatewayv1.HTTPRouteFilter{{Type: gatewayv1.HTTPRouteFilterRequestHeaderModifier}}
		}), "spec.rules[0].backendRefs[0].filters"},
		"64 KiB": {func(s *gatewayv1.HTTPRouteSpec) {
			header := gatewayv1.HTTPHeader{Name: "x", Value: strings.Repeat("v", 4096)}
			s.Rules[0].Filters = []gatewayv1.HTTPRouteFilter{{Type: gatewayv1.HTTPRouteFilterRequestHeaderModifier, RequestHeaderModifier: &gatewayv1.HTTPHeaderFilter{Set: slices.Repeat([]gatewayv1.HTTPHeader{header}, 16)}}}
		}, "spec"},
		"a retry": {func(s *gatewayv1.HTTPRouteSpec) { s.Rules[0].Retry = &gatewayv1.HTTPRouteRetry{} }, "spec.rules[0].retry"},
	} {
		host, _, problems := HTTPRoute(virtualRoute(t, routeSpec(c.change)), routeOptions())
		if host != nil || !slices.Equal(paths(problems), []string{c.want}) {
			t.Errorf("%s: %v", name, problems)
		}
	}
}

// TestRouteFieldsOfALaterVersion plays a developer who has replaced the definition of the kind.
func TestRouteFieldsOfALaterVersion(t *testing.T) {
	for name, c := range map[string]struct {
		change func(spec map[string]any)
		want   []string
	}{
		"in the spec":  {func(s map[string]any) { s["later"] = map[string]any{} }, []string{"spec.later"}},
		"in a rule":    {func(s map[string]any) { s["rules"].([]any)[0].(map[string]any)["later"] = "x" }, []string{"spec.rules[0].later"}},
		"in uppercase": {func(s map[string]any) { s["Hostnames"] = []any{"*"} }, []string{"spec.Hostnames"}},
		"another type": {func(s map[string]any) { s["rules"] = "x" }, []string{"spec"}},
	} {
		route := virtualRoute(t, routeSpec(nil))
		c.change(route.Object["spec"].(map[string]any))
		host, _, problems := HTTPRoute(route, routeOptions())
		if got := paths(problems); host != nil || !slices.Equal(got, c.want) {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// TestEveryRouteFieldHasADecision does for HTTPRouteSpec what TestEveryFieldHasADecision does for PodSpec.
func TestEveryRouteFieldHasADecision(t *testing.T) {
	// A filter and a backend are refused without the fields that belong to them, whatever else they have.
	complete := func(s *gatewayv1.HTTPRouteSpec) {
		filters := func(list []gatewayv1.HTTPRouteFilter) {
			for i := range list {
				f := &list[i]
				switch {
				case f.Type != "":
				case f.RequestRedirect != nil:
					f.Type = gatewayv1.HTTPRouteFilterRequestRedirect
				case f.URLRewrite != nil:
					f.Type = gatewayv1.HTTPRouteFilterURLRewrite
				case f.ResponseHeaderModifier != nil:
					f.Type = gatewayv1.HTTPRouteFilterResponseHeaderModifier
				default:
					f.Type = gatewayv1.HTTPRouteFilterRequestHeaderModifier
				}
			}
		}
		for i := range s.Rules {
			filters(s.Rules[i].Filters)
			for j := range s.Rules[i].BackendRefs {
				b := &s.Rules[i].BackendRefs[j]
				filters(b.Filters)
				if b.Name == "" {
					b.Name = "web"
				}
				if b.Port == nil {
					b.Port = new(gatewayv1.PortNumber(80))
				}
			}
		}
	}
	base := func(steps []step) gatewayv1.HTTPRouteSpec {
		spec := routeSpec(func(s *gatewayv1.HTTPRouteSpec) { s.Rules = nil })
		if len(steps) > 0 && !set(reflect.ValueOf(&spec).Elem(), steps) {
			t.Errorf("%v: cannot set", steps)
		}
		complete(&spec)
		return spec
	}
	var lines []string
	walk(reflect.TypeFor[gatewayv1.HTTPRouteSpec](), "spec", nil, func(path string, steps []step) {
		spec := base(steps)
		got, _, problems := HTTPRoute(virtualRoute(t, spec), routeOptions())
		parent, _, _ := HTTPRoute(virtualRoute(t, base(steps[:len(steps)-1])), routeOptions())
		for _, p := range problems {
			if named := FieldPath(&gatewayv1.HTTPRoute{}, p.Field); named != p.Field {
				t.Errorf("%s is refused as %s, and a warning would say %s", path, p.Field, named)
			}
		}
		outcome := "translated"
		switch {
		case len(problems) > 0:
			outcome = "rejected"
		case got == nil:
			outcome = "for another Gateway"
		case equality.Semantic.DeepEqual(got, parent) && !equality.Semantic.DeepEqual(spec, base(steps[:len(steps)-1])):
			t.Errorf("%s is ignored without an error", path)
		}
		lines = append(lines, outcome+" "+path)
	})
	slices.Sort(lines)
	got := strings.Join(lines, "\n") + "\n"
	const file = "testdata/httproutespec.golden"
	if *update {
		if err := os.WriteFile(file, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Error("the handling of HTTPRouteSpec fields changed; review and run: go test ./internal/translate -update")
	}
}

func TestOwnsHostname(t *testing.T) {
	long := strings.Repeat("x", 57)
	for hostname, want := range map[string]bool{
		"demo.apps.example.com":               true,
		"web--demo.apps.example.com":          true,
		"a--b--demo.apps.example.com":         true,
		"web-demo.apps.example.com":           false,
		"web---demo.apps.example.com":         false,
		"--demo.apps.example.com":             false,
		"-a--demo.apps.example.com":           false,
		"a.demo.apps.example.com":             false,
		"a.web--demo.apps.example.com":        false,
		"demo--web.apps.example.com":          false,
		"demo2.apps.example.com":              false,
		"xn--demo.apps.example.com":           false,
		"xn--a--demo.apps.example.com":        false,
		"Web--demo.apps.example.com":          false,
		"*.apps.example.com":                  false,
		"*--demo.apps.example.com":            false,
		"apps.example.com":                    false,
		"demoxapps.example.com":               false,
		"demo.apps.example.com.":              false,
		"demo.apps.example.org":               false,
		"":                                    false,
		long + "--demo.apps.example.com":      true,
		long + "x--demo.apps.example.com":     false,
		"demo.other.example.com":              false,
		"web--demo.apps.example.com\n.x":      false,
		"demo.apps.example.com.evil.example":  false,
		"web--demo.apps.example.com:443":      false,
		"web--demo.apps.example.com/apps":     false,
		"web--demo.apps.example.com.example.": false,
	} {
		if got := OwnsHostname(hostname, "demo", routeDomain); got != want {
			t.Errorf("%q: %t", hostname, got)
		}
	}
	for _, c := range [][3]string{{".apps.example.com", "", routeDomain}, {"demo.", "demo", ""}, {"demo", "demo", ""}} {
		if OwnsHostname(c[0], c[1], c[2]) {
			t.Errorf("%q", c)
		}
	}
}

// words returns every text of up to n characters.
func words(alphabet string, n int) []string {
	out, last := []string{}, []string{""}
	for range n {
		var next []string
		for _, w := range last {
			for _, c := range alphabet {
				next = append(next, w+string(c))
			}
		}
		out, last = append(out, next...), next
	}
	return out
}

// TestNoHostnameBelongsToTwoClusters searches all short names. The first alphabet has every way to place hyphens, the
// second one adds what a browser shows as other characters.
func TestNoHostnameBelongsToTwoClusters(t *testing.T) {
	valid := func(name string) bool {
		return !strings.Contains(name, "--") && !strings.HasPrefix(name, "-") && !strings.HasSuffix(name, "-")
	}
	for alphabet, length := range map[string]int{"a-": 13, "ab-": 8, "xn-": 8} {
		var clusters []string
		for _, w := range words(alphabet, length-1) {
			if valid(w) {
				clusters = append(clusters, w)
			}
		}
		owned := 0
		for _, w := range words(alphabet, length) {
			owners := 0
			// Only a cluster whose name ends the word can own it.
			for i := range w {
				if valid(w[i:]) && OwnsHostname(w+"."+routeDomain, w[i:], routeDomain) {
					owners++
				}
			}
			if owners > 1 {
				t.Errorf("%s has %d owners", w, owners)
			}
			if owners > 0 && strings.HasPrefix(w, "xn--") {
				t.Errorf("%s is owned", w)
			}
			owned += owners
		}
		if owned < len(clusters) {
			t.Errorf("%d clusters and %d owned names", len(clusters), owned)
		}
		// The shortcut above against the whole product, for shorter words.
		for _, w := range words(alphabet, 6) {
			owners := 0
			for _, cluster := range clusters {
				if len(cluster) <= 6 && OwnsHostname(w+"."+routeDomain, cluster, routeDomain) {
					owners++
				}
			}
			if owners > 1 {
				t.Errorf("%s has %d owners", w, owners)
			}
		}
	}
}
