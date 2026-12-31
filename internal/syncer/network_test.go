// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/frans-hub-io/fastcluster/api/v1beta1"
	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

func (w *world) onHost(name string, obj client.Object) bool {
	return w.host.Get(context.Background(), client.ObjectKey{Namespace: w.workload(), Name: translate.HostName(w.namespace, name)}, obj) == nil
}

func (w *world) policy(name string, spec networkingv1.NetworkPolicySpec) *networkingv1.NetworkPolicy {
	w.Helper()
	p := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: name}, Spec: spec}
	w.must(w.virtual.Create(w.Context(), p))
	w.Cleanup(func() { _ = w.virtual.Delete(context.Background(), p) })
	return p
}

func TestNetworkPolicies(t *testing.T) {
	w := newWorld(t)
	w.start()
	w.pod("web", nil)
	w.run("web")
	isolated := func(pod, label string) bool { return w.hostPod(pod).Labels[label] == "true" }
	if isolated("web", translate.LabelIsolatedIngress) || isolated("web", translate.LabelIsolatedEgress) {
		t.Error("isolated without a policy")
	}

	partner := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: w.namespace + "-partner"}}
	w.must(w.virtual.Create(t.Context(), partner))
	policy := w.policy("web", networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
		Ingress: []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{
			{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"partner-of": w.namespace}}},
			{IPBlock: &networkingv1.IPBlock{CIDR: "10.0.0.0/8"}},
		}}},
	})
	host := &networkingv1.NetworkPolicy{}
	w.eventually("the policy is on the host", func() bool { return w.onHost("web", host) })
	if len(host.Spec.Ingress) != 0 || !slices.Equal(host.Spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}) {
		t.Errorf("host policy %+v", host.Spec)
	}
	w.eventually("the refused peer is reported", func() bool { return w.hasEvent(reasonPolicy, "spec.ingress[0].from[1].ipBlock") })
	w.eventually("the running Pod is isolated", func() bool { return isolated("web", translate.LabelIsolatedIngress) })
	if isolated("web", translate.LabelIsolatedEgress) {
		t.Error("egress is closed too")
	}
	w.pod("second", nil)
	w.eventually("the second Pod is on the host", func() bool { return w.hostPod("second") != nil })
	if !isolated("second", translate.LabelIsolatedIngress) {
		t.Error("a new Pod starts open")
	}

	partner.Labels = map[string]string{"partner-of": w.namespace}
	w.must(w.virtual.Update(t.Context(), partner))
	w.eventually("a new label of a namespace opens the policy", func() bool {
		return w.onHost("web", host) && len(host.Spec.Ingress) == 1 &&
			slices.Contains(host.Spec.Ingress[0].From[0].PodSelector.MatchExpressions[0].Values, translate.NamespaceHash(partner.Name))
	})

	w.must(w.virtual.Delete(t.Context(), policy))
	w.eventually("the policy is gone", func() bool { return !w.onHost("web", &networkingv1.NetworkPolicy{}) })
	w.eventually("the Pod is open again", func() bool { return !isolated("web", translate.LabelIsolatedIngress) })
}

// TestHostPolicyForSyncer uses the rights of the syncer directly, as if its translation was wrong.
func TestHostPolicyForSyncer(t *testing.T) {
	w := newWorld(t)
	base := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: w.workload(), Name: "workload"}}
	w.must(w.host.Create(t.Context(), base))
	syncer := mustClient(asHostSyncer(w))
	system := func(component string) networkingv1.NetworkPolicyPeer {
		return networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: names.SystemNamespace(w.Name)}},
			PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{names.LabelComponent: component}},
		}
	}
	block := func(cidr string, except ...string) networkingv1.NetworkPolicyPeer {
		return networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: cidr, Except: except}}
	}
	from := func(peers ...networkingv1.NetworkPolicyPeer) networkingv1.NetworkPolicySpec {
		return networkingv1.NetworkPolicySpec{Ingress: []networkingv1.NetworkPolicyIngressRule{{From: peers}}}
	}
	to := func(peers ...networkingv1.NetworkPolicyPeer) networkingv1.NetworkPolicySpec {
		return networkingv1.NetworkPolicySpec{Egress: []networkingv1.NetworkPolicyEgressRule{{To: peers, Ports: []networkingv1.NetworkPolicyPort{{Port: new(intstr.FromInt32(6443))}}}}}
	}
	anyPort := to(system("apiserver"))
	anyPort.Egress[0].Ports = nil
	pods := networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{}}
	private := translate.Internet()[0].Except
	w.eventually("both policies are active", func() bool {
		probe := func(reason string, labels map[string]string, finalizers ...string) bool {
			err := syncer.Create(t.Context(), &networkingv1.NetworkPolicy{
				ObjectMeta: metav1.ObjectMeta{Namespace: w.workload(), Name: "p", Labels: labels, Finalizers: finalizers, Annotations: map[string]string{translate.AnnotationUID: "u"}},
			}, client.DryRunAll)
			return err != nil && strings.Contains(err.Error(), reason)
		}
		return probe("the labels of its cluster", nil) && probe("adds no finalizers and owners", w.labels(), "example.com/x")
	})
	for name, c := range map[string]struct {
		spec   networkingv1.NetworkPolicySpec
		reason string
	}{
		"own Pods":                 {from(pods), ""},
		"API server":               {from(system("apiserver")), ""},
		"to API server":            {to(system("apiserver")), ""},
		"to DNS":                   {to(system("coredns")), ""},
		"to the internet":          {to(block("0.0.0.0/0", private...)), ""},
		"to a public block":        {to(block("203.0.113.0/24")), ""},
		"to public IPv6":           {to(block("2001:db8::/32")), ""},
		"from everywhere":          {from(), "must name its peers"},
		"to everywhere":            {to(), "must name its peers"},
		"from an address":          {from(block("203.0.113.0/24")), "address blocks"},
		"from the syncer":          {from(system("syncer")), "as a source in another namespace"},
		"from another namespace":   {from(networkingv1.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{}}), "as a source in another namespace"},
		"to the syncer":            {to(system("syncer")), "as destinations in another namespace"},
		"to another namespace":     {to(networkingv1.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{}, PodSelector: &metav1.LabelSelector{}}), "as destinations in another namespace"},
		"to API server, any port":  {anyPort, "as destinations in another namespace"},
		"to all addresses":         {to(block("0.0.0.0/0")), "spec.egress"},
		"to a range with one left": {to(block("0.0.0.0/0", private[1:]...)), "spec.egress"},
		"to a private address":     {to(block("192.168.7.0/24")), "spec.egress"},
		"to all IPv6":              {to(block("::/0")), "spec.egress"},
	} {
		c.spec.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress}
		err := syncer.Create(t.Context(), &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: w.workload(), Name: "p", Labels: w.labels(), Annotations: map[string]string{translate.AnnotationUID: "u"}}, Spec: c.spec,
		}, client.DryRunAll)
		if c.reason == "" && err != nil || c.reason != "" && (err == nil || !strings.Contains(err.Error(), c.reason)) {
			t.Errorf("%s: %v", name, err)
		}
	}

	for name, labels := range map[string]map[string]string{
		"no labels":       nil,
		"another cluster": {names.LabelCluster: w.Name, names.LabelClusterUID: "other"},
		"another name":    {names.LabelCluster: "other", names.LabelClusterUID: w.UID},
	} {
		err := syncer.Create(t.Context(), &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: w.workload(), Name: "p", Labels: labels, Annotations: map[string]string{translate.AnnotationUID: "u"}},
		}, client.DryRunAll)
		if err == nil || !strings.Contains(err.Error(), "the labels of its cluster") {
			t.Errorf("%s: %v", name, err)
		}
	}

	open := base.DeepCopy()
	open.Spec.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}
	open.Labels, open.Annotations = w.labels(), map[string]string{translate.AnnotationUID: "u"}
	for name, err := range map[string]error{
		"change": syncer.Patch(t.Context(), open, client.MergeFrom(base)),
		"delete": syncer.Delete(t.Context(), base),
		"create": syncer.Create(t.Context(), &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: w.workload(), Name: "own"}}),
	} {
		if err == nil || !strings.Contains(err.Error(), "only translated NetworkPolicies") {
			t.Errorf("%s of a policy of the operator: %v", name, err)
		}
	}
}

// TestHostPolicyForTheGateway uses the rights of the syncer directly. The Pods of the Gateway come from the namespace.
func TestHostPolicyForTheGateway(t *testing.T) {
	w := routedWorld(t)
	syncer := mustClient(asHostSyncer(w))
	try := func(change func(*networkingv1.NetworkPolicy)) error {
		p := &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: w.workload(), Name: "gateway.web", Labels: w.labels(), Annotations: map[string]string{translate.AnnotationUID: "u"}},
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{MatchLabels: translate.Labels(w.labels(), "shop", map[string]string{"app": "web"})},
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
				Ingress: []networkingv1.NetworkPolicyIngressRule{{
					From:  []networkingv1.NetworkPolicyPeer{*w.GatewayPods.DeepCopy()},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: new(corev1.ProtocolTCP), Port: new(intstr.FromInt32(8080))}, {Port: new(intstr.FromString("http"))}},
				}},
			},
		}
		change(p)
		return syncer.Create(t.Context(), p, client.DryRunAll)
	}
	type (
		policy = networkingv1.NetworkPolicy
		rule   = networkingv1.NetworkPolicyIngressRule
		peer   = networkingv1.NetworkPolicyPeer
	)
	w.eventually("the host has its rules", func() bool {
		return try(func(p *policy) { p.Spec.Ingress[0].From[0] = peer{NamespaceSelector: &metav1.LabelSelector{}} }) != nil
	})
	w.eventually("the host knows the Gateway", func() bool { return try(func(*policy) {}) == nil })
	for name, change := range map[string]func(*policy, *rule, *peer){
		"another namespace": func(_ *policy, _ *rule, from *peer) {
			from.NamespaceSelector.MatchLabels[corev1.LabelMetadataName] = "default"
		},
		"every namespace": func(_ *policy, _ *rule, from *peer) {
			from.NamespaceSelector.MatchLabels = nil
		},
		"another label": func(_ *policy, _ *rule, from *peer) {
			from.PodSelector.MatchLabels["app"] = "other"
		},
		"one requirement less": func(_ *policy, _ *rule, from *peer) {
			from.PodSelector.MatchExpressions = nil
		},
		"one value more": func(_ *policy, _ *rule, from *peer) {
			from.PodSelector.MatchExpressions[0].Values = append(from.PodSelector.MatchExpressions[0].Values, "x")
		},
		"another operator": func(_ *policy, _ *rule, from *peer) {
			from.PodSelector.MatchExpressions[0].Operator = metav1.LabelSelectorOpNotIn
		},
		"every Pod there": func(_ *policy, _ *rule, from *peer) {
			from.PodSelector = nil
		},
		"a second source": func(_ *policy, r *rule, _ *peer) {
			r.From = append(r.From, networkingv1.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{}})
		},
		"every port":       func(_ *policy, r *rule, _ *peer) { r.Ports = nil },
		"a whole protocol": func(_ *policy, r *rule, _ *peer) { r.Ports[0].Port = nil },
		"a range of ports": func(_ *policy, r *rule, _ *peer) { r.Ports[0].EndPort = new(int32(65535)) },
		"another protocol": func(_ *policy, r *rule, _ *peer) { r.Ports[0].Protocol = new(corev1.ProtocolUDP) },
		"every Pod here": func(p *policy, _ *rule, _ *peer) {
			p.Spec.PodSelector = metav1.LabelSelector{}
		},
	} {
		err := try(func(p *networkingv1.NetworkPolicy) { change(p, &p.Spec.Ingress[0], &p.Spec.Ingress[0].From[0]) })
		if err == nil || !strings.Contains(err.Error(), "as a source in another namespace") {
			t.Errorf("%s: %v", name, err)
		}
	}

	refused := func() bool {
		err := try(func(*networkingv1.NetworkPolicy) {})
		return err != nil && strings.Contains(err.Error(), "as a source in another namespace")
	}
	old := *w.GatewayPods
	w.useGateway("gateways/public/https", "gateways/app=proxy,version=2")
	w.GatewayPods = &old
	w.eventually("the Pods of an earlier Gateway are refused", refused)
	w.annotate(map[string]string{names.AnnotationRoutePods: ""})
	w.eventually("a cluster without the feature has no such source", refused)
}

// TestHostPolicyFollowsEgress uses the rights of the syncer directly too. The allowance comes from the namespace, which
// the syncer cannot change.
func TestHostPolicyFollowsEgress(t *testing.T) {
	w := newWorld(t)
	syncer := mustClient(asHostSyncer(w))
	vc := &v1beta1.VirtualCluster{ObjectMeta: metav1.ObjectMeta{Name: w.Name, UID: types.UID(w.UID)}}
	settings := controlplane.Settings{HostCIDRs: []string{"10.1.0.0/16", "2001:db8:1::/48"}}
	allow := func(egress v1beta1.Egress) []translate.Allowance {
		t.Helper()
		vc.Spec.Egress = egress
		return w.allow(vc, settings)
	}
	try := func(spec networkingv1.NetworkPolicySpec, annotations map[string]string) error {
		spec.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}
		all := map[string]string{translate.AnnotationUID: "u"}
		maps.Copy(all, annotations)
		return syncer.Create(t.Context(), &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: w.workload(), Name: "p", Labels: w.labels(), Annotations: all}, Spec: spec,
		}, client.DryRunAll)
	}
	to := func(ports []networkingv1.NetworkPolicyPort, cidr string, except ...string) networkingv1.NetworkPolicySpec {
		return networkingv1.NetworkPolicySpec{Egress: []networkingv1.NetworkPolicyEgressRule{{
			To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: cidr, Except: except}}}, Ports: ports,
		}}}
	}
	tcp := func(first, last int32) networkingv1.NetworkPolicyPort {
		p := networkingv1.NetworkPolicyPort{Port: new(intstr.FromInt32(first))}
		if last > first {
			p.EndPort = &last
		}
		return p
	}
	type ports = []networkingv1.NetworkPolicyPort
	sql := ports{tcp(5432, 0)}

	allow(v1beta1.Egress{Internet: new(false), Allow: []v1beta1.EgressRange{
		{CIDR: "10.0.0.0/8", Ports: []v1beta1.EgressPort{{Protocol: "TCP", Port: 5432}, {Protocol: "TCP", Port: 8000, EndPort: new(int32(8099))}}},
		{CIDR: "198.51.100.0/24"},
		{CIDR: "2001:db8::/32"},
	}})
	const refused = "spec.egress of the cluster"
	closed := func(spec networkingv1.NetworkPolicySpec) bool {
		err := try(spec, nil)
		return err != nil && strings.Contains(err.Error(), refused)
	}
	w.eventually("the host knows the allowance", func() bool { return closed(to(nil, "203.0.113.0/24")) })
	for name, c := range map[string]struct {
		spec   networkingv1.NetworkPolicySpec
		reason string
	}{
		"the whole entry":            {to(ports{tcp(5432, 0), tcp(8000, 8099)}, "10.0.0.0/8", "10.1.0.0/16", "10.96.0.0/12"), ""},
		"a part of it":               {to(ports{tcp(8010, 8020)}, "10.2.0.0/16"), ""},
		"an entry with every port":   {to(ports{tcp(1, 65535), {Protocol: new(corev1.ProtocolSCTP)}}, "198.51.100.7/32"), ""},
		"a wider exception":          {to(sql, "10.0.0.0/8", "10.0.0.0/14", "10.96.0.0/11"), ""},
		"IPv6":                       {to(nil, "2001:db8::/32", "2001:db8:1::/48"), ""},
		"every port":                 {to(nil, "10.2.0.0/16"), refused},
		"another port":               {to(ports{tcp(5433, 0)}, "10.2.0.0/16"), refused},
		"one of two ports":           {to(ports{tcp(5432, 0), tcp(22, 0)}, "10.2.0.0/16"), refused},
		"a range that starts before": {to(ports{tcp(7999, 8001)}, "10.2.0.0/16"), refused},
		"a range that ends after":    {to(ports{tcp(8099, 8100)}, "10.2.0.0/16"), refused},
		"another protocol":           {to(ports{{Protocol: new(corev1.ProtocolUDP), Port: new(intstr.FromInt32(5432))}}, "10.2.0.0/16"), refused},
		"a whole protocol":           {to(ports{{Protocol: new(corev1.ProtocolTCP)}}, "10.2.0.0/16"), refused},
		"a port with a name":         {to(ports{{Port: new(intstr.FromString("sql"))}}, "10.2.0.0/16"), refused},
		"without the exceptions":     {to(sql, "10.0.0.0/8"), refused},
		"with one exception":         {to(sql, "10.0.0.0/8", "10.1.0.0/16"), refused},
		"a part of an exception":     {to(sql, "10.0.0.0/8", "10.1.0.0/17", "10.96.0.0/12"), refused},
		"a node":                     {to(sql, "10.1.0.5/32"), refused},
		"a node over IPv6":           {to(nil, "2001:db8:1::5/128"), refused},
		"a wider range":              {to(nil, "198.51.0.0/16"), refused},
		"another range":              {to(nil, "203.0.113.0/24"), refused},
		"the internet":               {to(nil, "0.0.0.0/0", translate.Internet()[0].Except...), refused},
		"metadata":                   {to(nil, "169.254.169.254/32"), refused},
	} {
		err := try(c.spec, nil)
		if c.reason == "" && err != nil || c.reason != "" && (err == nil || !strings.Contains(err.Error(), c.reason)) {
			t.Errorf("%s: %v", name, err)
		}
	}

	open := map[string]string{names.AnnotationEgress: "0.0.0.0/0;;"}
	if err := try(to(nil, "203.0.113.0/24"), open); err == nil || !strings.Contains(err.Error(), refused) {
		t.Errorf("an allowance on the policy itself: %v", err)
	}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: w.workload()}}
	body := []byte(`{"metadata":{"annotations":{"` + names.AnnotationEgress + `":"0.0.0.0/0;;"}}}`)
	if err := syncer.Patch(t.Context(), namespace, client.RawPatch(types.MergePatchType, body)); !apierrors.IsForbidden(err) {
		t.Errorf("the syncer changes its allowance: %v", err)
	}

	// The largest allowance that the CRD takes must fit into the cost limit of a policy.
	settings.HostCIDRs = nil
	for i := range 16 {
		settings.HostCIDRs = append(settings.HostCIDRs, fmt.Sprintf("10.%d.0.0/16", i))
	}
	full := v1beta1.Egress{Internet: new(true)}
	for i := range 32 {
		entry := v1beta1.EgressRange{CIDR: fmt.Sprintf("%d.0.0.0/8", 20+i)}
		if i == 0 {
			entry.CIDR = "10.0.0.0/8"
		}
		for j := range int32(8) {
			entry.Ports = append(entry.Ports, v1beta1.EgressPort{Protocol: "TCP", Port: 1000 * (j + 1), EndPort: new(1000*(j+1) + 99)})
		}
		full.Allow = append(full.Allow, entry)
	}
	w.Egress = allow(full)
	w.eventually("the host knows the full allowance", func() bool { return try(to(nil, "203.0.113.0/24"), nil) == nil })
	virtual := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: "p"}, Spec: networkingv1.NetworkPolicySpec{Egress: []networkingv1.NetworkPolicyEgressRule{
		{}, {To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0"}}}},
	}}}
	host, _ := translate.NetworkPolicy(virtual, nil, w.options())
	blocks := 0
	for _, rule := range host.Spec.Egress {
		blocks += len(rule.To)
	}
	if blocks < 60 {
		t.Fatalf("%d address blocks", blocks)
	}
	if err := try(host.Spec, nil); err != nil {
		t.Errorf("a translated policy: %v", err)
	}

	w.must(w.host.Patch(t.Context(), namespace, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":null}}`))))
	w.eventually("without an allowance everything is closed", func() bool { return closed(to(nil, "203.0.113.0/24")) })
}

// allow does what the operator does for spec.egress on the host, without cutting translated policies.
func (w *world) allow(vc *v1beta1.VirtualCluster, settings controlplane.Settings) []translate.Allowance {
	w.Helper()
	allowed, problems := controlplane.Egress(vc, settings, []string{"10.96.0.0/12"})
	if len(problems) > 0 {
		w.Fatal(problems)
	}
	namespace := &corev1.Namespace{}
	w.must(w.host.Get(w.Context(), client.ObjectKey{Name: w.workload()}, namespace))
	namespace.Annotations = controlplane.Namespaces(vc, settings, allowed)[1].Annotations
	w.must(w.host.Update(w.Context(), namespace))
	for _, p := range controlplane.NetworkPolicies(vc, settings, allowed) {
		if p.Name == names.EgressPolicy {
			live := &networkingv1.NetworkPolicy{}
			w.must(w.host.Get(w.Context(), client.ObjectKeyFromObject(p), live))
			live.Spec = p.Spec
			w.must(w.host.Update(w.Context(), live))
		}
	}
	return allowed
}

func (w *world) cluster(allow ...string) (*v1beta1.VirtualCluster, controlplane.Settings) {
	vc := &v1beta1.VirtualCluster{ObjectMeta: metav1.ObjectMeta{Name: w.Name, UID: types.UID(w.UID)}}
	for _, cidr := range allow {
		vc.Spec.Egress.Allow = append(vc.Spec.Egress.Allow, v1beta1.EgressRange{CIDR: cidr})
	}
	return vc, controlplane.Settings{HostCIDRs: []string{"10.244.0.0/16"}}
}

// hostOpens reports whether the host policy of a virtual one has a rule for exactly this range.
func (w *world) hostOpens(policy, cidr string) bool {
	host := &networkingv1.NetworkPolicy{}
	return w.onHost(policy, host) && slices.ContainsFunc(host.Spec.Egress, func(r networkingv1.NetworkPolicyEgressRule) bool {
		return slices.ContainsFunc(r.To, func(p networkingv1.NetworkPolicyPeer) bool { return p.IPBlock != nil && p.IPBlock.CIDR == cidr })
	})
}

func toPeers(count int, peer networkingv1.NetworkPolicyPeer) networkingv1.NetworkPolicySpec {
	return networkingv1.NetworkPolicySpec{PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}, Egress: []networkingv1.NetworkPolicyEgressRule{
		{To: slices.Repeat([]networkingv1.NetworkPolicyPeer{peer}, count)},
	}}
}

var toEverything = networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0"}}

// TestPoliciesFollowTheAllowance changes spec.egress while the syncer runs.
func TestPoliciesFollowTheAllowance(t *testing.T) {
	const first, second = "10.20.0.0/16", "10.30.0.0/16"
	w := newWorld(t)
	w.allow(w.cluster(first))
	w.start()
	w.policy("wide", toPeers(1, toEverything))
	w.eventually("the first range is open", func() bool { return w.hostOpens("wide", first) })
	for _, step := range []struct{ open, closed string }{{second, first}, {first, second}} {
		w.allow(w.cluster(step.open))
		w.eventually(step.open+" is open", func() bool {
			return w.hostOpens("wide", step.open) && !w.hostOpens("wide", step.closed) && w.hostOpens("wide", "0.0.0.0/0")
		})
	}
	if w.hasEvent(reasonRejected, "") {
		t.Error("a change of the allowance is reported as a refusal")
	}
}

// TestHostStopsAnOldAllowance has a syncer that still translates with an allowance that was taken away.
func TestHostStopsAnOldAllowance(t *testing.T) {
	const private = "10.20.0.0/16"
	w := newWorld(t)
	syncer := mustClient(asHostSyncer(w))
	c := w.Cluster
	c.Egress = w.allow(w.cluster(private))
	virtual := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: "old", UID: "u"}, Spec: toPeers(1, toEverything)}
	wide, _ := translate.NetworkPolicy(virtual, nil, c.options())
	w.eventually("the host takes it", func() bool { return syncer.Create(t.Context(), wide.DeepCopy()) == nil })
	c.Egress = w.allow(w.cluster())
	narrow, _ := translate.NetworkPolicy(virtual, nil, c.options())
	live := &networkingv1.NetworkPolicy{}
	w.must(w.host.Get(t.Context(), client.ObjectKeyFromObject(wide), live))
	refused := func(change func(*networkingv1.NetworkPolicy)) bool {
		updated := live.DeepCopy()
		change(updated)
		err := syncer.Patch(t.Context(), updated, client.MergeFrom(live), client.DryRunAll)
		return err != nil && strings.Contains(err.Error(), "spec.egress of the cluster")
	}
	w.eventually("the host refuses it as it is", func() bool { return refused(func(*networkingv1.NetworkPolicy) {}) })
	if !refused(func(p *networkingv1.NetworkPolicy) { p.Annotations[names.Prefix+"note"] = "x" }) {
		t.Error("a change of something else keeps the old rules")
	}
	if refused(func(p *networkingv1.NetworkPolicy) { p.Spec = narrow.Spec }) || refused(func(p *networkingv1.NetworkPolicy) { p.Spec.Egress = nil }) {
		t.Error("the host refuses a narrower policy")
	}
	live.Spec = narrow.Spec
	w.must(w.host.Update(t.Context(), live))
	if !refused(func(p *networkingv1.NetworkPolicy) { p.Spec = wide.Spec }) {
		t.Error("the old syncer widens a policy again")
	}
}

// TestPolicyThatCannotBeWrittenIsClosed changes a policy to one that the translator or the host does not take.
func TestPolicyThatCannotBeWrittenIsClosed(t *testing.T) {
	selected := networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "x"}}}
	for name, c := range map[string]struct {
		spec         networkingv1.NetworkPolicySpec
		refuse       bool
		reason, text string
	}{
		"many blocks":         {toPeers(1000, toEverything), false, reasonPolicy, "larger than 64 KiB"},
		"many selectors":      {toPeers(7000, selected), false, reasonPolicy, "larger than 64 KiB"},
		"refused by the host": {toPeers(3, selected), true, reasonRejected, "refused by a host policy"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.start()
			if c.refuse {
				w.refuse(func(_ string, obj client.Object, host bool) error {
					if p, ok := obj.(*networkingv1.NetworkPolicy); ok && host && len(p.Spec.Egress) > 0 && len(p.Spec.Egress[0].To) == 3 {
						return forbidden(obj)
					}
					return nil
				})
			}
			change := func(p *networkingv1.NetworkPolicy, spec networkingv1.NetworkPolicySpec) {
				t.Helper()
				w.must(w.virtual.Get(t.Context(), client.ObjectKeyFromObject(p), p))
				p.Spec = spec
				w.must(w.virtual.Update(t.Context(), p))
			}
			p := w.policy("keep", toPeers(1, toEverything))
			w.eventually("the policy is on the host", func() bool { return w.hostOpens("keep", "0.0.0.0/0") })
			change(p, c.spec)
			host := &networkingv1.NetworkPolicy{}
			w.eventually("the policy is closed", func() bool { return w.onHost("keep", host) && len(host.Spec.Egress) == 0 })
			if host.Spec.PodSelector.MatchLabels[names.LabelClusterUID] != w.UID || !slices.Equal(host.Spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}) {
				t.Errorf("the closed policy is %+v", host.Spec)
			}
			w.eventually("the refusal is reported", func() bool { return w.hasEvent(c.reason, c.text) })
			change(p, toPeers(2, toEverything))
			w.eventually("the next version is open", func() bool { return w.hostOpens("keep", "0.0.0.0/0") })
		})
	}
}

// sliceStaysAway waits long enough for the syncer to copy a slice.
func (w *world) sliceStaysAway(name string) {
	w.Helper()
	for range 30 {
		if w.onHost(name, &discoveryv1.EndpointSlice{}) {
			w.Fatalf("the slice %s is on the host", name)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestHostPolicyForSlices uses the rights of the syncer directly. A slice must never reach a Service that a route can name.
func TestHostPolicyForSlices(t *testing.T) {
	w := newWorld(t)
	syncer := mustClient(asHostSyncer(w))
	slice := func(service, manager string) *discoveryv1.EndpointSlice {
		return &discoveryv1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{Namespace: w.workload(), GenerateName: "s-", Labels: map[string]string{
				discoveryv1.LabelServiceName: service, discoveryv1.LabelManagedBy: manager,
			}},
			AddressType: discoveryv1.AddressTypeIPv4, Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"203.0.113.10"}}},
		}
	}
	const only, unselected = "only for Services that were created without a selector", translate.UnselectedPrefix + "x"
	refused := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), only) {
			t.Errorf("%s: %v", what, err)
		}
	}
	w.eventually("the policy is active", func() bool {
		return syncer.Create(t.Context(), slice("web", translate.SliceManager), client.DryRunAll) != nil
	})
	refused("a slice for a Service with a selector", syncer.Create(t.Context(), slice("web", translate.SliceManager)))
	refused("a slice without a manager", syncer.Create(t.Context(), slice(unselected, "")))
	bare := slice(unselected, translate.SliceManager)
	bare.Labels = nil
	refused("a slice without labels", syncer.Create(t.Context(), bare))

	own := slice(unselected, translate.SliceManager)
	w.must(syncer.Create(t.Context(), own))
	moved := own.DeepCopy()
	moved.Labels[discoveryv1.LabelServiceName] = "web"
	refused("a slice that moves to another Service", syncer.Patch(t.Context(), moved, client.MergeFrom(own)))
	changed := own.DeepCopy()
	changed.Endpoints = nil
	w.must(syncer.Patch(t.Context(), changed, client.MergeFrom(own)))
	w.must(syncer.Delete(t.Context(), own))

	for _, service := range []string{"web", unselected} {
		made := slice(service, "endpointslice-controller.k8s.io")
		w.must(w.host.Create(t.Context(), made))
		changed := made.DeepCopy()
		changed.Endpoints = nil
		refused("a change of a slice of the host", syncer.Patch(t.Context(), changed, client.MergeFrom(made)))
		taken := made.DeepCopy()
		taken.Labels = slice(unselected, translate.SliceManager).Labels
		refused("taking over a slice of the host", syncer.Patch(t.Context(), taken, client.MergeFrom(made)))
		refused("deleting a slice of the host", syncer.Delete(t.Context(), made))
		w.must(w.host.Delete(t.Context(), made))
	}

	// The host computes the endpoints of a Service only while it has a selector and fits into its slices.
	service := func(change func(*corev1.Service)) *corev1.Service {
		s := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: w.workload(), Name: "web", Labels: w.labels()},
			Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "web"}, Ports: []corev1.ServicePort{{Name: "p", Port: 80}}}}
		change(s)
		return s
	}
	live := service(func(*corev1.Service) {})
	w.must(syncer.Create(t.Context(), live))
	for name, c := range map[string]struct {
		change func(*corev1.Service)
		reason string
	}{
		"another selector":  {func(s *corev1.Service) { s.Spec.Selector = map[string]string{"app": "db"} }, ""},
		"no selector":       {func(s *corev1.Service) { s.Spec.Selector = nil }, "has a selector"},
		"an empty selector": {func(s *corev1.Service) { s.Spec.Selector = map[string]string{} }, "has a selector"},
		"an external name": {func(s *corev1.Service) {
			s.Spec.Type, s.Spec.ExternalName, s.Spec.ClusterIP, s.Spec.ClusterIPs = corev1.ServiceTypeExternalName, "example.com", "", nil
		}, "only Services of the type ClusterIP"},
		"many ports": {func(s *corev1.Service) {
			for i := range int32(1000) {
				s.Spec.Ports = append(s.Spec.Ports, corev1.ServicePort{Name: fmt.Sprintf("p%d", i), Port: 1000 + i})
			}
		}, "at most 1000 ports"},
		"many labels": {func(s *corev1.Service) {
			for i := range 64 {
				s.Labels[fmt.Sprintf("example.com/%d", i)] = "x"
			}
		}, "at most 1000 ports and 64 labels"},
	} {
		changed := live.DeepCopy()
		c.change(changed)
		for what, err := range map[string]error{
			"create": syncer.Create(t.Context(), service(func(s *corev1.Service) { s.Name = "new"; c.change(s) }), client.DryRunAll),
			"change": syncer.Patch(t.Context(), changed, client.MergeFrom(live), client.DryRunAll),
		} {
			if c.reason == "" && err != nil || c.reason != "" && (err == nil || !strings.Contains(err.Error(), c.reason)) {
				t.Errorf("%s of a Service, %s: %.300v", what, name, err)
			}
		}
	}
	alone := service(func(s *corev1.Service) { s.Name, s.Spec.Selector = unselected, nil })
	if err := syncer.Create(t.Context(), alone, client.DryRunAll); err == nil || !strings.Contains(err.Error(), "has a selector") {
		t.Errorf("a Service with the prefix and without a selector: %v", err)
	}
	w.must(syncer.Delete(t.Context(), live))
}

// TestObjectsWithMetadataOfTheHost changes objects that another controller of the host has marked.
func TestObjectsWithMetadataOfTheHost(t *testing.T) {
	w := routedWorld(t)
	syncer := mustClient(asHostSyncer(w))
	meta := func() metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: w.workload(), Name: "kept", Labels: w.labels(), Annotations: map[string]string{translate.AnnotationUID: "u"}}
	}
	const added, managers = "adds no finalizers and owners", "too many field managers"
	w.eventually("the policy is active", func() bool {
		p := &networkingv1.NetworkPolicy{ObjectMeta: meta()}
		p.Finalizers = []string{"example.com/x"}
		err := syncer.Create(t.Context(), p, client.DryRunAll)
		return err != nil && strings.Contains(err.Error(), added)
	})
	merge := func(c client.Client, obj client.Object, body string, opts ...client.PatchOption) error {
		return c.Patch(t.Context(), obj.DeepCopyObject().(client.Object), client.RawPatch(types.MergePatchType, []byte(body)), opts...)
	}
	const owner = `{"apiVersion":"v1","kind":"ConfigMap","name":"%[1]s","uid":"%[1]s"}`
	one, other := fmt.Sprintf(owner, "one"), fmt.Sprintf(owner, "other")
	for _, c := range []struct {
		obj    client.Object
		change string
	}{
		{&networkingv1.NetworkPolicy{ObjectMeta: meta(), Spec: toPeers(1, networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{}})}, `{"spec":{"egress":null}}`},
		{&gatewayv1.HTTPRoute{ObjectMeta: meta(), Spec: w.routeSpecForHost()}, `{"spec":{"hostnames":["` + w.hostname("other") + `"]}}`},
	} {
		w.must(syncer.Create(t.Context(), c.obj))
		w.must(merge(w.host, c.obj, `{"metadata":{"finalizers":["example.com/one"],"ownerReferences":[`+one+`]}}`))
		if err := merge(syncer, c.obj, c.change); err != nil {
			t.Errorf("%T: the syncer cannot change it: %v", c.obj, err)
		}
		for name, body := range map[string]string{
			"a finalizer":         `{"metadata":{"finalizers":["example.com/one","example.com/other"]}}`,
			"another finalizer":   `{"metadata":{"finalizers":["example.com/other"]}}`,
			"an owner":            `{"metadata":{"ownerReferences":[` + one + `,` + other + `]}}`,
			"another owner":       `{"metadata":{"ownerReferences":[` + other + `]}}`,
			"a change of the one": `{"metadata":{"ownerReferences":[` + strings.Replace(one, `"name":"one"`, `"name":"x"`, 1) + `]}}`,
		} {
			if err := merge(syncer, c.obj, body, client.DryRunAll); err == nil || !strings.Contains(err.Error(), added) {
				t.Errorf("%T: %s: %v", c.obj, name, err)
			}
		}
		for i := range 6 {
			w.must(merge(w.host, c.obj, fmt.Sprintf(`{"metadata":{"annotations":{"%sx%d":"x"}}}`, names.Prefix, i), client.FieldOwner(fmt.Sprintf("m%d", i))))
		}
		if err := merge(syncer, c.obj, `{"metadata":{"labels":{"`+names.Prefix+`x":"y"}}}`); err != nil {
			t.Errorf("%T: the syncer cannot change an object with many field managers: %v", c.obj, err)
		}
		if err := merge(syncer, c.obj, `{"metadata":{"labels":{"`+names.Prefix+`z":"y"}}}`, client.FieldOwner("new")); err == nil || !strings.Contains(err.Error(), managers) {
			t.Errorf("%T: one more field manager: %v", c.obj, err)
		}
		w.must(merge(w.host, c.obj, `{"metadata":{"finalizers":null,"ownerReferences":null}}`))
		w.must(syncer.Delete(t.Context(), c.obj))
	}
}

// TestSyncerAddsNoFinalizersAndOwners has the kinds that the host does not keep small. A finalizer would hold the deletion
// of the cluster, so only what the host itself and the token of a Pod need is accepted.
func TestSyncerAddsNoFinalizersAndOwners(t *testing.T) {
	w := newWorld(t)
	syncer := mustClient(asHostSyncer(w))
	const added = "adds no finalizers and owners"
	meta := func() metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: w.workload(), Name: "kept", Labels: w.labels(), Annotations: map[string]string{translate.AnnotationUID: "u"}}
	}
	slice := meta()
	slice.Labels[discoveryv1.LabelManagedBy], slice.Labels[discoveryv1.LabelServiceName] = translate.SliceManager, "unselected-web"
	w.eventually("the policy is active", func() bool {
		c := &corev1.ConfigMap{ObjectMeta: meta()}
		c.Finalizers = []string{"example.com/x"}
		err := syncer.Create(t.Context(), c, client.DryRunAll)
		return err != nil && strings.Contains(err.Error(), added)
	})
	owner := func(kind, name, more string) string {
		return fmt.Sprintf(`{"apiVersion":"v1","kind":"%s","name":"%s","uid":"%s"%s}`, kind, name, name, more)
	}
	metadata := func(finalizers, owners string) string {
		return `{"metadata":{"finalizers":[` + finalizers + `],"ownerReferences":[` + owners + `]}}`
	}
	one := owner("ConfigMap", "one", "")
	for kind, obj := range map[string]client.Object{
		"pod": &corev1.Pod{ObjectMeta: meta(), Spec: corev1.PodSpec{
			ServiceAccountName: names.WorkloadServiceAccount, AutomountServiceAccountToken: new(false),
			Containers: []corev1.Container{{Name: "c", Image: "x", Resources: corev1.ResourceRequirements{Limits: translate.DefaultLimits}}},
		}},
		"secret":    &corev1.Secret{ObjectMeta: meta()},
		"configmap": &corev1.ConfigMap{ObjectMeta: meta()},
		"service":   &corev1.Service{ObjectMeta: meta(), Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "web"}, Ports: []corev1.ServicePort{{Port: 80}}}},
		"claim": &corev1.PersistentVolumeClaim{ObjectMeta: meta(), Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, StorageClassName: new("fast"),
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Mi")}},
		}},
		"slice": &discoveryv1.EndpointSlice{ObjectMeta: slice, AddressType: discoveryv1.AddressTypeIPv4},
	} {
		patch := func(c client.Client, body string, opts ...client.PatchOption) error {
			return c.Patch(t.Context(), obj.DeepCopyObject().(client.Object), client.RawPatch(types.MergePatchType, []byte(body)), opts...)
		}
		bad := obj.DeepCopyObject().(client.Object)
		bad.SetFinalizers([]string{"example.com/x"})
		if err := syncer.Create(t.Context(), bad, client.DryRunAll); err == nil || !strings.Contains(err.Error(), added) {
			t.Errorf("%s: created with a finalizer: %v", kind, err)
		}
		if err := syncer.Create(t.Context(), obj); err != nil {
			t.Errorf("%s: %v", kind, err)
			continue
		}
		own := ""
		if len(obj.GetFinalizers()) > 0 { // The API server adds one to a claim.
			own = `"` + obj.GetFinalizers()[0] + `",`
		}
		if want := kind == "claim"; (own != "") != want {
			t.Errorf("%s: finalizers of the API server: %v", kind, obj.GetFinalizers())
		}
		w.must(patch(w.host, metadata(own+`"example.com/one"`, one)))
		if err := patch(syncer, `{"metadata":{"annotations":{"`+names.Prefix+`x":"y"}}}`); err != nil {
			t.Errorf("%s: the syncer cannot change it: %v", kind, err)
		}
		for name, body := range map[string]string{
			"a finalizer":       metadata(own+`"example.com/one","example.com/other"`, one),
			"an owner":          metadata(own+`"example.com/one"`, one+","+owner("ConfigMap", "other", "")),
			"a Pod that blocks": metadata(own+`"example.com/one"`, one+","+owner("Pod", "app", `,"blockOwnerDeletion":true`)),
		} {
			if err := patch(syncer, body, client.DryRunAll); err == nil || !strings.Contains(err.Error(), added) {
				t.Errorf("%s: %s: %v", kind, name, err)
			}
		}
		err := patch(syncer, metadata(own+`"example.com/one"`, one+","+owner("Pod", "app", "")), client.DryRunAll)
		if kind == "secret" && err != nil || kind != "secret" && (err == nil || !strings.Contains(err.Error(), added)) {
			t.Errorf("%s: a Pod as its owner: %v", kind, err)
		}
		w.must(patch(w.host, `{"metadata":{"finalizers":null,"ownerReferences":null}}`))
	}
}

// TestSyncerAddsNoFinalizersAndOwnersToItsRecords has the two objects that the syncer writes in the system namespace.
func TestSyncerAddsNoFinalizersAndOwnersToItsRecords(t *testing.T) {
	w := newWorld(t)
	syncer := mustClient(asHostSyncer(w))
	system := names.SystemNamespace(w.Name)
	for kind, obj := range map[string]client.Object{
		"record": &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: system, Name: names.StateConfigMap}},
		"lease":  &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: system, Name: names.ComponentSyncer}},
	} {
		change := func(edit func(client.Object), opts ...client.UpdateOption) error {
			w.must(w.host.Get(t.Context(), client.ObjectKeyFromObject(obj), obj))
			changed := obj.DeepCopyObject().(client.Object)
			edit(changed)
			return syncer.Update(t.Context(), changed, opts...)
		}
		refused := func(err error) bool {
			return err != nil && strings.Contains(err.Error(), "adds no finalizers and owners")
		}
		finalizer := func(o client.Object) { o.SetFinalizers(append(o.GetFinalizers(), "example.com/x")) }
		w.eventually(kind+": a finalizer is refused", func() bool { return refused(change(finalizer, client.DryRunAll)) })
		if err := change(func(o client.Object) {
			o.SetOwnerReferences(append(o.GetOwnerReferences(), metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "one", UID: "one"}))
		}); !refused(err) {
			t.Errorf("%s: an owner: %v", kind, err)
		}
		if err := change(func(o client.Object) { o.SetAnnotations(map[string]string{names.Prefix + "x": "y"}) }); err != nil {
			t.Errorf("%s: the syncer cannot change it: %v", kind, err)
		}
		// What the host has added stays, and the syncer still writes.
		w.must(w.host.Get(t.Context(), client.ObjectKeyFromObject(obj), obj))
		finalizer(obj)
		w.must(w.host.Update(t.Context(), obj))
		if err := change(func(o client.Object) { o.SetAnnotations(nil) }); err != nil {
			t.Errorf("%s: with a finalizer of the host: %v", kind, err)
		}
		w.must(w.host.Get(t.Context(), client.ObjectKeyFromObject(obj), obj))
		obj.SetFinalizers(nil)
		w.must(w.host.Update(t.Context(), obj))
	}
}

// TestHostPolicyForSizes uses the rights of the syncer directly. The operator reads these objects of every cluster.
func TestHostPolicyForSizes(t *testing.T) {
	w := newWorld(t)
	syncer := mustClient(asHostSyncer(w))
	const size, metadata, keys, others = "at most 64 KiB", "metadata of the object is too large", "no other labels and annotations", "adds no finalizers and owners"
	values := func(text string, count int) networkingv1.NetworkPolicyPeer {
		return networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
			{Key: "a", Operator: metav1.LabelSelectorOpIn, Values: slices.Repeat([]string{text}, count)},
		}}}
	}
	labels := map[string]string{}
	for i := range 1000 {
		labels[fmt.Sprintf("example.com/%060d", i)] = strings.Repeat("x", 63)
	}
	many := func(set map[string]string) map[string]string {
		out := maps.Clone(set)
		for i := range 8 {
			out[fmt.Sprintf("%s%d", names.Prefix, i)] = "x"
		}
		return out
	}
	managed := func(count int, value string) []metav1.ManagedFieldsEntry {
		var fields []string
		for i := range count {
			fields = append(fields, fmt.Sprintf(`"f:%060d":%s`, i, value))
		}
		return []metav1.ManagedFieldsEntry{{Manager: "x", Operation: metav1.ManagedFieldsOperationUpdate, APIVersion: "networking.k8s.io/v1", Time: new(metav1.Now()),
			FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{` + strings.Join(fields, ",") + `}}`)}}}
	}
	w.eventually("both policies are active", func() bool {
		probe := func(change func(*networkingv1.NetworkPolicy)) bool {
			p := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: w.workload(), Name: "p", Labels: w.labels(), Annotations: map[string]string{translate.AnnotationUID: "u"}}}
			change(p)
			return syncer.Create(t.Context(), p, client.DryRunAll) != nil
		}
		return probe(func(p *networkingv1.NetworkPolicy) { p.Finalizers = []string{"example.com/x"} }) && probe(func(p *networkingv1.NetworkPolicy) { p.Annotations = nil })
	})
	port := networkingv1.NetworkPolicyPort{Port: new(intstr.FromInt32(80))}
	for name, c := range map[string]struct {
		change func(*networkingv1.NetworkPolicy)
		reason string
	}{
		"small": {func(p *networkingv1.NetworkPolicy) { p.Spec = toPeers(300, values("x", 10)) }, ""},
		"many peers": {func(p *networkingv1.NetworkPolicy) {
			p.Spec = toPeers(4000, networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{}})
		}, size},
		"many rules": {func(p *networkingv1.NetworkPolicy) {
			p.Spec.Ingress = slices.Repeat([]networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{values("x", 1)}}}, 4000)
		}, size},
		"many ports": {func(p *networkingv1.NetworkPolicy) {
			p.Spec = toPeers(1, values("x", 1))
			p.Spec.Egress[0].Ports = slices.Repeat([]networkingv1.NetworkPolicyPort{port}, 7000)
		}, size},
		"many port ranges": {func(p *networkingv1.NetworkPolicy) {
			p.Spec = toPeers(1, values("x", 1))
			p.Spec.Egress[0].Ports = slices.Repeat([]networkingv1.NetworkPolicyPort{{Port: new(intstr.FromInt32(60000)), EndPort: new(int32(65535))}}, 1500)
		}, size},
		"many exceptions": {func(p *networkingv1.NetworkPolicy) {
			p.Spec = toPeers(1, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: "203.0.113.0/24", Except: slices.Repeat([]string{"203.0.113.128/25"}, 4000)}})
		}, size},
		"a large selector of a peer": {func(p *networkingv1.NetworkPolicy) { p.Spec = toPeers(1, values(strings.Repeat("x", 60), 1100)) }, size},
		"labels of a peer": {func(p *networkingv1.NetworkPolicy) {
			p.Spec = toPeers(1, networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{MatchLabels: labels}})
		}, size},
		"a large selector of the policy": {func(p *networkingv1.NetworkPolicy) {
			p.Spec.PodSelector = *values(strings.Repeat("x", 60), 1100).PodSelector
		}, size},
		"many labels":        {func(p *networkingv1.NetworkPolicy) { p.Labels = many(p.Labels) }, metadata},
		"many annotations":   {func(p *networkingv1.NetworkPolicy) { p.Annotations = many(p.Annotations) }, metadata},
		"a large annotation": {func(p *networkingv1.NetworkPolicy) { p.Annotations[names.Prefix+"x"] = strings.Repeat("x", 300) }, metadata},
		"another label":      {func(p *networkingv1.NetworkPolicy) { p.Labels["example.com/x"] = "x" }, keys},
		"another annotation": {func(p *networkingv1.NetworkPolicy) { p.Annotations["example.com/x"] = "x" }, keys},
		"a finalizer":        {func(p *networkingv1.NetworkPolicy) { p.Finalizers = []string{"example.com/x"} }, others},
		"an owner": {func(p *networkingv1.NetworkPolicy) {
			p.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: "x", UID: "x"}}
		}, others},
		"a long list of managed fields": {func(p *networkingv1.NetworkPolicy) { p.ManagedFields = managed(200, `{}`) }, "list of managed fields is too large"},
		"deep managed fields":           {func(p *networkingv1.NetworkPolicy) { p.ManagedFields = managed(1, `{"f:c":{"f:d":{"f:e":{}}}}`) }, "list of managed fields is too large"},
		"few managed fields":            {func(p *networkingv1.NetworkPolicy) { p.ManagedFields = managed(10, `{}`) }, ""},
		"an empty mark":                 {func(p *networkingv1.NetworkPolicy) { p.Annotations[translate.AnnotationUID] = "" }, "only translated NetworkPolicies"},
	} {
		p := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: w.workload(), Name: "p", Labels: w.labels(), Annotations: map[string]string{translate.AnnotationUID: "u"}}}
		c.change(p)
		err := syncer.Create(t.Context(), p, client.DryRunAll)
		if c.reason == "" && err != nil || c.reason != "" && (err == nil || !strings.Contains(err.Error(), c.reason)) {
			t.Errorf("%s: %.300v", name, err)
		}
	}

	// The largest policy of each kind that the translator takes.
	onPorts := func(count int, port func(int) networkingv1.NetworkPolicyPort) networkingv1.NetworkPolicySpec {
		spec := toPeers(1, values("a", 1))
		for i := range count {
			p := port(i)
			p.Protocol = new(corev1.ProtocolTCP)
			spec.Egress[0].Ports = append(spec.Egress[0].Ports, p)
		}
		return spec
	}
	for name, build := range map[string]func(int) networkingv1.NetworkPolicySpec{
		"values": func(n int) networkingv1.NetworkPolicySpec { return toPeers(1, values("a", n)) },
		"peers":  func(n int) networkingv1.NetworkPolicySpec { return toPeers(n, values("a", 1)) },
		"ports": func(n int) networkingv1.NetworkPolicySpec {
			return onPorts(n, func(i int) networkingv1.NetworkPolicyPort {
				return networkingv1.NetworkPolicyPort{Port: new(intstr.FromInt32(int32(1 + i%9)))}
			})
		},
		"port ranges": func(n int) networkingv1.NetworkPolicySpec {
			return onPorts(n, func(int) networkingv1.NetworkPolicyPort {
				return networkingv1.NetworkPolicyPort{Port: new(intstr.FromInt32(1)), EndPort: new(int32(65535))}
			})
		},
		"names of ports": func(n int) networkingv1.NetworkPolicySpec {
			return onPorts(n, func(int) networkingv1.NetworkPolicyPort {
				return networkingv1.NetworkPolicyPort{Port: new(intstr.FromString("w"))}
			})
		},
		"address blocks": func(n int) networkingv1.NetworkPolicySpec {
			spec := toPeers(n, toEverything)
			for i := range spec.Egress[0].To {
				spec.Egress[0].To[i] = networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: fmt.Sprintf("8.%d.%d.0/24", i/256, i%256)}}
			}
			return spec
		},
	} {
		translated := func(n int) (*networkingv1.NetworkPolicy, bool) {
			host, problems := translate.NetworkPolicy(&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: "largest", UID: "u"}, Spec: build(n)}, nil, w.options())
			return host, len(problems) == 0
		}
		count := sort.Search(20000, func(n int) bool { _, ok := translated(n + 1); return !ok })
		host, ok := translated(count)
		if !ok || count < 100 {
			t.Fatalf("%d %s do not fit", count, name)
		}
		if err := syncer.Create(t.Context(), host, client.DryRunAll); err != nil {
			t.Errorf("the host refuses a policy with %d %s that the translator takes: %.300v", count, name, err)
		}
	}

	// Every field manager is an entry in the metadata.
	p := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: w.workload(), Name: "managers", Labels: w.labels(), Annotations: map[string]string{translate.AnnotationUID: "u"}}}
	w.must(syncer.Create(t.Context(), p))
	var err error
	for i := 0; i < 40 && err == nil; i++ {
		patch := &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"labels": map[string]any{names.LabelCluster: w.Name}}}}
		patch.SetAPIVersion("networking.k8s.io/v1")
		patch.SetKind("NetworkPolicy")
		patch.SetNamespace(p.Namespace)
		patch.SetName(p.Name)
		err = syncer.Apply(t.Context(), client.ApplyConfigurationFromUnstructured(patch), client.FieldOwner(fmt.Sprintf("m%d", i)))
	}
	if err == nil || !strings.Contains(err.Error(), "too many field managers") {
		t.Errorf("40 field managers: %v", err)
	}

	for _, obj := range []client.Object{
		&corev1.Service{Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "web"}, Ports: []corev1.ServicePort{{Port: 80}}}},
		&corev1.PersistentVolumeClaim{Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}}}},
	} {
		obj.SetNamespace(w.workload())
		obj.SetName("x")
		obj.SetLabels(w.labels())
		if err := syncer.Create(t.Context(), obj.DeepCopyObject().(client.Object), client.DryRunAll); err != nil {
			t.Errorf("%T: %v", obj, err)
		}
		obj.GetLabels()[names.LabelComponent] = names.ComponentAPIServer
		if err := syncer.Create(t.Context(), obj, client.DryRunAll); err == nil || !strings.Contains(err.Error(), "only the operator marks") {
			t.Errorf("%T as a component: %v", obj, err)
		}
	}
}

func TestEndpointSlices(t *testing.T) {
	w := newWorld(t)
	w.serve()
	w.pod("db", nil)
	w.run("db") // Its address is 198.51.100.77.
	w.must(w.virtual.Create(t.Context(), w.service("ext", func(s *corev1.Service) { s.Spec.Selector = nil })))
	w.confirmed("ext")
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Namespace: w.namespace, Name: "ext-1", Labels: map[string]string{discoveryv1.LabelServiceName: "ext"}},
		AddressType: discoveryv1.AddressTypeIPv4, Ports: []discoveryv1.EndpointPort{{Port: new(int32(80))}},
		Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"198.51.100.77"}}, {Addresses: []string{"10.96.0.1"}}},
	}
	w.must(w.virtual.Create(t.Context(), slice))
	host := &discoveryv1.EndpointSlice{}
	w.eventually("the slice is on the host", func() bool { return w.onHost("ext-1", host) && len(host.Endpoints) == 1 })
	if host.Endpoints[0].Addresses[0] != "198.51.100.77" || host.Labels[discoveryv1.LabelServiceName] != translate.ServiceName(w.namespace, "ext", false) {
		t.Errorf("host slice %+v", host)
	}
	w.eventually("the foreign address is reported", func() bool { return w.hasEvent(reasonEndpoint, "10.96.0.1") })

	// The address may go to another cluster as soon as the Pod is gone.
	w.must(w.virtual.Delete(t.Context(), w.virtualPod("db")))
	w.kubeletStop("db")
	w.eventually("the address of a deleted Pod is removed", func() bool { return w.onHost("ext-1", host) && len(host.Endpoints) == 0 })
	w.eventually("the new reason is reported although the slice is the same", func() bool { return w.hasEvent(reasonEndpoint, "198.51.100.77") })

	w.must(w.virtual.Delete(t.Context(), slice))
	w.eventually("the slice is gone", func() bool { return !w.onHost("ext-1", &discoveryv1.EndpointSlice{}) })

	w.must(w.virtual.Create(t.Context(), w.service("selected", nil)))
	w.confirmed("selected")
	extra := &discoveryv1.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Namespace: w.namespace, Name: "selected-1", Labels: map[string]string{discoveryv1.LabelServiceName: "selected"}},
		AddressType: discoveryv1.AddressTypeIPv4,
	}
	w.must(w.virtual.Create(t.Context(), extra))
	time.Sleep(500 * time.Millisecond)
	if w.onHost("selected-1", &discoveryv1.EndpointSlice{}) {
		t.Error("the host computes the endpoints of a Service with a selector itself")
	}

	// A host Service without any selector would keep the slices that the host made for the old one.
	selected := &corev1.Service{}
	w.must(w.virtual.Get(t.Context(), client.ObjectKey{Namespace: w.namespace, Name: "selected"}, selected))
	before := selected.DeepCopy()
	selected.Spec.Selector = nil
	w.must(w.virtual.Patch(t.Context(), selected, client.MergeFrom(before)))
	w.eventually("the host Service selects no Pod", func() bool {
		service := w.hostService("selected")
		return service.Spec.Selector[names.Prefix+"no-pods"] != "" && service.Spec.Selector[translate.LabelKey("app")] == ""
	})
	w.eventually("the developer learns why it has no endpoints", func() bool { return w.hasEvent(reasonSelector, "created with a selector") })
	w.sliceStaysAway("selected-1")
}

// copied puts the address of a running Pod into a host slice.
func (w *world) copied() {
	w.Helper()
	w.pod("db", nil)
	w.run("db") // Its address is 198.51.100.77.
	w.must(w.virtual.Create(w.Context(), w.service("ext", func(s *corev1.Service) { s.Spec.Selector = nil })))
	w.confirmed("ext")
	w.must(w.virtual.Create(w.Context(), w.slice("ext")))
	w.eventually("the address is on the host", func() bool { return len(w.addresses("ext-1")) == 1 })
}

func (w *world) slice(service string) *discoveryv1.EndpointSlice {
	return &discoveryv1.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Namespace: w.namespace, Name: service + "-1", Labels: map[string]string{discoveryv1.LabelServiceName: service}},
		AddressType: discoveryv1.AddressTypeIPv4, Ports: []discoveryv1.EndpointPort{{Port: new(int32(80))}},
		Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"198.51.100.77"}}},
	}
}

func (w *world) addresses(slice string) []string {
	host := &discoveryv1.EndpointSlice{}
	if !w.onHost(slice, host) {
		return nil
	}
	return sliceAddresses(host)
}

// finish ends the containers of a Pod. Its object stays.
func (w *world) finish(name string) {
	w.Helper()
	host := w.hostPod(name)
	host.Status.Phase, host.Status.ContainerStatuses = corev1.PodSucceeded, nil
	w.must(w.host.Status().Update(w.Context(), host))
}

func TestAddressesAreRemovedWhilePaused(t *testing.T) {
	w := newWorld(t)
	w.serve()
	w.copied()
	w.forgetDatabase()
	w.stop()
	w.start()
	state := &corev1.ConfigMap{}
	w.eventually("the syncer is paused", func() bool {
		w.must(w.host.Get(t.Context(), client.ObjectKey{Namespace: names.SystemNamespace(w.Name), Name: names.StateConfigMap}, state))
		return state.Data[keyPaused] != ""
	})
	if len(w.addresses("ext-1")) != 1 {
		t.Error("the address of a running Pod was removed")
	}
	w.finish("db")
	w.eventually("the address is removed", func() bool { return len(w.addresses("ext-1")) == 0 })
	if !w.onHost("ext-1", &discoveryv1.EndpointSlice{}) {
		t.Error("the slice was deleted")
	}
}

// TestAddressesAreRemovedWithoutTheVirtualAPI runs only what a syncer runs while it waits for the virtual API server.
func TestAddressesAreRemovedWithoutTheVirtualAPI(t *testing.T) {
	for name, finished := range map[string]bool{"before the start": true, "after the start": false} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.serve()
			w.copied()
			w.stop()
			if finished {
				w.finish("db")
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := w.trim(ctx)
			defer func() { cancel(); <-done }()
			if !finished {
				time.Sleep(time.Second)
				if len(w.addresses("ext-1")) != 1 {
					t.Error("the address of a running Pod was removed")
				}
				w.finish("db")
			}
			w.eventually("the address is removed", func() bool { return len(w.addresses("ext-1")) == 0 })
		})
	}
}

func TestAcceptedObjectIsNoRefusal(t *testing.T) {
	if result, err := refusedObject(t.Context(), nil, nil, nil); err != nil || !result.IsZero() {
		t.Errorf("%+v, %v", result, err)
	}
}

// TestSlicesFollowTheHostService keeps the host Service behind the virtual one.
func TestSlicesFollowTheHostService(t *testing.T) {
	w := newWorld(t)
	w.serve()
	w.pod("db", nil)
	w.run("db")
	w.must(w.virtual.Create(t.Context(), w.service("s", func(s *corev1.Service) { s.Spec.Selector = nil })))
	w.confirmed("s")
	selector := func(value map[string]string) {
		s := w.virtualService("s")
		before := s.DeepCopy()
		s.Spec.Selector = value
		w.must(w.virtual.Patch(t.Context(), s, client.MergeFrom(before)))
	}
	selector(map[string]string{"app": "web"})
	w.eventually("the host Service selects Pods", func() bool { return !translate.TakesSlices(w.hostService("s")) })
	w.must(w.virtual.Create(t.Context(), w.slice("s")))
	hold := func(verb string, obj client.Object, host bool) error {
		if _, ok := obj.(*corev1.Service); ok && host {
			return apierrors.NewServiceUnavailable("later")
		}
		return nil
	}
	w.refuse(hold)
	selector(nil)
	time.Sleep(time.Second)
	if translate.TakesSlices(w.hostService("s")) || w.onHost("s-1", &discoveryv1.EndpointSlice{}) {
		t.Error("the copy is next to the endpoints of the host")
	}
	w.refuse(func(string, client.Object, bool) error { return nil })
	w.eventually("the copy comes after the host Service", func() bool { return len(w.addresses("s-1")) == 1 })
	selector(map[string]string{"app": "web"})
	w.eventually("the copy goes when the selector is back", func() bool { return !w.onHost("s-1", &discoveryv1.EndpointSlice{}) })
}

func TestHostEvents(t *testing.T) {
	w := newWorld(t)
	w.start()
	w.pod("web", func(p *corev1.Pod) {
		p.Spec.Volumes = []corev1.Volume{{Name: "v", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "db"}}}}
	})
	w.run("web")
	pod := w.hostPod("web")
	report := func(name, reason, message string, uid string) *corev1.Event {
		e := &corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Namespace: w.workload(), Name: name},
			InvolvedObject: corev1.ObjectReference{Kind: "Pod", APIVersion: "v1", Namespace: w.workload(), Name: pod.Name, UID: pod.UID},
			Type:           corev1.EventTypeWarning, Reason: reason, Message: message, Count: 1, FirstTimestamp: metav1.Now(), LastTimestamp: metav1.Now(),
			Source: corev1.EventSource{Component: "kubelet", Host: "host-1"},
		}
		if uid != "" {
			e.InvolvedObject.UID = "22222222-2222-2222-2222-222222222222"
		}
		w.must(w.host.Create(t.Context(), e))
		return e
	}
	report("mount", "FailedMount", `MountVolume.SetUp failed for volume "v" : secret "`+translate.HostName(w.namespace, "db")+`" not found`, "")
	report("driver", "FailedAttachVolume", `AttachVolume.Attach failed: rpc error: storage-7.example.com refused`, "")
	report("agent", "PolicyViolation", "agent-7.example.com found something", "")
	report("other", "Foreign", "of a Pod with another UID", "other")
	schedule := report("schedule", "FailedScheduling", pod.Namespace+"/"+pod.Name+": 1 node(s) had untolerated taint {rack: 7}.", "")

	w.eventually("the names are translated", func() bool { return w.hasEvent("FailedMount", `secret "db" not found`) })
	w.eventually("the taint is hidden", func() bool {
		return w.hasEvent("FailedScheduling", w.namespace+"/web: 1 node(s) had untolerated taint .")
	})
	w.eventually("the message of the driver is hidden", func() bool { return w.hasEvent("FailedAttachVolume", "an administrator can see the reason") })
	w.eventually("the message of an unknown program is hidden", func() bool { return w.hasEvent("PolicyViolation", "an administrator can see the details") })
	schedule.Count = 5
	w.must(w.host.Update(t.Context(), schedule))
	w.eventually("a repeated Event is counted", func() bool {
		events := &corev1.EventList{}
		w.must(w.virtual.List(context.Background(), events, client.InNamespace(w.namespace)))
		return slices.ContainsFunc(events.Items, func(e corev1.Event) bool { return e.Reason == "FailedScheduling" && e.Count == 5 })
	})
	if w.hasEvent("Foreign", "") || w.hasEvent("", "storage-7") || w.hasEvent("", "agent-7") || w.hasEvent("", w.workload()) {
		t.Error("an Event shows what belongs to the host")
	}
}
