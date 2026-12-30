// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package translate

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"reflect"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
)

// The test looks at every address of two small ranges and at a few ports, so it needs no samples.
var (
	tinyRanges = []netip.Prefix{netip.MustParsePrefix("10.9.8.0/28"), netip.MustParsePrefix("2001:db8::/124")}
	tinyPorts  = []int32{1, 2, 3, 4, 5, 6, 65535}
	protocols  = []corev1.Protocol{corev1.ProtocolTCP, corev1.ProtocolUDP, corev1.ProtocolSCTP}
)

func randomPrefix(r *rand.Rand, in netip.Prefix, shortest int) netip.Prefix {
	addr := in.Addr()
	for range r.IntN(16) {
		addr = addr.Next()
	}
	return netip.PrefixFrom(addr, shortest+r.IntN(addr.BitLen()-shortest+1)).Masked()
}

func randomBlock(r *rand.Rand) networkingv1.IPBlock {
	family := tinyRanges[r.IntN(2)]
	cidr := randomPrefix(r, family, family.Bits())
	if r.IntN(4) == 0 {
		cidr = netip.PrefixFrom(family.Addr(), r.IntN(family.Bits())).Masked()
	}
	block := networkingv1.IPBlock{CIDR: cidr.String()}
	for range r.IntN(4) {
		if e := randomPrefix(r, family, family.Bits()); e.Bits() > cidr.Bits() && cidr.Contains(e.Addr()) {
			block.Except = append(block.Except, e.String())
		}
	}
	return block
}

func randomRange(r *rand.Rand) (first, last int32) {
	first = 1 + r.Int32N(6)
	return first, first + r.Int32N(7-first)
}

func randomPorts(r *rand.Rand) []networkingv1.NetworkPolicyPort {
	var out []networkingv1.NetworkPolicyPort
	for range r.IntN(4) {
		var p networkingv1.NetworkPolicyPort
		if r.IntN(5) > 0 {
			p.Protocol = &protocols[r.IntN(3)]
		}
		switch first, last := randomRange(r); r.IntN(5) {
		case 0:
		case 1:
			p.Port = new(intstr.FromString("web"))
		case 2:
			p.Port = new(intstr.FromInt32(first))
		default:
			p.Port, p.EndPort = new(intstr.FromInt32(first)), &last
		}
		out = append(out, p)
	}
	return out
}

func randomAllowance(r *rand.Rand) []Allowance {
	var out []Allowance
	for range r.IntN(4) {
		a := Allowance{IPBlock: randomBlock(r)}
		for range r.IntN(3) {
			p := v1alpha1.EgressPort{Protocol: protocols[r.IntN(2)]}
			var last int32
			if p.Port, last = randomRange(r); r.IntN(2) == 0 {
				p.EndPort = &last
			}
			a.Ports = append(a.Ports, p)
		}
		out = append(out, a)
	}
	return out
}

func inBlock(block networkingv1.IPBlock, addr netip.Addr) bool {
	return netip.MustParsePrefix(block.CIDR).Contains(addr) && !slices.ContainsFunc(block.Except, func(e string) bool { return netip.MustParsePrefix(e).Contains(addr) })
}

// onPort takes the answer for a port with a name from the caller, because only a Pod knows its number.
func onPort(ports []networkingv1.NetworkPolicyPort, protocol corev1.Protocol, port int32, name bool) bool {
	return len(ports) == 0 || slices.ContainsFunc(ports, func(p networkingv1.NetworkPolicyPort) bool {
		wanted := corev1.ProtocolTCP
		if p.Protocol != nil {
			wanted = *p.Protocol
		}
		switch {
		case wanted != protocol:
			return false
		case p.Port == nil:
			return true
		case p.Port.Type == intstr.String:
			return name
		case p.EndPort != nil:
			return p.Port.IntVal <= port && port <= *p.EndPort
		}
		return p.Port.IntVal == port
	})
}

// opens looks only at address blocks. The other peers are Pods and servers of the cluster.
func opens(rules []networkingv1.NetworkPolicyEgressRule, addr netip.Addr, protocol corev1.Protocol, port int32, name bool) bool {
	return slices.ContainsFunc(rules, func(rule networkingv1.NetworkPolicyEgressRule) bool {
		reached := len(rule.To) == 0 || slices.ContainsFunc(rule.To, func(p networkingv1.NetworkPolicyPeer) bool { return p.IPBlock != nil && inBlock(*p.IPBlock, addr) })
		return reached && onPort(rule.Ports, protocol, port, name)
	})
}

func isAllowed(allowed []Allowance, addr netip.Addr, protocol corev1.Protocol, port int32) bool {
	return slices.ContainsFunc(allowed, func(a Allowance) bool {
		return inBlock(a.IPBlock, addr) && (len(a.Ports) == 0 || slices.ContainsFunc(a.Ports, func(p v1alpha1.EgressPort) bool {
			last := p.Port
			if p.EndPort != nil {
				last = *p.EndPort
			}
			return p.Protocol == protocol && p.Port <= port && port <= last
		}))
	})
}

// TestTranslatedPolicyIsTheIntersection translates random policies under random allowances. The host may open nothing
// outside the allowance and nothing that the virtual policy keeps closed, and it must open all the rest.
func TestTranslatedPolicyIsTheIntersection(t *testing.T) {
	r := rand.New(rand.NewPCG(21, 3))
	opened, closed := 0, 0
	for range 3000 {
		opts := policyOptions()
		opts.Egress = randomAllowance(r)
		virtual := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "p"}}
		for range 1 + r.IntN(3) {
			rule := networkingv1.NetworkPolicyEgressRule{Ports: randomPorts(r)}
			for range r.IntN(4) {
				rule.To = append(rule.To, networkingv1.NetworkPolicyPeer{IPBlock: new(randomBlock(r))})
			}
			virtual.Spec.Egress = append(virtual.Spec.Egress, rule)
		}
		host, _ := NetworkPolicy(virtual, virtualNamespaces, opts)
		var direct []networkingv1.NetworkPolicyEgressRule
		for _, a := range opts.Egress {
			direct = append(direct, a.Rule())
		}
		for _, family := range tinyRanges {
			for addr := family.Addr(); family.Contains(addr); addr = addr.Next() {
				for _, protocol := range protocols {
					for _, port := range tinyPorts {
						allowed := isAllowed(opts.Egress, addr, protocol, port)
						if opens(host.Spec.Egress, addr, protocol, port, true) && !allowed {
							t.Fatalf("%s %s/%d is open\nallowance %+v\nvirtual %+v\nhost %+v", addr, protocol, port, opts.Egress, virtual.Spec.Egress, host.Spec.Egress)
						}
						want := allowed && opens(virtual.Spec.Egress, addr, protocol, port, false)
						if got := opens(host.Spec.Egress, addr, protocol, port, false); got != want {
							t.Fatalf("%s %s/%d: open %v, want %v\nallowance %+v\nvirtual %+v\nhost %+v", addr, protocol, port, got, want, opts.Egress, virtual.Spec.Egress, host.Spec.Egress)
						}
						if opens(direct, addr, protocol, port, true) != allowed {
							t.Fatalf("%s %s/%d: the rules of the allowance %+v differ from it", addr, protocol, port, opts.Egress)
						}
						if want {
							opened++
						} else {
							closed++
						}
					}
				}
			}
		}
	}
	if opened < 10000 || closed < 10000 {
		t.Errorf("%d open and %d closed cases prove little", opened, closed)
	}
}

// TestNarrowIsTheIntersection gives random host rules to Narrow, as an older allowance could have left them.
func TestNarrowIsTheIntersection(t *testing.T) {
	r := rand.New(rand.NewPCG(24, 1))
	narrowed, kept := 0, 0
	for range 3000 {
		allowed := randomAllowance(r)
		var before []networkingv1.NetworkPolicyEgressRule
		for range r.IntN(4) {
			rule := networkingv1.NetworkPolicyEgressRule{Ports: randomPorts(r)}
			for range 1 + r.IntN(3) {
				rule.To = append(rule.To, networkingv1.NetworkPolicyPeer{IPBlock: new(randomBlock(r))})
			}
			before = append(before, rule)
		}
		for _, a := range allowed {
			if r.IntN(2) == 0 {
				before = append(before, a.Rule())
			}
		}
		after, changed := Narrow(before, allowed)
		if _, again := Narrow(after, allowed); again {
			t.Fatalf("a second look finds something\nallowance %+v\nbefore %+v\nafter %+v", allowed, before, after)
		}
		if changed {
			narrowed++
		} else if kept++; !reflect.DeepEqual(before, after) {
			t.Fatalf("a change that is not reported\nbefore %+v\nafter %+v", before, after)
		}
		for _, family := range tinyRanges {
			for addr := family.Addr(); family.Contains(addr); addr = addr.Next() {
				for _, protocol := range protocols {
					for _, port := range tinyPorts {
						within := isAllowed(allowed, addr, protocol, port)
						if opens(after, addr, protocol, port, true) && !within {
							t.Fatalf("%s %s/%d is open\nallowance %+v\nbefore %+v\nafter %+v", addr, protocol, port, allowed, before, after)
						}
						if got, want := opens(after, addr, protocol, port, false), within && opens(before, addr, protocol, port, false); got != want {
							t.Fatalf("%s %s/%d: open %v, want %v\nallowance %+v\nbefore %+v\nafter %+v", addr, protocol, port, got, want, allowed, before, after)
						}
					}
				}
			}
		}
	}
	if narrowed < 300 || kept < 300 {
		t.Errorf("%d changed and %d unchanged cases prove little", narrowed, kept)
	}
}

// opened lists every address block of the rules with its ports.
func opened(rules []networkingv1.NetworkPolicyEgressRule) []string {
	var out []string
	for _, rule := range rules {
		ports, _ := json.Marshal(rule.Ports)
		for _, p := range rule.To {
			if p.IPBlock != nil {
				out = append(out, fmt.Sprintf("%s without %q on %s", p.IPBlock.CIDR, p.IPBlock.Except, ports))
			}
		}
	}
	slices.Sort(out)
	return out
}

// TestSharedRulesOpenTheSame compares the host policy with one that has a rule of its own for every address block, before
// and after the allowance changes.
func TestSharedRulesOpenTheSame(t *testing.T) {
	r := rand.New(rand.NewPCG(27, 2))
	shared, narrowed := 0, 0
	for range 5000 {
		opts := policyOptions()
		opts.Egress = randomAllowance(r)
		apart := &policyTranslator{opts: opts}
		virtual := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "p"}}
		var single []networkingv1.NetworkPolicyEgressRule
		for range 1 + r.IntN(3) {
			rule := networkingv1.NetworkPolicyEgressRule{Ports: randomPorts(r)}
			for range 1 + r.IntN(6) {
				block := randomBlock(r)
				rule.To = append(rule.To, networkingv1.NetworkPolicyPeer{IPBlock: &block})
				for _, own := range apart.block(block, rule.Ports) {
					single = append(single, networkingv1.NetworkPolicyEgressRule{To: own.peers, Ports: own.ports})
				}
			}
			virtual.Spec.Egress = append(virtual.Spec.Egress, rule)
		}
		host, _ := NetworkPolicy(virtual, virtualNamespaces, opts)
		if want, got := opened(single), opened(host.Spec.Egress); !slices.Equal(want, got) {
			t.Fatalf("allowance %+v\nvirtual %+v\nopen  %q\nwant %q", opts.Egress, virtual.Spec.Egress, got, want)
		}
		if len(host.Spec.Egress) < len(single) {
			shared++
		}
		later := randomAllowance(r)
		want, _ := Narrow(single, later)
		got, changed := Narrow(host.Spec.Egress, later)
		if !slices.Equal(opened(want), opened(got)) {
			t.Fatalf("narrowed to %+v\nopen  %q\nwant %q", later, opened(got), opened(want))
		}
		if changed && len(got) > 0 {
			narrowed++
		}
	}
	if shared < 500 || narrowed < 500 {
		t.Errorf("%d shared and %d narrowed cases prove little", shared, narrowed)
	}
}

func TestNarrowLeavesOtherPeers(t *testing.T) {
	pods := networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{}}
	block := func(cidr string) networkingv1.NetworkPolicyPeer {
		return networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: cidr}}
	}
	type rules = []networkingv1.NetworkPolicyEgressRule
	allowed := []Allowance{{IPBlock: networkingv1.IPBlock{CIDR: "10.2.0.0/16"}}, {IPBlock: networkingv1.IPBlock{CIDR: "10.3.0.0/16"}}}
	for name, c := range map[string]struct{ before, after rules }{
		"mixed":               {rules{{To: []networkingv1.NetworkPolicyPeer{pods, block("192.0.2.0/24"), block("10.2.1.0/24")}}}, rules{{To: []networkingv1.NetworkPolicyPeer{pods, block("10.2.1.0/24")}}}},
		"everything":          {rules{{}}, nil},
		"IPv4 in IPv6 form":   {rules{{To: []networkingv1.NetworkPolicyPeer{block("::ffff:10.2.0.0/112")}}}, nil},
		"more than its limit": {slices.Repeat(rules{{To: []networkingv1.NetworkPolicyPeer{block("10.0.0.0/8")}}}, maxNarrowed/2+1), nil},
	} {
		if after, changed := Narrow(c.before, allowed); !changed || !reflect.DeepEqual(after, c.after) {
			t.Errorf("%s: changed %v, %d rules", name, changed, len(after))
		}
	}
	many := slices.Repeat(rules{{To: []networkingv1.NetworkPolicyPeer{block("10.2.0.0/24")}}}, maxNarrowed+1)
	if after, changed := Narrow(many, allowed); changed || len(after) != len(many) {
		t.Error("a policy inside the allowance was changed")
	}
}
