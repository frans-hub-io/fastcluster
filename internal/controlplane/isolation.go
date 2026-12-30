// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

// BudgetName is the name of the ResourceQuota and the LimitRange.
const BudgetName = "budget"

// Quota enforces the budget where the developer cannot change it.
func Quota(vc *v1alpha1.VirtualCluster) *corev1.ResourceQuota {
	b := vc.Spec.Budget
	return &corev1.ResourceQuota{
		ObjectMeta: meta(vc, names.WorkloadNamespace(vc.Name), BudgetName, ""),
		Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{
			corev1.ResourceRequestsCPU:                b.CPU,
			corev1.ResourceLimitsCPU:                  b.CPU,
			corev1.ResourceRequestsMemory:             b.Memory,
			corev1.ResourceLimitsMemory:               b.Memory,
			corev1.ResourceRequestsEphemeralStorage:   b.EphemeralStorage,
			corev1.ResourceLimitsEphemeralStorage:     b.EphemeralStorage,
			corev1.ResourceRequestsStorage:            b.Storage,
			corev1.ResourcePods:                       *resource.NewQuantity(int64(b.Pods), resource.DecimalSI),
			corev1.ResourcePersistentVolumeClaims:     resource.MustParse("100"),
			corev1.ResourceServices:                   resource.MustParse("200"),
			corev1.ResourceServicesNodePorts:          resource.MustParse("0"),
			corev1.ResourceServicesLoadBalancers:      resource.MustParse("0"),
			corev1.ResourceSecrets:                    resource.MustParse("1000"),
			corev1.ResourceConfigMaps:                 resource.MustParse("1000"),
			"count/networkpolicies.networking.k8s.io": resource.MustParse("200"),
			"count/endpointslices.discovery.k8s.io":   resource.MustParse("400"),
		}},
	}
}

// Limits supplies defaults, because a compute quota refuses containers without requests and limits.
func Limits(vc *v1alpha1.VirtualCluster) *corev1.LimitRange {
	return &corev1.LimitRange{
		ObjectMeta: meta(vc, names.WorkloadNamespace(vc.Name), BudgetName, ""),
		Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{
			Type: corev1.LimitTypeContainer,
			// The quota counts a zero limit as nothing, but the kubelet applies no limit at all.
			Min: corev1.ResourceList{
				corev1.ResourceCPU:              resource.MustParse("1m"),
				corev1.ResourceMemory:           resource.MustParse("1Mi"),
				corev1.ResourceEphemeralStorage: resource.MustParse("1Mi"),
			},
			DefaultRequest: translate.DefaultRequests,
			Default:        translate.DefaultLimits,
		}}},
	}
}

// SystemPods returns the API server and the DNS server as developer Pods reach them.
func SystemPods(cluster, uid string) (apiServer, dns translate.SystemPod) {
	vc := &v1alpha1.VirtualCluster{ObjectMeta: metav1.ObjectMeta{Name: cluster, UID: types.UID(uid)}}
	pod := func(component string, port int32) translate.SystemPod {
		return translate.SystemPod{Port: port, Peer: networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: names.SystemNamespace(vc.Name)}},
			PodSelector:       &metav1.LabelSelector{MatchLabels: Labels(vc, component)},
		}}
	}
	return pod(names.ComponentAPIServer, apiPort), pod(names.ComponentDNS, dnsPort)
}

// internet is every address outside the closed ranges.
func internet() []networkingv1.NetworkPolicyPeer {
	v4, v6 := &networkingv1.IPBlock{CIDR: "0.0.0.0/0"}, &networkingv1.IPBlock{CIDR: "::/0"}
	for _, closed := range translate.ClosedRanges {
		block := v4
		if strings.Contains(closed, ":") {
			block = v6
		}
		block.Except = append(block.Except, closed)
	}
	return []networkingv1.NetworkPolicyPeer{{IPBlock: v4}, {IPBlock: v6}}
}

// open selects the developer Pods that no virtual NetworkPolicy closes in this direction.
func open(label string) metav1.LabelSelector {
	return metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: label, Operator: metav1.LabelSelectorOpDoesNotExist}}}
}

// NetworkPolicies closes both namespaces except for the paths in docs/design.md, section 11.
func NetworkPolicies(vc *v1alpha1.VirtualCluster, operatorNamespace string, hostAPIPorts []int) []*networkingv1.NetworkPolicy {
	system, workload := names.SystemNamespace(vc.Name), names.WorkloadNamespace(vc.Name)
	component := func(name string) metav1.LabelSelector {
		return metav1.LabelSelector{MatchLabels: Labels(vc, name)}
	}
	inNamespace := func(namespace string, pods *metav1.LabelSelector) networkingv1.NetworkPolicyPeer {
		return networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: namespace}},
			PodSelector:       pods,
		}
	}
	apiServer := component(names.ComponentAPIServer)
	syncer := component(names.ComponentSyncer)
	dns := component(names.ComponentDNS)
	dnsPorts := ports(corev1.ProtocolUDP, dnsPort, corev1.ProtocolTCP, dnsPort)
	syncerPorts := ports(corev1.ProtocolTCP, WebhookPort, corev1.ProtocolTCP, StreamingPort)
	hostDNS := networkingv1.NetworkPolicyEgressRule{
		To:    []networkingv1.NetworkPolicyPeer{inNamespace(metav1.NamespaceSystem, &metav1.LabelSelector{MatchLabels: map[string]string{"k8s-app": "kube-dns"}})},
		Ports: ports(corev1.ProtocolUDP, 53, corev1.ProtocolTCP, 53),
	}
	toAPI := networkingv1.NetworkPolicyEgressRule{
		To:    []networkingv1.NetworkPolicyPeer{inNamespace(system, &apiServer)},
		Ports: ports(corev1.ProtocolTCP, apiPort),
	}
	// A rule without peers is the only standard way to reach a host API server that is not a Pod.
	var toHostAPI networkingv1.NetworkPolicyEgressRule
	for _, port := range hostAPIPorts {
		toHostAPI.Ports = append(toHostAPI.Ports, ports(corev1.ProtocolTCP, port)...)
	}
	policy := func(namespace, name string, pods metav1.LabelSelector, ingress []networkingv1.NetworkPolicyIngressRule, egress []networkingv1.NetworkPolicyEgressRule) *networkingv1.NetworkPolicy {
		return &networkingv1.NetworkPolicy{
			ObjectMeta: meta(vc, namespace, name, ""),
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: pods,
				Ingress:     ingress,
				Egress:      egress,
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			},
		}
	}
	// Policies add up, so the open rules must not select a Pod that a virtual NetworkPolicy closes.
	openIngress := policy(workload, "workload-ingress", open(translate.LabelIsolatedIngress),
		[]networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{
			{PodSelector: &metav1.LabelSelector{}},
			inNamespace(system, &apiServer),
		}}}, nil)
	openIngress.Spec.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}
	openEgress := policy(workload, "workload-egress", open(translate.LabelIsolatedEgress), nil,
		[]networkingv1.NetworkPolicyEgressRule{
			{To: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}}},
			toAPI,
			{To: []networkingv1.NetworkPolicyPeer{inNamespace(system, &dns)}, Ports: dnsPorts},
			{To: internet()},
		})
	openEgress.Spec.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}
	return []*networkingv1.NetworkPolicy{
		policy(system, "default-deny", metav1.LabelSelector{}, nil, nil),
		policy(system, names.ComponentAPIServer, apiServer,
			[]networkingv1.NetworkPolicyIngressRule{{
				From: []networkingv1.NetworkPolicyPeer{
					{PodSelector: &metav1.LabelSelector{}},
					inNamespace(workload, nil),
					inNamespace(operatorNamespace, nil),
				},
				Ports: ports(corev1.ProtocolTCP, apiPort),
			}},
			[]networkingv1.NetworkPolicyEgressRule{hostDNS, {To: []networkingv1.NetworkPolicyPeer{inNamespace(workload, nil)}}, {
				To: []networkingv1.NetworkPolicyPeer{inNamespace(system, &syncer)}, Ports: syncerPorts,
			}}),
		policy(system, names.ComponentControllerManager, component(names.ComponentControllerManager), nil,
			[]networkingv1.NetworkPolicyEgressRule{hostDNS, toAPI}),
		policy(system, names.ComponentSyncer, syncer,
			[]networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{inNamespace(system, &apiServer)}, Ports: syncerPorts}},
			[]networkingv1.NetworkPolicyEgressRule{hostDNS, toAPI, toHostAPI}),
		// The resolvers of a node can have any address, so only the port is limited.
		policy(system, names.ComponentDNS, dns,
			[]networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{inNamespace(workload, nil)}, Ports: dnsPorts}},
			[]networkingv1.NetworkPolicyEgressRule{toAPI, {Ports: ports(corev1.ProtocolUDP, 53, corev1.ProtocolTCP, 53)}}),
		openIngress, openEgress,
		policy(workload, "workload", metav1.LabelSelector{}, nil, nil),
	}
}

// ports takes protocol and port pairs.
func ports(pairs ...any) []networkingv1.NetworkPolicyPort {
	var out []networkingv1.NetworkPolicyPort
	for i := 0; i < len(pairs); i += 2 {
		port := intstr.FromInt(pairs[i+1].(int))
		out = append(out, networkingv1.NetworkPolicyPort{Protocol: new(pairs[i].(corev1.Protocol)), Port: &port})
	}
	return out
}
