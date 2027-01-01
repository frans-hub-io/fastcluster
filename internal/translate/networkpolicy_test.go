// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package translate

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/frans-hub-io/fastcluster/api/v1beta1"
	"github.com/frans-hub-io/fastcluster/internal/names"
)

func policyOptions() Options {
	server := func(component string, port int32) SystemPod {
		return SystemPod{Port: port, Peer: networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: "vc-a-system"}},
			PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{names.LabelComponent: component}},
		}}
	}
	opts := options()
	opts.OwnerLabels = map[string]string{names.LabelClusterUID: "uid-a"}
	for _, block := range Internet() {
		opts.Egress = append(opts.Egress, Allowance{IPBlock: block})
	}
	opts.APIServer, opts.DNS = server("apiserver", 6443), server("coredns", 5353)
	return opts
}

var virtualNamespaces = []corev1.Namespace{
	{ObjectMeta: metav1.ObjectMeta{Name: "shop", Labels: map[string]string{corev1.LabelMetadataName: "shop", "team": "web"}}},
	{ObjectMeta: metav1.ObjectMeta{Name: "bank", Labels: map[string]string{corev1.LabelMetadataName: "bank", "team": "web"}}},
	{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", Labels: map[string]string{corev1.LabelMetadataName: "kube-system"}}},
}

func translatePolicy(t *testing.T, spec networkingv1.NetworkPolicySpec) (networkingv1.NetworkPolicySpec, []string) {
	t.Helper()
	virtual := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "p", UID: "u"}, Spec: spec}
	host, problems := NetworkPolicy(virtual, virtualNamespaces, policyOptions())
	var refused []string
	for _, p := range problems {
		refused = append(refused, p.Field)
	}
	checkNarrow(t, host.Spec)
	return host.Spec, refused
}

// checkNarrow holds for every translated policy: it allows nothing that the host isolation does not.
func checkNarrow(t *testing.T, spec networkingv1.NetworkPolicySpec) {
	t.Helper()
	opts := policyOptions()
	cluster := func(s *metav1.LabelSelector) bool { return s != nil && s.MatchLabels[names.LabelClusterUID] == "uid-a" }
	if !cluster(&spec.PodSelector) {
		t.Error("the policy can select Pods of another cluster")
	}
	system := func(p networkingv1.NetworkPolicyPeer, component string) bool {
		return p.NamespaceSelector.MatchLabels[corev1.LabelMetadataName] == "vc-a-system" && p.PodSelector.MatchLabels[names.LabelComponent] == component
	}
	for _, rule := range spec.Ingress {
		if len(rule.From) == 0 {
			t.Error("an ingress rule without peers allows everything")
		}
		for _, p := range rule.From {
			if p.IPBlock != nil || p.NamespaceSelector == nil && !cluster(p.PodSelector) || p.NamespaceSelector != nil && !system(p, "apiserver") {
				t.Errorf("ingress peer %+v", p)
			}
		}
	}
	for _, rule := range spec.Egress {
		if len(rule.To) == 0 {
			t.Error("an egress rule without peers allows everything")
		}
		for _, p := range rule.To {
			switch {
			case p.IPBlock != nil:
				for _, inside := range []string{"10.0.0.1", "10.96.0.1", "100.64.0.1", "169.254.169.254", "172.16.0.1", "172.31.255.255", "192.168.0.1", "fc00::1", "fdff::1", "fe80::1"} {
					if contains(*p.IPBlock, inside) {
						t.Errorf("%s is open through %+v", inside, p.IPBlock)
					}
				}
			case p.NamespaceSelector != nil:
				port := map[bool]int32{true: opts.APIServer.Port, false: opts.DNS.Port}[system(p, "apiserver")]
				if !system(p, "apiserver") && !system(p, "coredns") || len(rule.Ports) == 0 {
					t.Errorf("egress peer %+v, ports %v", p, rule.Ports)
				}
				for _, open := range rule.Ports {
					if open.Port == nil || open.Port.IntVal != port || open.EndPort != nil {
						t.Errorf("system port %+v", open)
					}
				}
			case !cluster(p.PodSelector):
				t.Errorf("egress peer %+v", p)
			}
		}
	}
}

func describe(spec networkingv1.NetworkPolicySpec) string {
	var out []string
	peers := func(direction string, list []networkingv1.NetworkPolicyPeer) {
		for _, p := range list {
			switch {
			case p.IPBlock != nil:
				out = append(out, direction+" "+p.IPBlock.CIDR)
			case p.NamespaceSelector != nil:
				out = append(out, direction+" "+p.PodSelector.MatchLabels[names.LabelComponent])
			default:
				where := "all"
				for _, e := range p.PodSelector.MatchExpressions {
					if e.Key == LabelNamespace {
						where = ""
						for _, ns := range virtualNamespaces {
							if slices.Contains(e.Values, NamespaceHash(ns.Name)) {
								where += "+" + ns.Name
							}
						}
					}
				}
				if p.PodSelector.MatchLabels[LabelKey("app")] != "" {
					where += "/app"
				}
				out = append(out, direction+" pods:"+where)
			}
		}
	}
	for _, r := range spec.Ingress {
		peers("from", r.From)
	}
	for _, r := range spec.Egress {
		peers("to", r.To)
	}
	return strings.Join(out, ", ")
}

func TestNetworkPolicy(t *testing.T) {
	app := &metav1.LabelSelector{MatchLabels: map[string]string{"app": "db"}}
	all := &metav1.LabelSelector{}
	team := func(value string) *metav1.LabelSelector {
		return &metav1.LabelSelector{MatchLabels: map[string]string{"team": value}}
	}
	named := func(name string) *metav1.LabelSelector {
		return &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: name}}
	}
	port := func(protocol corev1.Protocol, number int32) []networkingv1.NetworkPolicyPort {
		return []networkingv1.NetworkPolicyPort{{Protocol: &protocol, Port: new(intstr.FromInt32(number))}}
	}
	block := func(cidr string, except ...string) []networkingv1.NetworkPolicyPeer {
		return []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: cidr, Except: except}}}
	}
	ingress := func(from []networkingv1.NetworkPolicyPeer, ports []networkingv1.NetworkPolicyPort) networkingv1.NetworkPolicySpec {
		return networkingv1.NetworkPolicySpec{PolicyTypes: []networkingv1.PolicyType{"Ingress"}, Ingress: []networkingv1.NetworkPolicyIngressRule{{From: from, Ports: ports}}}
	}
	egress := func(to []networkingv1.NetworkPolicyPeer, ports []networkingv1.NetworkPolicyPort) networkingv1.NetworkPolicySpec {
		return networkingv1.NetworkPolicySpec{PolicyTypes: []networkingv1.PolicyType{"Egress"}, Egress: []networkingv1.NetworkPolicyEgressRule{{To: to, Ports: ports}}}
	}
	for name, c := range map[string]struct {
		spec    networkingv1.NetworkPolicySpec
		want    string
		refused string
	}{
		"deny all":                   {networkingv1.NetworkPolicySpec{PolicyTypes: []networkingv1.PolicyType{"Ingress", "Egress"}}, "", ""},
		"from anywhere":              {ingress(nil, nil), "from pods:all, from apiserver", ""},
		"from own namespace":         {ingress([]networkingv1.NetworkPolicyPeer{{PodSelector: app}}, nil), "from pods:+shop/app", ""},
		"from team":                  {ingress([]networkingv1.NetworkPolicyPeer{{NamespaceSelector: team("web")}}, nil), "from pods:+shop+bank", ""},
		"from all namespaces":        {ingress([]networkingv1.NetworkPolicyPeer{{NamespaceSelector: all, PodSelector: app}}, nil), "from pods:all/app", ""},
		"from no namespace":          {ingress([]networkingv1.NetworkPolicyPeer{{NamespaceSelector: team("none")}}, nil), "", ""},
		"from outside":               {ingress(block("203.0.113.0/24"), nil), "", "spec.ingress[0].from[0].ipBlock"},
		"from everywhere":            {ingress(block("0.0.0.0/0"), nil), "from apiserver", "spec.ingress[0].from[0].ipBlock"},
		"from the API address":       {ingress(block("198.51.100.1/32"), nil), "from apiserver", ""},
		"to anywhere":                {egress(nil, nil), "to pods:all, to 0.0.0.0/0, to 2000::/3, to apiserver, to coredns", ""},
		"to anywhere on 80":          {egress(nil, port("TCP", 80)), "to pods:all, to 0.0.0.0/0, to 2000::/3", ""},
		"to anywhere on 443":         {egress(nil, port("TCP", 443)), "to pods:all, to 0.0.0.0/0, to 2000::/3, to apiserver", ""},
		"to anywhere for DNS":        {egress(nil, port("UDP", 53)), "to pods:all, to 0.0.0.0/0, to 2000::/3, to coredns", ""},
		"to DNS":                     {egress([]networkingv1.NetworkPolicyPeer{{NamespaceSelector: named("kube-system"), PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"k8s-app": "kube-dns"}}}}, port("UDP", 53)), "to pods:+kube-system, to coredns", ""},
		"to own namespace":           {egress([]networkingv1.NetworkPolicyPeer{{PodSelector: all}}, nil), "to pods:+shop", ""},
		"to the internet":            {egress(block("0.0.0.0/0", "10.0.0.0/8", "172.0.0.0/8"), nil), "to 0.0.0.0/0, to apiserver", ""},
		"to a public block":          {egress(block("203.0.113.0/24"), nil), "to 203.0.113.0/24", ""},
		"to the API address":         {egress(block("198.51.100.1/32"), port("TCP", 443)), "to 198.51.100.1/32, to apiserver", ""},
		"to a private block":         {egress(block("10.1.0.0/16"), nil), "", "spec.egress[0].to[0].ipBlock"},
		"to the whole private range": {egress(block("10.0.0.0/8"), nil), "", "spec.egress[0].to[0].ipBlock"},
		"to node metadata":           {egress(block("169.254.169.254/32"), nil), "", "spec.egress[0].to[0].ipBlock"},
		"to a private IPv6 block":    {egress(block("fd00::/8"), nil), "", "spec.egress[0].to[0].ipBlock"},
	} {
		t.Run(name, func(t *testing.T) {
			got, refused := translatePolicy(t, c.spec)
			if d := describe(got); d != c.want {
				t.Errorf("got %q, want %q", d, c.want)
			}
			if r := strings.Join(refused, ","); r != c.refused {
				t.Errorf("refused %q, want %q", r, c.refused)
			}
			if !slices.Equal(got.PolicyTypes, c.spec.PolicyTypes) {
				t.Errorf("types %v", got.PolicyTypes)
			}
		})
	}
}

func TestPrivateAPIAddress(t *testing.T) {
	opts := policyOptions()
	opts.APIAddress = "10.96.0.20"
	policy := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "p"}, Spec: networkingv1.NetworkPolicySpec{
		Egress: []networkingv1.NetworkPolicyEgressRule{{To: []networkingv1.NetworkPolicyPeer{
			{IPBlock: &networkingv1.IPBlock{CIDR: "10.96.0.20/32"}}, {IPBlock: &networkingv1.IPBlock{CIDR: "10.96.0.0/16"}},
		}}},
	}}
	host, problems := NetworkPolicy(policy, nil, opts)
	checkNarrow(t, host.Spec)
	if d := describe(host.Spec); d != "to apiserver" || len(problems) != 1 || problems[0].Field != "spec.egress[0].to[1].ipBlock" {
		t.Errorf("%q, %v", d, problems)
	}
}

func TestIntersect(t *testing.T) {
	block := func(cidr string, except ...string) networkingv1.IPBlock {
		return networkingv1.IPBlock{CIDR: cidr, Except: except}
	}
	for name, c := range map[string]struct {
		a, b networkingv1.IPBlock
		want *networkingv1.IPBlock
	}{
		"narrower":          {block("203.0.113.0/24"), block("0.0.0.0/0", "10.0.0.0/8"), new(block("203.0.113.0/24"))},
		"wider":             {block("0.0.0.0/0"), block("203.0.113.0/24", "203.0.113.8/29"), new(block("203.0.113.0/24", "203.0.113.8/29"))},
		"both exceptions":   {block("0.0.0.0/0", "8.0.0.0/8"), block("0.0.0.0/0", "10.0.0.0/8"), new(block("0.0.0.0/0", "8.0.0.0/8", "10.0.0.0/8"))},
		"nested exceptions": {block("0.0.0.0/0", "10.1.0.0/16"), block("0.0.0.0/0", "10.0.0.0/8"), new(block("0.0.0.0/0", "10.0.0.0/8"))},
		"inside exception":  {block("10.1.0.0/16"), block("0.0.0.0/0", "10.0.0.0/8"), nil},
		"apart":             {block("203.0.113.0/24"), block("198.51.100.0/24"), nil},
		"other family":      {block("0.0.0.0/0"), block("::/0"), nil},
		"same":              {block("203.0.113.0/24"), block("203.0.113.0/24"), new(block("203.0.113.0/24"))},
		"exception is all":  {block("203.0.113.0/24", "203.0.113.0/24"), block("0.0.0.0/0"), nil},
		"exception outside": {block("203.0.113.0/24"), block("0.0.0.0/0", "10.0.0.0/8"), new(block("203.0.113.0/24"))},
		"host bits":         {block("10.1.2.3/8", "10.2.3.4/16"), block("10.0.0.0/8"), new(block("10.0.0.0/8", "10.2.0.0/16"))},
		"mapped address":    {block("::ffff:a00:0/104"), block("::/0", "fc00::/7"), nil},
		"mapped exception":  {block("::/0", "::ffff:a00:0/104"), block("::/0"), nil},
		"broken exception":  {block("203.0.113.0/24", "x"), block("0.0.0.0/0"), nil},
		"node in a range":   {block("10.1.0.7/32"), block("10.0.0.0/8", "10.1.0.0/16"), nil},
		"around the nodes":  {block("0.0.0.0/0"), block("10.0.0.0/8", "10.1.0.0/16"), new(block("10.0.0.0/8", "10.1.0.0/16"))},
		"part of the nodes": {block("10.1.0.0/12"), block("10.0.0.0/8", "10.1.0.0/16"), new(block("10.0.0.0/12", "10.1.0.0/16"))},
	} {
		for _, got := range []*networkingv1.IPBlock{Intersect(c.a, c.b), Intersect(c.b, c.a)} {
			if got != nil {
				slices.Sort(got.Except)
			}
			if c.want != nil {
				slices.Sort(c.want.Except)
			}
			if !equality.Semantic.DeepEqual(got, c.want) {
				t.Errorf("%s: got %+v, want %+v", name, got, c.want)
			}
		}
	}
}

// TestEgressIsOneParameter narrows the allowance and expects every translated rule to follow.
func TestEgressIsOneParameter(t *testing.T) {
	opts := policyOptions()
	opts.Egress = []Allowance{{IPBlock: networkingv1.IPBlock{CIDR: "203.0.113.0/24"}}}
	rule := func(to ...networkingv1.NetworkPolicyPeer) string {
		p := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "p"}, Spec: networkingv1.NetworkPolicySpec{
			Egress: []networkingv1.NetworkPolicyEgressRule{{To: to, Ports: []networkingv1.NetworkPolicyPort{{Port: new(intstr.FromInt32(80))}}}},
		}}
		host, _ := NetworkPolicy(p, nil, opts)
		return describe(host.Spec)
	}
	if got := rule(networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0"}}); got != "to 203.0.113.0/24" {
		t.Error(got)
	}
	if got := rule(); got != "to pods:all, to 203.0.113.0/24" {
		t.Error(got)
	}
}

func TestIntersectPorts(t *testing.T) {
	entry := func(protocol corev1.Protocol, first, last int32) v1beta1.EgressPort {
		return v1beta1.EgressPort{Protocol: protocol, Port: first, EndPort: &last}
	}
	number := func(protocol corev1.Protocol, first, last int32) networkingv1.NetworkPolicyPort {
		p := networkingv1.NetworkPolicyPort{Protocol: &protocol, Port: new(intstr.FromInt32(first))}
		if last > first {
			p.EndPort = &last
		}
		return p
	}
	named := networkingv1.NetworkPolicyPort{Protocol: new(corev1.ProtocolTCP), Port: new(intstr.FromString("https"))}
	web, sql := entry("TCP", 8000, 8099), entry("TCP", 5432, 5432)
	type ports = []networkingv1.NetworkPolicyPort
	for name, c := range map[string]struct {
		virtual ports
		allowed []v1beta1.EgressPort
		want    ports
		some    bool
	}{
		"every port of both":   {nil, nil, nil, true},
		"every port, limited":  {nil, []v1beta1.EgressPort{sql, web}, ports{number("TCP", 5432, 0), number("TCP", 8000, 8099)}, true},
		"no limit":             {ports{number("SCTP", 1, 0)}, nil, ports{number("SCTP", 1, 0)}, true},
		"name without a limit": {ports{named}, nil, ports{named}, true},
		"name":                 {ports{named}, []v1beta1.EgressPort{entry("TCP", 1, 65535)}, nil, false},
		"inside":               {ports{number("TCP", 8010, 8020)}, []v1beta1.EgressPort{web}, ports{number("TCP", 8010, 8020)}, true},
		"around":               {ports{number("TCP", 1, 65535)}, []v1beta1.EgressPort{web}, ports{number("TCP", 8000, 8099)}, true},
		"over the start":       {ports{number("TCP", 7000, 8000)}, []v1beta1.EgressPort{web}, ports{number("TCP", 8000, 0)}, true},
		"over the end":         {ports{number("TCP", 8099, 9000)}, []v1beta1.EgressPort{web}, ports{number("TCP", 8099, 0)}, true},
		"next to it":           {ports{number("TCP", 8100, 9000), number("TCP", 7999, 0)}, []v1beta1.EgressPort{web}, nil, false},
		"other protocol":       {ports{number("UDP", 5432, 0)}, []v1beta1.EgressPort{sql}, nil, false},
		"all of a protocol":    {ports{{Protocol: new(corev1.ProtocolUDP)}}, []v1beta1.EgressPort{sql, entry("UDP", 53, 53)}, ports{number("UDP", 53, 0)}, true},
		"no protocol is TCP":   {ports{{Port: new(intstr.FromInt32(5432))}}, []v1beta1.EgressPort{sql, entry("UDP", 5432, 5432)}, ports{number("TCP", 5432, 0)}, true},
		"backwards":            {ports{{Port: new(intstr.FromInt32(8099)), EndPort: new(int32(8000))}}, []v1beta1.EgressPort{web}, nil, false},
	} {
		got, some := intersectPorts(c.virtual, c.allowed)
		if some != c.some || !equality.Semantic.DeepEqual(got, c.want) {
			t.Errorf("%s: got %+v %v, want %+v %v", name, got, some, c.want, c.some)
		}
	}
}

func TestLargePoliciesOpenNothing(t *testing.T) {
	build := func(peers int, selected string) *networkingv1.NetworkPolicy {
		p := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "p"}}
		p.Spec.PodSelector.MatchLabels = map[string]string{"app": "web"}
		if selected != "" {
			p.Spec.PodSelector.MatchExpressions = []metav1.LabelSelectorRequirement{{Key: "app", Operator: metav1.LabelSelectorOpIn, Values: slices.Repeat([]string{selected}, 20000)}}
		}
		for range peers {
			p.Spec.Ingress = append(p.Spec.Ingress, networkingv1.NetworkPolicyIngressRule{From: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}}})
		}
		return p
	}
	for name, c := range map[string]struct {
		policy *networkingv1.NetworkPolicy
		large  bool
	}{"100 rules": {build(100, ""), false}, "7000 rules": {build(7000, ""), true}, "a large selector": {build(1, "x"), true}} {
		host, problems := NetworkPolicy(c.policy, nil, options())
		data, err := json.Marshal(host.Spec)
		if err != nil || len(data) > maxSpec {
			t.Errorf("%s: %d bytes on the host, %v", name, len(data), err)
		}
		if closed := len(host.Spec.Ingress) == 0; closed != c.large || (len(problems) == 1 && problems[0].Field == "spec" && problems[0].Detail == tooLargeText) != c.large {
			t.Errorf("%s: %d rules, %v", name, len(host.Spec.Ingress), problems)
		}
	}
}

func TestLongListsOfAddressesFit(t *testing.T) {
	rule := networkingv1.NetworkPolicyEgressRule{}
	for i := range 20 {
		rule.Ports = append(rule.Ports, networkingv1.NetworkPolicyPort{Protocol: new(corev1.ProtocolTCP), Port: new(intstr.FromInt32(int32(8000 + i)))})
	}
	for i := range 100 {
		rule.To = append(rule.To, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: fmt.Sprintf("203.0.%d.0/24", i)}})
	}
	got, refused := translatePolicy(t, networkingv1.NetworkPolicySpec{Egress: []networkingv1.NetworkPolicyEgressRule{rule}})
	if len(refused) > 0 || len(got.Egress) != 1 || !equality.Semantic.DeepEqual(got.Egress[0], rule) {
		t.Errorf("refused %v, %d rules", refused, len(got.Egress))
	}
}

func TestServiceWithoutSelectorSelectsNoPod(t *testing.T) {
	host, _ := Service(&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "s"}}, options())
	virtual := pod(func(p *corev1.Pod) { p.Labels[labelNoPods] = "true" })
	if _, ok := mustTranslate(t, virtual).Host.Labels[labelNoPods]; ok || host.Spec.Selector[labelNoPods] == "" {
		t.Errorf("selector %v", host.Spec.Selector)
	}
}

func TestIsolation(t *testing.T) {
	policy := func(namespace, app string, types ...networkingv1.PolicyType) networkingv1.NetworkPolicy {
		return networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: namespace}, Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": app}}, PolicyTypes: types,
		}}
	}
	for name, c := range map[string]struct {
		policies        []networkingv1.NetworkPolicy
		ingress, egress bool
	}{
		"none":            {nil, false, false},
		"other namespace": {[]networkingv1.NetworkPolicy{policy("bank", "web", "Ingress")}, false, false},
		"other label":     {[]networkingv1.NetworkPolicy{policy("shop", "db", "Ingress")}, false, false},
		"ingress":         {[]networkingv1.NetworkPolicy{policy("shop", "web", "Ingress")}, true, false},
		"two policies":    {[]networkingv1.NetworkPolicy{policy("shop", "web", "Ingress"), policy("shop", "web", "Egress")}, true, true},
	} {
		if in, out := Isolation(pod(nil), c.policies); in != c.ingress || out != c.egress {
			t.Errorf("%s: %v %v", name, in, out)
		}
	}
	// The developer cannot write the labels.
	host := mustTranslate(t, pod(func(p *corev1.Pod) { p.Labels[LabelIsolatedEgress] = "true" })).Host
	if _, ok := host.Labels[LabelIsolatedEgress]; ok {
		t.Error("a virtual label reached the host under its own name")
	}
}

func TestEndpointSlice(t *testing.T) {
	virtual := &discoveryv1.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Namespace: "shop", Name: "db-1", UID: "u", Labels: map[string]string{discoveryv1.LabelManagedBy: "x"}},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Name: new("sql"), Port: new(int32(5432))}},
		Endpoints: []discoveryv1.Endpoint{
			{Addresses: []string{"198.51.100.7"}, NodeName: new("forged"), Hostname: new("h"), TargetRef: &corev1.ObjectReference{Name: "x"}},
			{Addresses: []string{"198.51.100.8"}},
		},
	}
	host, refused := EndpointSlice(virtual, "db", func(address string) *corev1.Pod {
		if address != "198.51.100.7" {
			return nil
		}
		return &corev1.Pod{Spec: corev1.PodSpec{NodeName: "host-1"}}
	}, options())
	if !slices.Equal(refused, []string{"198.51.100.8"}) || len(host.Endpoints) != 1 || *host.Endpoints[0].NodeName != "host-1" || host.Endpoints[0].TargetRef != nil {
		t.Errorf("refused %v, endpoints %+v", refused, host.Endpoints)
	}
	if host.Labels[discoveryv1.LabelServiceName] != ServiceName("shop", "db", false) || host.Labels[discoveryv1.LabelManagedBy] != SliceManager {
		t.Errorf("labels %v", host.Labels)
	}
}

func TestTranslateRunning(t *testing.T) {
	good := corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debug", Image: "example.com/debug"}}
	bad := *good.DeepCopy()
	bad.Name, bad.SecurityContext = "root", &corev1.SecurityContext{Privileged: new(true)}
	running := pod(func(p *corev1.Pod) { p.Spec.EphemeralContainers = []corev1.EphemeralContainer{bad, good} })
	out, refused, errs := TranslateRunning(running, options())
	if len(errs) > 0 || len(out.Ephemeral) != 1 || out.Ephemeral[0].Name != "debug" {
		t.Fatalf("%v %+v", errs, out)
	}
	if len(refused) != 1 || !strings.Contains(refused[0], `"root"`) || !strings.Contains(refused[0], "privileged") {
		t.Errorf("refused %v", refused)
	}
}

func TestFollow(t *testing.T) {
	virtual := pod(func(p *corev1.Pod) {
		p.Labels["old"] = "x"
		p.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "APP", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.labels['app']"}}}}
	})
	host := mustTranslate(t, virtual).Host
	host.Labels[LabelIsolatedIngress] = "true"
	host.Labels["mesh.example.com/injected"] = "yes"
	host.Spec.Containers[0].TerminationMessagePath = "/set/by/an/older/version"
	host.Spec.Containers = append(host.Spec.Containers, corev1.Container{Name: "mesh", Image: "example.com/mesh"})

	delete(virtual.Labels, "old")
	virtual.Labels["app"] = "shop"
	virtual.Spec.Containers[0].Image = "example.com/web:2"
	virtual.Spec.ActiveDeadlineSeconds = new(int64(60))
	got := Follow(Relabel(host, virtual, options()), mustTranslate(t, virtual).Host)
	Isolate(got, false, false)

	want := host.DeepCopy()
	delete(want.Labels, LabelKey("old"))
	delete(want.Labels, LabelIsolatedIngress)
	want.Labels[LabelKey("app")] = "shop"
	want.Annotations[downwardPrefix+hash("metadata.labels['app']")] = "shop"
	want.Spec.Containers[0].Image = "example.com/web:2"
	want.Spec.ActiveDeadlineSeconds = new(int64(60))
	if !equality.Semantic.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

// TestNoRuleHasAllIPv6 keeps ::/0 out of the host: a network plugin without IPv6 can take it for every address.
func TestNoRuleHasAllIPv6(t *testing.T) {
	for _, block := range Internet() {
		if block.CIDR == "::/0" {
			t.Errorf("%+v", block)
		}
	}
	for name, rule := range map[string]networkingv1.NetworkPolicyEgressRule{
		"to anywhere": {},
		"to all IPv6": {To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "::/0"}}}},
	} {
		host, _ := translatePolicy(t, networkingv1.NetworkPolicySpec{Egress: []networkingv1.NetworkPolicyEgressRule{rule}})
		if d := describe(host); strings.Contains(d, "::/0") || !strings.Contains(d, "2000::/3") {
			t.Errorf("%s: %s", name, d)
		}
	}
}
