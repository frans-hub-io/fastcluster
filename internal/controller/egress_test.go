// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

func TestEgressIsApplied(t *testing.T) {
	h := newHarness(t)
	h.Settings.HostCIDRs = []string{"10.1.0.0/16"}
	vc := cluster("egress")
	vc.Spec.Egress = v1alpha1.Egress{Internet: new(false), Allow: []v1alpha1.EgressRange{
		{CIDR: "10.1.2.0/24"},
		{CIDR: "198.51.100.0/24", Ports: []v1alpha1.EgressPort{{Protocol: corev1.ProtocolTCP, Port: 5432}}},
	}}
	h.create(vc)
	// check compares the two places that carry the allowance.
	check := func(cidrs ...string) {
		t.Helper()
		workload := names.WorkloadNamespace("egress")
		policy, namespace := &networkingv1.NetworkPolicy{}, &corev1.Namespace{}
		h.get(policy, workload, "workload-egress")
		h.get(namespace, "", workload)
		var open, listed []string
		for _, rule := range policy.Spec.Egress {
			if rule.To[0].IPBlock != nil {
				open = append(open, rule.To[0].IPBlock.CIDR)
			}
		}
		for _, entry := range strings.Fields(namespace.Annotations[names.AnnotationEgress]) {
			listed = append(listed, strings.Split(entry, ";")[0])
		}
		if !slices.Equal(open, cidrs) || !slices.Equal(listed, cidrs) {
			t.Errorf("policy %q, annotation %q, want %q", open, listed, cidrs)
		}
	}
	live := h.ready("egress")
	check("198.51.100.0/24")
	applied := meta.FindStatusCondition(live.Status.Conditions, v1alpha1.ConditionEgressApplied)
	if applied == nil || applied.Status != metav1.ConditionFalse || !strings.Contains(applied.Message, "10.1.2.0/24") || strings.Contains(applied.Message, "198.51.100.0/24") {
		t.Errorf("condition %+v", applied)
	}
	h.writes.Store(0)
	h.mustReconcile("egress")
	if n := h.writes.Load(); n != 0 {
		t.Errorf("%d writes on a settled cluster", n)
	}

	syncer, after := &appsv1.Deployment{}, &appsv1.Deployment{}
	h.get(syncer, names.SystemNamespace("egress"), names.ComponentSyncer)
	live.Spec.Egress = v1alpha1.Egress{Internet: new(true)}
	if err := api.Update(t.Context(), live); err != nil {
		t.Fatal(err)
	}
	live = h.mustReconcile("egress")
	check("0.0.0.0/0", "::/0")
	if !meta.IsStatusConditionTrue(live.Status.Conditions, v1alpha1.ConditionEgressApplied) {
		t.Errorf("conditions %+v", live.Status.Conditions)
	}
	h.get(after, names.SystemNamespace("egress"), names.ComponentSyncer)
	if after.Generation != syncer.Generation || h.reason("egress") != updateCurrent {
		t.Error("a change of the allowance restarts the syncer")
	}
}

// translated writes a policy as the syncer has written it under an older allowance.
func (h *harness) translated(cluster, name string, rules ...networkingv1.NetworkPolicyEgressRule) *networkingv1.NetworkPolicy {
	h.t.Helper()
	vc := &v1alpha1.VirtualCluster{}
	h.get(vc, "", cluster)
	p := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: names.WorkloadNamespace(cluster), Name: name, Labels: controlplane.Labels(vc, ""), Annotations: map[string]string{translate.AnnotationUID: "u"}},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}, Egress: rules,
		},
	}
	if err := api.Create(h.t.Context(), p); err != nil {
		h.t.Fatal(err)
	}
	return p
}

func toBlock(cidr string, except ...string) networkingv1.NetworkPolicyEgressRule {
	return networkingv1.NetworkPolicyEgressRule{To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: cidr, Except: except}}}}
}

func (h *harness) egress(cluster string) *metav1.Condition {
	h.t.Helper()
	vc := &v1alpha1.VirtualCluster{}
	h.get(vc, "", cluster)
	return meta.FindStatusCondition(vc.Status.Conditions, v1alpha1.ConditionEgressApplied)
}

func (h *harness) setEgress(name, egress string) {
	h.t.Helper()
	if err := api.Patch(h.t.Context(), cluster(name), client.RawPatch(types.MergePatchType, []byte(`{"spec":{"egress":`+egress+`}}`))); err != nil {
		h.t.Fatal(err)
	}
}

// TestOperatorNarrowsTranslatedPolicies has no syncer at all. The operator alone takes an allowance away.
func TestOperatorNarrowsTranslatedPolicies(t *testing.T) {
	h := newHarness(t)
	h.Settings.HostCIDRs = []string{"10.244.0.0/16"}
	vc := cluster("narrow")
	vc.Spec.Egress = v1alpha1.Egress{Internet: new(false), Allow: []v1alpha1.EgressRange{{CIDR: "10.20.0.0/16"}, {CIDR: "10.30.0.0/16"}}}
	h.create(vc)
	h.ready("narrow")
	pods := networkingv1.NetworkPolicyEgressRule{To: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}}}
	h.translated("narrow", "both", pods, toBlock("10.20.0.0/16"), toBlock("10.30.1.0/24"))
	h.translated("narrow", "kept", toBlock("10.30.0.0/16"))
	foreign := h.translated("narrow", "foreign", toBlock("10.20.0.0/16"))
	foreign.Annotations = nil
	if err := api.Update(t.Context(), foreign); err != nil {
		t.Fatal(err)
	}
	check := func(name string, want ...networkingv1.NetworkPolicyEgressRule) {
		t.Helper()
		p := &networkingv1.NetworkPolicy{}
		h.get(p, names.WorkloadNamespace("narrow"), name)
		if !equality.Semantic.DeepEqual(p.Spec.Egress, want) || p.Spec.PodSelector.MatchLabels["app"] != name || len(p.Spec.PolicyTypes) != 1 {
			t.Errorf("%s: %+v", name, p.Spec)
		}
	}
	settled := func() {
		t.Helper()
		h.writes.Store(0)
		h.mustReconcile("narrow")
		if n := h.writes.Load(); n != 0 {
			t.Errorf("%d writes without a change", n)
		}
	}
	settled()

	h.setEgress("narrow", `{"allow":[{"cidr":"10.30.0.0/16"}]}`)
	h.mustReconcile("narrow")
	check("both", pods, toBlock("10.30.1.0/24"))
	check("kept", toBlock("10.30.0.0/16"))
	check("foreign", toBlock("10.20.0.0/16"))
	if c := h.egress("narrow"); c.Status != metav1.ConditionTrue {
		t.Errorf("%+v", c)
	}
	settled()

	// A new node pool of the host, and an operator without a memory.
	h = h.restarted()
	h.Settings.HostCIDRs = append(h.Settings.HostCIDRs, "10.30.7.0/24")
	h.mustReconcile("narrow")
	check("kept", toBlock("10.30.0.0/16", "10.30.7.0/24"))
	settled()

	// Something writes a wide policy after the change.
	h.translated("narrow", "late", toBlock("0.0.0.0/0"))
	h.mustReconcile("narrow")
	check("late", toBlock("10.30.0.0/16", "10.30.7.0/24"))

	h.setEgress("narrow", `{"allow":[]}`)
	h.mustReconcile("narrow")
	check("both", pods)
	check("kept")
	check("late")
}

// TestPolicyThatCannotBeNarrowedIsEmptied refuses the first write, as the host does with a result that is too large.
func TestPolicyThatCannotBeNarrowedIsEmptied(t *testing.T) {
	h := newHarness(t)
	h.create(cluster("cut"))
	h.ready("cut")
	h.translated("cut", "large", toBlock("0.0.0.0/0"))
	p := &networkingv1.NetworkPolicy{}
	h.Client = interceptor.NewClient(asOperator, interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
		if p, ok := o.(*networkingv1.NetworkPolicy); ok && p.Name == "large" && len(p.Spec.Egress) > 0 {
			return apierrors.NewRequestEntityTooLargeError("limit")
		}
		return c.Update(ctx, o, opts...)
	}})
	h.mustReconcile("cut")
	h.get(p, names.WorkloadNamespace("cut"), "large")
	if len(p.Spec.Egress) != 0 || h.egress("cut").Status != metav1.ConditionTrue {
		t.Errorf("%+v", p.Spec)
	}
}

// TestNarrowingSurvivesAConcurrentWrite changes a policy between the look of the operator and its write.
func TestNarrowingSurvivesAConcurrentWrite(t *testing.T) {
	h := newHarness(t)
	h.create(cluster("race"))
	h.ready("race")
	h.translated("race", "p", toBlock("10.0.0.0/8"))
	raced := false
	h.Client = interceptor.NewClient(asOperator, interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
		if o.GetName() == "p" && !raced {
			raced = true
			live := &networkingv1.NetworkPolicy{}
			h.get(live, o.GetNamespace(), "p")
			live.Spec.Egress = append(live.Spec.Egress, toBlock("172.16.0.0/12"))
			if err := api.Update(ctx, live); err != nil {
				t.Error(err)
			}
		}
		return c.Update(ctx, o, opts...)
	}})
	h.mustReconcile("race")
	p := &networkingv1.NetworkPolicy{}
	h.get(p, names.WorkloadNamespace("race"), "p")
	if !raced || len(p.Spec.Egress) != 0 {
		t.Errorf("raced %v, %+v", raced, p.Spec.Egress)
	}
}

// TestNarrowingDoesNotTrustTheCache changes the allowance while the cache does not have a policy yet.
func TestNarrowingDoesNotTrustTheCache(t *testing.T) {
	h := newHarness(t)
	h.create(cluster("behind"))
	h.ready("behind")
	h.translated("behind", "p", toBlock("0.0.0.0/0", translate.Internet()[0].Except...))
	h.Client = interceptor.NewClient(asOperator, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if _, ok := list.(*networkingv1.NetworkPolicyList); ok {
			return nil
		}
		return c.List(ctx, list, opts...)
	}})
	h.setEgress("behind", `{"internet":false}`)
	h.mustReconcile("behind")
	p := &networkingv1.NetworkPolicy{}
	if h.get(p, names.WorkloadNamespace("behind"), "p"); len(p.Spec.Egress) != 0 {
		t.Errorf("%+v", p.Spec.Egress)
	}
}

// TestEgressIsNotAppliedAfterAnError fails one write of each kind after a change of the allowance.
func TestEgressIsNotAppliedAfterAnError(t *testing.T) {
	h := newHarness(t)
	h.create(cluster("early"))
	h.ready("early")
	h.translated("early", "translated", toBlock("0.0.0.0/0", translate.Internet()[0].Except...))
	before := &v1alpha1.VirtualCluster{}
	h.get(before, "", "early")
	h.setEgress("early", `{"internet":false}`)
	whole := h.Client
	for _, broken := range []string{names.WorkloadNamespace("early"), names.EgressPolicy, "translated"} {
		h.Client = interceptor.NewClient(asOperator, interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
			if o.GetName() == broken {
				return errors.New("no answer")
			}
			return c.Update(ctx, o, opts...)
		}})
		if err := h.reconcile("early"); err == nil {
			t.Fatalf("%s: no error", broken)
		}
		if c := h.egress("early"); c.Status != metav1.ConditionFalse || c.Reason != "ApplyFailed" {
			t.Errorf("%s was not written: %+v", broken, c)
		}
		vc := &v1alpha1.VirtualCluster{}
		if h.get(vc, "", "early"); vc.Status.ObservedGeneration != before.Generation {
			t.Errorf("%s: generation %d is observed after an error", broken, vc.Status.ObservedGeneration)
		}
	}
	h.Client = whole
	vc := h.mustReconcile("early")
	if c := h.egress("early"); c.Status != metav1.ConditionTrue || c.ObservedGeneration != vc.Generation || vc.Status.ObservedGeneration != vc.Generation {
		t.Errorf("%+v", c)
	}
}

// TestNeverOpenedInTheCRD compares the list of the operator with the rule in the CRD.
func TestNeverOpenedInTheCRD(t *testing.T) {
	for _, cidr := range translate.NeverOpened {
		vc := cluster("never")
		vc.Spec.Egress.Allow = []v1alpha1.EgressRange{{CIDR: cidr}}
		if err := api.Create(t.Context(), vc, client.DryRunAll); err == nil || !strings.Contains(err.Error(), "never opened") {
			t.Errorf("%s: %v", cidr, err)
		}
	}
}
