// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"net/netip"
	"reflect"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

var (
	testServices = []string{"10.96.0.0/12", "fd00:96::/108"}
	testHost     = Settings{HostCIDRs: []string{"10.1.0.0/16", "192.0.2.0/24", "fd00:1::/64"}}
)

func reaches(rules []networkingv1.NetworkPolicyEgressRule, address string) bool {
	addr := netip.MustParseAddr(address)
	in := func(cidr string) bool { return netip.MustParsePrefix(cidr).Contains(addr) }
	return slices.ContainsFunc(rules, func(r networkingv1.NetworkPolicyEgressRule) bool {
		return slices.ContainsFunc(r.To, func(p networkingv1.NetworkPolicyPeer) bool {
			return p.IPBlock != nil && in(p.IPBlock.CIDR) && !slices.ContainsFunc(p.IPBlock.Except, in)
		})
	})
}

// TestEgressLeavesTheHostOut is the proof for addresses of nodes and Pods: some network plugins never match them with an
// address range, so a test in a cluster would pass without the rule.
func TestEgressLeavesTheHostOut(t *testing.T) {
	type list = []string
	allow := func(cidrs ...string) (out []v1alpha1.EgressRange) {
		for _, c := range cidrs {
			out = append(out, v1alpha1.EgressRange{CIDR: c})
		}
		return out
	}
	never := list{"0.1.2.3", "127.0.0.1", "169.254.169.254", "224.0.0.1", "240.0.0.1", "255.255.255.255", "::", "::1", "fe80::1", "ff02::1"}
	node, pod, service, public := "10.1.0.5", "192.0.2.9", "10.96.0.1", "203.0.113.7"
	for name, c := range map[string]struct {
		egress         v1alpha1.Egress
		settings       Settings
		open, closed   list
		problems       list
		allowanceCount int
	}{
		"default":           {v1alpha1.Egress{}, testHost, list{public, "2001:db8::1"}, list{node, pod, service, "10.2.0.1", "169.254.169.254", "fd00::1", "fe80::1"}, nil, 2},
		"never":             {v1alpha1.Egress{Internet: new(true), Allow: allow("0.0.0.0/1", "128.0.0.0/1", "::/1", "f000::/4")}, testHost, list{public, "10.2.0.1", "fd12::1"}, never, nil, 6},
		"never by itself":   {v1alpha1.Egress{Internet: new(false), Allow: allow("169.254.169.254/32", "240.0.0.0/8")}, testHost, nil, never, list{"allow[0] 169.254.169.254/32 is inside a range that is never opened", "allow[1] 240.0.0.0/8 is inside a range that is never opened"}, 0},
		"no flag":           {v1alpha1.Egress{Internet: new(true)}, Settings{}, list{public, pod}, list{node, service, "169.254.169.254"}, nil, 2},
		"nothing":           {v1alpha1.Egress{Internet: new(false)}, testHost, nil, list{public, node, service, "2001:db8::1"}, nil, 0},
		"private range":     {v1alpha1.Egress{Internet: new(false), Allow: allow("10.0.0.0/8")}, testHost, list{"10.2.0.1", "10.200.0.1"}, list{node, service, public}, nil, 1},
		"private IPv6":      {v1alpha1.Egress{Internet: new(false), Allow: allow("fd00::/8")}, testHost, list{"fd12::1"}, list{"fd00:1::5", "fd00:96::1"}, nil, 1},
		"with the internet": {v1alpha1.Egress{Internet: new(true), Allow: allow("10.0.0.0/8")}, testHost, list{public, "10.2.0.1"}, list{node, pod, service, "192.168.0.1"}, nil, 3},
		"a node":            {v1alpha1.Egress{Internet: new(false), Allow: allow("10.1.0.5/32", "198.51.100.0/24")}, testHost, list{"198.51.100.1"}, list{node}, list{"allow[0] 10.1.0.5/32 is inside a range of the host"}, 1},
		"all nodes":         {v1alpha1.Egress{Internet: new(false), Allow: allow("10.1.0.0/16")}, testHost, nil, list{node}, list{"allow[0] 10.1.0.0/16 is inside a range of the host"}, 0},
		"a Service":         {v1alpha1.Egress{Internet: new(false), Allow: allow("10.96.0.0/16")}, testHost, nil, list{service}, list{"allow[0] 10.96.0.0/16 is inside a range of the host"}, 0},
		"unknown host":      {v1alpha1.Egress{Internet: new(false), Allow: allow("10.0.0.0/8")}, Settings{}, nil, list{node, service, "10.2.0.1"}, list{"allow[0] 10.0.0.0/8 needs the operator flag --host-cidrs"}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			vc := &v1alpha1.VirtualCluster{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "u"}}
			vc.Spec.Egress = c.egress
			allowed, problems := Egress(vc, c.settings, testServices)
			if !slices.Equal(problems, c.problems) || len(allowed) != c.allowanceCount {
				t.Errorf("problems %q, allowance %+v", problems, allowed)
			}
			apiServer, dns := SystemPods("a", "u")
			virtual := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "p"}}
			for _, cidr := range []string{"0.0.0.0/0", "::/0", "10.0.0.0/8", "10.1.0.0/24", "10.1.0.5/32", "fd00::/8"} {
				virtual.Spec.Egress = append(virtual.Spec.Egress, networkingv1.NetworkPolicyEgressRule{To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: cidr}}}})
			}
			translated, _ := translate.NetworkPolicy(virtual, nil, translate.Options{
				Namespace: "vc-a", OwnerLabels: map[string]string{names.LabelClusterUID: "u"}, APIAddress: "10.96.0.20", APIServer: apiServer, DNS: dns, Egress: allowed,
			})
			for source, rules := range map[string][]networkingv1.NetworkPolicyEgressRule{
				"isolation": egressPolicies(vc, allowed)[0].Spec.Egress, "virtual policy": translated.Spec.Egress,
			} {
				for _, address := range c.open {
					if !reaches(rules, address) {
						t.Errorf("%s: %s is closed", source, address)
					}
				}
				for _, address := range c.closed {
					if reaches(rules, address) {
						t.Errorf("%s: %s is open", source, address)
					}
				}
			}
		})
	}
}

func TestEgressIsPassedOnWhole(t *testing.T) {
	vc := &v1alpha1.VirtualCluster{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "u"}}
	vc.Spec.Egress = v1alpha1.Egress{Internet: new(false), Allow: []v1alpha1.EgressRange{
		{CIDR: "10.0.0.0/8", Ports: []v1alpha1.EgressPort{{Protocol: corev1.ProtocolTCP, Port: 5432}, {Protocol: corev1.ProtocolUDP, Port: 8000, EndPort: new(int32(8099))}}},
		{CIDR: "198.51.100.0/24"},
	}}
	allowed, _ := Egress(vc, Settings{HostCIDRs: []string{"10.1.0.0/16"}}, []string{"10.96.0.0/12"})
	const want = "10.0.0.0/8;10.96.0.0/12,10.1.0.0/16;TCP/5432/5432,UDP/8000/8099 198.51.100.0/24;;"
	if got := egressAnnotations(allowed)[names.AnnotationEgress]; got != want {
		t.Errorf("annotation %q, want %q", got, want)
	}
	if back := translate.Allowances(egressPolicies(vc, allowed)[0]); !reflect.DeepEqual(back, allowed) {
		t.Errorf("the syncer reads %+v, want %+v", back, allowed)
	}
}
