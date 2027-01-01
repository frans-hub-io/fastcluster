// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package translate

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"reflect"
	"slices"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/frans-hub-io/fastcluster/api/v1beta1"
	"github.com/frans-hub-io/fastcluster/internal/names"
)

const (
	// LabelIsolatedIngress and LabelIsolatedEgress mark host Pods that a virtual NetworkPolicy selects. The open part of
	// the host isolation leaves these Pods out, so only the translated policies allow anything.
	LabelIsolatedIngress = names.Prefix + "isolated-ingress"
	LabelIsolatedEgress  = names.Prefix + "isolated-egress"

	dnsPodLabel = "k8s-app"
	dnsPodName  = "kube-dns"
	apiPort     = 443

	// maxNarrowed is how many rules Narrow returns at most when it changes any.
	maxNarrowed = 5000
)

// NeverOpened are unspecified, loopback, link-local, multicast and reserved addresses. They are an exception of every
// rule. The CRD has the same list.
var NeverOpened = []string{"0.0.0.0/8", "127.0.0.0/8", "169.254.0.0/16", "224.0.0.0/4", "240.0.0.0/4", "::/128", "::1/128", "fe80::/10", "ff00::/8"}

// privateRanges are not part of the internet. Only an entry of spec.egress.allow opens an address in them.
var privateRanges = []string{"10.0.0.0/8", "100.64.0.0/10", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7"}

// Allowance is a range of addresses outside the cluster that developer Pods may reach.
type Allowance struct {
	networkingv1.IPBlock
	// Ports limits the range to these ports. Empty means every port.
	Ports []v1beta1.EgressPort `json:"ports,omitempty"`
}

// Rule returns the host rule that opens the range.
func (a Allowance) Rule() networkingv1.NetworkPolicyEgressRule {
	return networkingv1.NetworkPolicyEgressRule{To: []networkingv1.NetworkPolicyPeer{{IPBlock: &a.IPBlock}}, Ports: hostPorts(a.Ports)}
}

// Allowances reads the allowance back from the rules that Rule has written. A rule in any other form opens nothing.
func Allowances(policy *networkingv1.NetworkPolicy) []Allowance {
	var out []Allowance
	for _, rule := range policy.Spec.Egress {
		ports, ok := egressPorts(rule.Ports)
		for _, peer := range rule.To {
			if ok && peer.IPBlock != nil {
				out = append(out, Allowance{IPBlock: *peer.IPBlock, Ports: ports})
			}
		}
	}
	return out
}

func egressPorts(in []networkingv1.NetworkPolicyPort) ([]v1beta1.EgressPort, bool) {
	var out []v1beta1.EgressPort
	for _, p := range in {
		if p.Protocol == nil || p.Port == nil || p.Port.Type != intstr.Int {
			return nil, false
		}
		out = append(out, v1beta1.EgressPort{Protocol: *p.Protocol, Port: p.Port.IntVal, EndPort: p.EndPort})
	}
	return out, true
}

// Narrow cuts the address blocks of host rules down to the allowance and reports whether it had to. When too many rules
// would be left, it returns none.
func Narrow(rules []networkingv1.NetworkPolicyEgressRule, allowed []Allowance) ([]networkingv1.NetworkPolicyEgressRule, bool) {
	t := &policyTranslator{opts: Options{Egress: allowed}}
	var out []networkingv1.NetworkPolicyEgressRule
	changed := false
	for _, rule := range rules {
		var kept []networkingv1.NetworkPolicyPeer
		var cut []policyRule
		for _, peer := range rule.To {
			if peer.IPBlock == nil || covered(*peer.IPBlock, rule.Ports, allowed) {
				kept = append(kept, peer)
			} else {
				cut = append(cut, t.block(*peer.IPBlock, rule.Ports)...)
			}
		}
		changed = changed || len(kept) != len(rule.To) || len(rule.To) == 0
		if len(kept) > 0 {
			out = append(out, networkingv1.NetworkPolicyEgressRule{To: kept, Ports: rule.Ports})
		}
		for _, c := range cut {
			out = append(out, networkingv1.NetworkPolicyEgressRule{To: c.peers, Ports: c.ports})
		}
		if changed && len(out) > maxNarrowed {
			return nil, true
		}
	}
	return out, changed
}

// NarrowSources takes away the sources in other namespaces, except the system namespace of the cluster and the Gateway, and
// reports whether there were any. The Gateway can be nil.
func NarrowSources(rules []networkingv1.NetworkPolicyIngressRule, system string, gateway *networkingv1.NetworkPolicyPeer) ([]networkingv1.NetworkPolicyIngressRule, bool) {
	var out []networkingv1.NetworkPolicyIngressRule
	changed := false
	for _, rule := range rules {
		var kept []networkingv1.NetworkPolicyPeer
		for _, peer := range rule.From {
			if peer.NamespaceSelector == nil || peer.NamespaceSelector.MatchLabels[corev1.LabelMetadataName] == system ||
				gateway != nil && equality.Semantic.DeepEqual(peer, *gateway) {
				kept = append(kept, peer)
			}
		}
		changed = changed || len(kept) != len(rule.From) || len(rule.From) == 0
		if len(kept) > 0 { // A rule without sources would allow all of them.
			out = append(out, networkingv1.NetworkPolicyIngressRule{From: kept, Ports: rule.Ports})
		}
	}
	return out, changed
}

// covered reports whether one entry of the allowance has the whole block on all of its ports. The host admission policy
// asks the same.
func covered(block networkingv1.IPBlock, ports []networkingv1.NetworkPolicyPort, allowed []Allowance) bool {
	whole := Intersect(block, networkingv1.IPBlock{CIDR: block.CIDR})
	return whole != nil && slices.ContainsFunc(allowed, func(a Allowance) bool {
		return reflect.DeepEqual(whole, Intersect(block, a.IPBlock)) && (len(a.Ports) == 0 || len(ports) > 0 && !slices.ContainsFunc(ports, func(p networkingv1.NetworkPolicyPort) bool {
			if p.Port == nil || p.Port.Type != intstr.Int {
				return true
			}
			protocol, last := corev1.ProtocolTCP, p.Port.IntVal
			if p.Protocol != nil {
				protocol = *p.Protocol
			}
			if p.EndPort != nil {
				last = *p.EndPort
			}
			return !slices.ContainsFunc(a.Ports, func(w v1beta1.EgressPort) bool {
				return w.Protocol == protocol && w.Port <= p.Port.IntVal && last <= w.Last()
			})
		}))
	})
}

// publicIPv6 has every public IPv6 address. Cilium 1.18 without IPv6 takes ::/0 for all addresses outside the cluster, IPv4
// included, and then the exceptions of the IPv4 rule do not count.
const publicIPv6 = "2000::/3"

// Internet is every address that is not in a closed range.
func Internet() []networkingv1.IPBlock {
	blocks := []networkingv1.IPBlock{{CIDR: "0.0.0.0/0"}, {CIDR: publicIPv6}}
	for _, closed := range slices.Concat(privateRanges, NeverOpened) {
		for i := range blocks {
			if within(netip.MustParsePrefix(closed), netip.MustParsePrefix(blocks[i].CIDR)) {
				blocks[i].Except = append(blocks[i].Except, closed)
			}
		}
	}
	return blocks
}

// SystemPod is a server of the control plane that developer Pods may reach.
type SystemPod struct {
	Peer networkingv1.NetworkPolicyPeer
	Port int32
}

// Isolate sets or removes the marks of a host Pod that virtual policies select.
func Isolate(host *corev1.Pod, ingress, egress bool) {
	for key, isolated := range map[string]bool{LabelIsolatedIngress: ingress, LabelIsolatedEgress: egress} {
		if isolated {
			host.Labels[key] = "true"
		} else {
			delete(host.Labels, key)
		}
	}
}

// Isolation returns the directions in which the policies of its namespace close a virtual Pod.
func Isolation(pod *corev1.Pod, policies []networkingv1.NetworkPolicy) (ingress, egress bool) {
	for i := range policies {
		p := &policies[i]
		selector, err := metav1.LabelSelectorAsSelector(&p.Spec.PodSelector)
		if p.Namespace != pod.Namespace || err != nil || !selector.Matches(labels.Set(pod.Labels)) {
			continue
		}
		ingress = ingress || slices.Contains(p.Spec.PolicyTypes, networkingv1.PolicyTypeIngress)
		egress = egress || slices.Contains(p.Spec.PolicyTypes, networkingv1.PolicyTypeEgress)
	}
	return ingress, egress
}

// NetworkPolicy returns the host policy. It never allows more than the host isolation does. The second result lists the
// peers that would need more; they allow nothing, and the selected Pods stay closed for them.
//
// Two servers have no virtual Pod: the DNS server counts as a Pod in kube-system with the label k8s-app=kube-dns, and the
// API server as an external address, the one that Pods have in KUBERNETES_SERVICE_HOST.
func NetworkPolicy(virtual *networkingv1.NetworkPolicy, namespaces []corev1.Namespace, opts Options) (*networkingv1.NetworkPolicy, field.ErrorList) {
	t := &policyTranslator{namespace: virtual.Namespace, namespaces: namespaces, opts: opts}
	host := &networkingv1.NetworkPolicy{ObjectMeta: opts.objectMeta(virtual), Spec: networkingv1.NetworkPolicySpec{
		PodSelector: *t.pods(&virtual.Spec.PodSelector, []string{virtual.Namespace}),
		PolicyTypes: virtual.Spec.PolicyTypes,
	}}
	path := field.NewPath("spec")
	for i, rule := range virtual.Spec.Ingress {
		for _, r := range t.rule(path.Child("ingress").Index(i).Child("from"), rule.From, rule.Ports, true) {
			host.Spec.Ingress = append(host.Spec.Ingress, networkingv1.NetworkPolicyIngressRule{From: r.peers, Ports: r.ports})
		}
	}
	for i, rule := range virtual.Spec.Egress {
		for _, r := range t.rule(path.Child("egress").Index(i).Child("to"), rule.To, rule.Ports, false) {
			host.Spec.Egress = append(host.Spec.Egress, networkingv1.NetworkPolicyEgressRule{To: r.peers, Ports: r.ports})
		}
	}
	if tooLarge(host.Spec) {
		// Without rules the policy opens nothing, and the marks of the Pods close them.
		host.Spec.PodSelector, host.Spec.Ingress, host.Spec.Egress = *t.pods(nil, []string{virtual.Namespace}), nil, nil
		t.refused = field.ErrorList{field.Forbidden(path, tooLargeText)}
	}
	return host, t.refused
}

// maxSpec limits what the operator has to read of one NetworkPolicy or HTTPRoute, as JSON. The host admission policies have
// the same limit.
const (
	maxSpec      = 64 << 10
	tooLargeText = "larger than 64 KiB on the host"
)

func tooLarge(spec any) bool {
	data, err := json.Marshal(spec)
	return err != nil || len(data) > maxSpec
}

type policyTranslator struct {
	namespace  string
	namespaces []corev1.Namespace
	opts       Options
	refused    field.ErrorList
}

// policyRule always has peers. A rule without peers would allow everything.
type policyRule struct {
	peers []networkingv1.NetworkPolicyPeer
	ports []networkingv1.NetworkPolicyPort
}

func (t *policyTranslator) rule(path *field.Path, in []networkingv1.NetworkPolicyPeer, ports []networkingv1.NetworkPolicyPort, ingress bool) []policyRule {
	var peers []networkingv1.NetworkPolicyPeer
	var blocks []policyRule
	api, dns := false, false
	if len(in) == 0 {
		peers = append(peers, networkingv1.NetworkPolicyPeer{PodSelector: t.pods(nil, nil)})
		if !ingress {
			for _, all := range []string{"0.0.0.0/0", "::/0"} {
				blocks = append(blocks, t.block(networkingv1.IPBlock{CIDR: all}, ports)...)
			}
		}
		api, dns = true, true
	}
	for i, peer := range in {
		p := path.Index(i)
		if peer.IPBlock != nil {
			toAPI := contains(*peer.IPBlock, t.opts.APIAddress)
			api = api || toAPI
			if ingress {
				if !toAPI || !single(peer.IPBlock.CIDR) {
					t.refused = append(t.refused, field.Forbidden(p.Child("ipBlock"), "address blocks outside the cluster cannot be opened as a source; select Pods by label"))
				}
				continue
			}
			rules := t.block(*peer.IPBlock, ports)
			blocks = append(blocks, rules...)
			if len(rules) == 0 && !(toAPI && single(peer.IPBlock.CIDR)) {
				t.refused = append(t.refused, field.Forbidden(p.Child("ipBlock"), "Pods of this cluster may not reach these addresses on these ports; select Pods by label"))
			}
			continue
		}
		selected, found := t.selectNamespaces(peer.NamespaceSelector)
		if found {
			peers = append(peers, networkingv1.NetworkPolicyPeer{PodSelector: t.pods(peer.PodSelector, selected)})
		}
		dns = dns || t.selectsDNS(peer)
	}

	var out []policyRule
	if len(peers) > 0 {
		out = append(out, policyRule{peers, ports})
	}
	out = append(out, byPorts(blocks)...)
	switch {
	case ingress && api:
		out = append(out, policyRule{[]networkingv1.NetworkPolicyPeer{t.opts.APIServer.Peer}, ports})
	case ingress:
	default:
		if tcp := []corev1.Protocol{corev1.ProtocolTCP}; api && covers(ports, corev1.ProtocolTCP, "https", apiPort, t.opts.APIServer.Port) {
			out = append(out, policyRule{[]networkingv1.NetworkPolicyPeer{t.opts.APIServer.Peer}, portList(tcp, t.opts.APIServer.Port)})
		}
		var protocols []corev1.Protocol
		if covers(ports, corev1.ProtocolUDP, "dns", 53) {
			protocols = append(protocols, corev1.ProtocolUDP)
		}
		if covers(ports, corev1.ProtocolTCP, "dns-tcp", 53) {
			protocols = append(protocols, corev1.ProtocolTCP)
		}
		if dns && len(protocols) > 0 {
			out = append(out, policyRule{[]networkingv1.NetworkPolicyPeer{t.opts.DNS.Peer}, portList(protocols, t.opts.DNS.Port)})
		}
	}
	return out
}

// byPorts puts the peers of rules with the same ports into one rule, so that a long list of addresses repeats no ports.
func byPorts(in []policyRule) []policyRule {
	var out []policyRule
	for _, rule := range in {
		i := slices.IndexFunc(out, func(known policyRule) bool { return reflect.DeepEqual(known.ports, rule.ports) })
		if i < 0 {
			out = append(out, rule)
		} else {
			out[i].peers = append(out[i].peers, rule.peers...)
		}
	}
	return out
}

// pods selects Pods of this cluster in some of its namespaces, or in all of them when namespaces is nil.
func (t *policyTranslator) pods(in *metav1.LabelSelector, namespaces []string) *metav1.LabelSelector {
	if in == nil {
		in = &metav1.LabelSelector{}
	}
	out := selector(in, namespaces)
	if out.MatchLabels == nil {
		out.MatchLabels = map[string]string{}
	}
	out.MatchLabels[names.LabelClusterUID] = t.opts.OwnerLabels[names.LabelClusterUID]
	return out
}

// selectNamespaces resolves a selector to the names of the namespaces that it matches now. Host Pods carry only the name.
func (t *policyTranslator) selectNamespaces(in *metav1.LabelSelector) ([]string, bool) {
	if in == nil {
		return []string{t.namespace}, true
	}
	if len(in.MatchLabels)+len(in.MatchExpressions) == 0 {
		return nil, true
	}
	var out []string
	for i := range t.namespaces {
		if matches(in, t.namespaces[i].Labels) {
			out = append(out, t.namespaces[i].Name)
		}
	}
	slices.Sort(out)
	return out, len(out) > 0
}

func (t *policyTranslator) selectsDNS(peer networkingv1.NetworkPolicyPeer) bool {
	if peer.PodSelector != nil && !matches(peer.PodSelector, map[string]string{dnsPodLabel: dnsPodName}) {
		return false
	}
	if peer.NamespaceSelector == nil {
		return t.namespace == metav1.NamespaceSystem
	}
	return slices.ContainsFunc(t.namespaces, func(ns corev1.Namespace) bool {
		return ns.Name == metav1.NamespaceSystem && matches(peer.NamespaceSelector, ns.Labels)
	})
}

func matches(in *metav1.LabelSelector, set map[string]string) bool {
	s, err := metav1.LabelSelectorAsSelector(in)
	return err == nil && s.Matches(labels.Set(set))
}

// block returns what an address block and its ports share with the allowance, and nothing when that is empty.
func (t *policyTranslator) block(in networkingv1.IPBlock, ports []networkingv1.NetworkPolicyPort) []policyRule {
	var out []policyRule
	for _, allowed := range t.opts.Egress {
		shared := Intersect(in, allowed.IPBlock)
		sharedPorts, some := intersectPorts(ports, allowed.Ports)
		if shared != nil && some {
			out = append(out, policyRule{[]networkingv1.NetworkPolicyPeer{{IPBlock: shared}}, sharedPorts})
		}
	}
	return out
}

// intersectPorts returns the ports that both lists allow. An empty list means every port, so the second result says
// whether anything is left. A name belongs to a Pod and matches no port of a limited range.
func intersectPorts(ports []networkingv1.NetworkPolicyPort, allowed []v1beta1.EgressPort) ([]networkingv1.NetworkPolicyPort, bool) {
	if len(allowed) == 0 {
		return ports, true
	}
	if len(ports) == 0 {
		return hostPorts(allowed), true
	}
	var shared []v1beta1.EgressPort
	for _, p := range ports {
		first, last := int32(1), int32(65535)
		if p.Port != nil {
			if p.Port.Type != intstr.Int {
				continue
			}
			first, last = p.Port.IntVal, p.Port.IntVal
			if p.EndPort != nil {
				last = *p.EndPort
			}
		}
		for _, a := range allowed {
			if p.Protocol != nil && *p.Protocol != a.Protocol || p.Protocol == nil && a.Protocol != corev1.ProtocolTCP {
				continue
			}
			from, to := max(first, a.Port), min(last, a.Last())
			if from <= to {
				shared = append(shared, v1beta1.EgressPort{Protocol: a.Protocol, Port: from, EndPort: &to})
			}
		}
	}
	return hostPorts(shared), len(shared) > 0
}

func hostPorts(in []v1beta1.EgressPort) []networkingv1.NetworkPolicyPort {
	var out []networkingv1.NetworkPolicyPort
	for _, p := range in {
		port := networkingv1.NetworkPolicyPort{Protocol: &p.Protocol, Port: new(intstr.FromInt32(p.Port))}
		if p.Last() > p.Port {
			port.EndPort = new(p.Last())
		}
		out = append(out, port)
	}
	return out
}

// parsePrefix refuses IPv4 addresses in IPv6 form. Other programs read them as IPv4, so they would match no exception here.
func parsePrefix(text string) (netip.Prefix, error) {
	prefix, err := netip.ParsePrefix(text)
	if err == nil && prefix.Addr().Is4In6() {
		err = fmt.Errorf("%q is an IPv4 address in IPv6 form", text)
	}
	return prefix.Masked(), err
}

// Intersect takes the narrower range and the exceptions of both. It returns nil when nothing is left.
func Intersect(a, b networkingv1.IPBlock) *networkingv1.IPBlock {
	first, errA := parsePrefix(a.CIDR)
	second, errB := parsePrefix(b.CIDR)
	if errA != nil || errB != nil || !first.Overlaps(second) {
		return nil
	}
	narrow := first
	if within(second, first) {
		narrow = second
	}
	var except []netip.Prefix
	for _, text := range slices.Concat(a.Except, b.Except) {
		e, err := parsePrefix(text)
		if err != nil || within(narrow, e) {
			return nil
		}
		if !within(e, narrow) || slices.ContainsFunc(except, func(known netip.Prefix) bool { return within(e, known) }) {
			continue
		}
		except = append(slices.DeleteFunc(except, func(known netip.Prefix) bool { return within(known, e) }), e)
	}
	out := &networkingv1.IPBlock{CIDR: narrow.String()}
	for _, e := range except {
		out.Except = append(out.Except, e.String())
	}
	return out
}

// within reports whether every address of inner is in outer.
func within(inner, outer netip.Prefix) bool {
	return inner.Bits() >= outer.Bits() && outer.Contains(inner.Addr())
}

func contains(block networkingv1.IPBlock, address string) bool {
	in := func(cidr string) bool {
		prefix, err := netip.ParsePrefix(cidr)
		addr, addrErr := netip.ParseAddr(address)
		return err == nil && addrErr == nil && prefix.Contains(addr)
	}
	return in(block.CIDR) && !slices.ContainsFunc(block.Except, in)
}

func single(cidr string) bool {
	prefix, err := netip.ParsePrefix(cidr)
	return err == nil && prefix.IsSingleIP()
}

// covers reports whether a list of ports includes one of these. An empty list includes every port.
func covers(ports []networkingv1.NetworkPolicyPort, protocol corev1.Protocol, name string, numbers ...int32) bool {
	return len(ports) == 0 || slices.ContainsFunc(ports, func(p networkingv1.NetworkPolicyPort) bool {
		if p.Protocol != nil && *p.Protocol != protocol || p.Protocol == nil && protocol != corev1.ProtocolTCP {
			return false
		}
		if p.Port == nil {
			return true
		}
		if p.Port.Type == intstr.String {
			return p.Port.StrVal == name
		}
		last := p.Port.IntVal
		if p.EndPort != nil {
			last = *p.EndPort
		}
		return slices.ContainsFunc(numbers, func(n int32) bool { return p.Port.IntVal <= n && n <= last })
	})
}

func portList(protocols []corev1.Protocol, port int32) []networkingv1.NetworkPolicyPort {
	var out []networkingv1.NetworkPolicyPort
	for _, protocol := range protocols {
		out = append(out, networkingv1.NetworkPolicyPort{Protocol: &protocol, Port: new(intstr.FromInt32(port))})
	}
	return out
}
