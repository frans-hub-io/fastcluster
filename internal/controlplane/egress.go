// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"encoding/json"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

// Egress returns what the developer's Pods may reach outside the cluster. The host isolation, the namespace and the syncer
// all get this one value. It does not depend on spec.egress yet.
func Egress(_ *v1alpha1.VirtualCluster, _ Settings, _ []string) []networkingv1.IPBlock {
	return translate.DefaultEgress()
}

// egressPolicies allow the Pods that no virtual NetworkPolicy closes to reach their cluster and the given ranges.
func egressPolicies(vc *v1alpha1.VirtualCluster, egress []networkingv1.IPBlock) []*networkingv1.NetworkPolicy {
	rules := []networkingv1.NetworkPolicyEgressRule{
		{To: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}}},
		toAPIServer(vc),
		{To: []networkingv1.NetworkPolicyPeer{componentPeer(vc, names.ComponentDNS)}, Ports: dnsPorts()},
	}
	for i := range egress {
		rules = append(rules, networkingv1.NetworkPolicyEgressRule{To: []networkingv1.NetworkPolicyPeer{{IPBlock: &egress[i]}}})
	}
	return []*networkingv1.NetworkPolicy{{
		ObjectMeta: meta(vc, names.WorkloadNamespace(vc.Name), "workload-egress", ""),
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: open(translate.LabelIsolatedEgress),
			Egress:      rules,
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
		},
	}}
}

// egressAnnotations tell the host admission policy which ranges are allowed. It does not read them yet.
func egressAnnotations(_ *v1alpha1.VirtualCluster, _ []networkingv1.IPBlock) map[string]string {
	return nil
}

// egressArgs pass the ranges to the syncer.
func egressArgs(egress []networkingv1.IPBlock) []string {
	// No range at all is a list too. The syncer refuses to start without one.
	if egress == nil {
		egress = []networkingv1.IPBlock{}
	}
	// Strings only, so this cannot fail.
	data, _ := json.Marshal(egress)
	return []string{"--egress=" + string(data)}
}
