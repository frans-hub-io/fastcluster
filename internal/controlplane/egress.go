// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

// Egress returns what the developer's Pods may reach outside the cluster, without any address of the host. The host
// isolation, the namespace and the syncer all get this one value. The second result lists the entries of spec.egress that
// are not applied.
func Egress(vc *v1alpha1.VirtualCluster, s Settings, serviceCIDRs []string) ([]translate.Allowance, []string) {
	host := slices.Concat(serviceCIDRs, s.HostCIDRs)
	var out []translate.Allowance
	var problems []string
	add := func(name string, block networkingv1.IPBlock, ports []v1alpha1.EgressPort) {
		// The same block again, with the ranges of the host as exceptions.
		if open := translate.Intersect(block, networkingv1.IPBlock{CIDR: block.CIDR, Except: host}); open != nil {
			out = append(out, translate.Allowance{IPBlock: *open, Ports: ports})
		} else {
			problems = append(problems, name+" is inside a range of the host")
		}
	}
	if vc.Spec.Egress.Internet == nil || *vc.Spec.Egress.Internet {
		for _, block := range translate.Internet() {
			add("internet "+block.CIDR, block, nil)
		}
	}
	for i, entry := range vc.Spec.Egress.Allow {
		name := fmt.Sprintf("allow[%d] %s", i, entry.CIDR)
		if len(s.HostCIDRs) == 0 {
			problems = append(problems, name+" needs the operator flag --host-cidrs")
			continue
		}
		add(name, networkingv1.IPBlock{CIDR: entry.CIDR}, entry.Ports)
	}
	return out, problems
}

// egressPolicies allow the Pods that no virtual NetworkPolicy closes to reach their cluster and the given ranges.
func egressPolicies(vc *v1alpha1.VirtualCluster, egress []translate.Allowance) []*networkingv1.NetworkPolicy {
	rules := []networkingv1.NetworkPolicyEgressRule{
		{To: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}}},
		toAPIServer(vc),
		{To: []networkingv1.NetworkPolicyPeer{componentPeer(vc, names.ComponentDNS)}, Ports: dnsPorts()},
	}
	for _, allowed := range egress {
		rules = append(rules, allowed.Rule())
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

// egressAnnotations tell the host admission policy what is allowed. CEL cannot read JSON, so an entry is
// <range>;<exceptions>;<ports>, with commas inside the lists and spaces between the entries. A port is
// <protocol>/<first>/<last>.
func egressAnnotations(egress []translate.Allowance) map[string]string {
	var entries []string
	for _, allowed := range egress {
		var ports []string
		for _, p := range allowed.Ports {
			ports = append(ports, fmt.Sprintf("%s/%d/%d", p.Protocol, p.Port, p.Last()))
		}
		entries = append(entries, allowed.CIDR+";"+strings.Join(allowed.Except, ",")+";"+strings.Join(ports, ","))
	}
	return map[string]string{names.AnnotationEgress: strings.Join(entries, " ")}
}

// egressArgs pass the ranges to the syncer.
func egressArgs(egress []translate.Allowance) []string {
	// No range at all is a list too. The syncer refuses to start without one.
	if egress == nil {
		egress = []translate.Allowance{}
	}
	// Strings and numbers only, so this cannot fail.
	data, _ := json.Marshal(egress)
	return []string{"--egress=" + string(data)}
}
