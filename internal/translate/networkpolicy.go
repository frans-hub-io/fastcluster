// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package translate

import (
	"net/netip"
	"slices"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation/field"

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
)

// closedRanges are never reachable from developer Pods, except for the Pods and servers of their own cluster.
var closedRanges = []string{"10.0.0.0/8", "100.64.0.0/10", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7", "fe80::/10"}

// DefaultEgress is what developer Pods may reach outside their cluster: every address that is not in a closed range. The
// host isolation and the translation of virtual policies both start from it.
func DefaultEgress() []networkingv1.IPBlock {
	v4, v6 := networkingv1.IPBlock{CIDR: "0.0.0.0/0"}, networkingv1.IPBlock{CIDR: "::/0"}
	for _, closed := range closedRanges {
		if netip.MustParsePrefix(closed).Addr().Is4() {
			v4.Except = append(v4.Except, closed)
		} else {
			v6.Except = append(v6.Except, closed)
		}
	}
	return []networkingv1.IPBlock{v4, v6}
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
	return host, t.refused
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
				t.refused = append(t.refused, field.Forbidden(p.Child("ipBlock"), "Pods of this cluster may not reach these addresses; select Pods by label"))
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
	out = append(out, blocks...)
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

// block returns what an address block shares with the allowed ranges, and nothing when it is outside all of them.
func (t *policyTranslator) block(in networkingv1.IPBlock, ports []networkingv1.NetworkPolicyPort) []policyRule {
	var out []policyRule
	for _, allowed := range t.opts.Egress {
		if shared := intersect(in, allowed); shared != nil {
			out = append(out, policyRule{[]networkingv1.NetworkPolicyPeer{{IPBlock: shared}}, ports})
		}
	}
	return out
}

// intersect takes the narrower range and the exceptions of both.
func intersect(a, b networkingv1.IPBlock) *networkingv1.IPBlock {
	first, errA := netip.ParsePrefix(a.CIDR)
	second, errB := netip.ParsePrefix(b.CIDR)
	if errA != nil || errB != nil || !first.Overlaps(second) {
		return nil
	}
	narrow := first
	if within(second, first) {
		narrow = second
	}
	var except []netip.Prefix
	for _, text := range slices.Concat(a.Except, b.Except) {
		e, err := netip.ParsePrefix(text)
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
