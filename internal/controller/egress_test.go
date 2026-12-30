// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/testenv"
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
	// The host refuses this mark from a syncer, but an older one could have written it.
	empty := h.translated("narrow", "empty", toBlock("10.20.0.0/16"))
	empty.Annotations[translate.AnnotationUID] = ""
	if err := api.Update(t.Context(), empty); err != nil {
		t.Fatal(err)
	}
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
	check("empty")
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
	hidden := false
	h.Client = interceptor.NewClient(asOperator, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if strings.HasPrefix(list.GetObjectKind().GroupVersionKind().Kind, "NetworkPolicy") {
			hidden = true
			return nil
		}
		return c.List(ctx, list, opts...)
	}})
	h.setEgress("behind", `{"internet":false}`)
	h.mustReconcile("behind")
	h.mustReconcile("behind")
	if !hidden {
		t.Fatal("the second look does not use the cache")
	}
	p := &networkingv1.NetworkPolicy{}
	if h.get(p, names.WorkloadNamespace("behind"), "p"); len(p.Spec.Egress) != 0 {
		t.Errorf("%+v", p.Spec.Egress)
	}
}

// TestEgressIsNotAppliedAfterAnError fails one write of each kind after a change of the allowance.
func TestPoliciesAreReadInPages(t *testing.T) {
	h := newHarness(t)
	h.create(cluster("pages"))
	h.ready("pages")
	const count = policiesPerPage + 1
	for i := range count {
		h.translated("pages", fmt.Sprintf("p%d", i), toBlock("203.0.113.0/24"))
	}
	lists, listed := 0, 0
	h.APIReader = interceptor.NewClient(asOperator, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		err := c.List(ctx, list, opts...)
		if policies, ok := list.(*metav1.PartialObjectMetadataList); ok && err == nil {
			lists, listed = lists+1, listed+len(policies.Items)
			if len(policies.Items) > policiesPerPage {
				t.Errorf("one answer has %d policies", len(policies.Items))
			}
		}
		return err
	}})
	h.setEgress("pages", `{"internet":false}`)
	h.mustReconcile("pages")
	if lists != 2 || listed < count {
		t.Errorf("%d policies in %d lists", listed, lists)
	}
	for i := range count {
		p := &networkingv1.NetworkPolicy{}
		if h.get(p, names.WorkloadNamespace("pages"), fmt.Sprintf("p%d", i)); len(p.Spec.Egress) != 0 {
			t.Errorf("%s is not narrowed", p.Name)
		}
	}
	h.writes.Store(0)
	h.mustReconcile("pages")
	if n := h.writes.Load(); n != 0 || lists != 2 {
		t.Errorf("a settled cluster: %d writes, %d lists", n, lists)
	}
}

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

// TestTheOperatorHoldsNoPolicyOfASyncer runs the manager with the cache of the operator and looks at what the cache has.
func TestTheOperatorHoldsNoPolicyOfASyncer(t *testing.T) {
	h := newHarness(t)
	vc := h.create(cluster("cached"))
	h.ready("cached")
	workload := names.WorkloadNamespace("cached")
	h.translated("cached", "large", toBlock("203.0.113.0/24"))
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: workload, Name: "of-a-syncer", Labels: controlplane.Labels(vc, "")},
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}}}
	if err := api.Create(t.Context(), service); err != nil {
		t.Fatal(err)
	}

	options, err := CacheOptions()
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := ctrl.NewManager(testenv.As(hostConfig, operatorNamespace, operatorAccount), ctrl.Options{
		Scheme: api.Scheme(), Cache: options, Metrics: metricsserver.Options{BindAddress: "0"}, Controller: config.Controller{SkipNameValidation: new(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	// An informer that starts later than the cache is one that nothing registers here.
	kept := mgr.GetCache()
	seen := make(chan string, 1000)
	toName := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
		seen <- fmt.Sprintf("%T", obj)
		return nil
	})
	if err := ctrl.NewControllerManagedBy(mgr).Named("policies").WatchesMetadata(&networkingv1.NetworkPolicy{}, toName).
		Complete(reconcile.Func(func(context.Context, reconcile.Request) (reconcile.Result, error) { return reconcile.Result{}, nil })); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	if got := <-seen; got != "*v1.PartialObjectMetadata" {
		t.Errorf("the watch delivers %s", got)
	}
	if !kept.WaitForCacheSync(ctx) {
		t.Fatal("no cache")
	}

	reader, cached := &wholeReads{Reader: asOperator}, &wholeReads{Reader: mgr.GetClient()}
	h.Client, h.APIReader = cachedClient{mgr.GetClient(), cached}, reader
	h.setEgress("cached", `{"internet":false}`)
	reconciled := func() {
		t.Helper()
		if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 20*time.Second, true, func(context.Context) (bool, error) {
			vc := &v1alpha1.VirtualCluster{}
			return h.Get(ctx, client.ObjectKey{Name: "cached"}, vc) == nil && vc.Spec.Egress.Internet != nil && h.reconcile("cached") == nil, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	reconciled()
	p := &networkingv1.NetworkPolicy{}
	if h.get(p, workload, "large"); len(p.Spec.Egress) != 0 {
		t.Errorf("not narrowed: %+v", p.Spec.Egress)
	}
	if reader.lists != 0 || reader.gets["large"] == 0 {
		t.Errorf("%d lists of whole policies, reads %v", reader.lists, reader.gets)
	}
	version := p.ResourceVersion
	if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 20*time.Second, true, func(context.Context) (bool, error) {
		m := &metav1.PartialObjectMetadata{}
		m.SetGroupVersionKind(networkingv1.SchemeGroupVersion.WithKind("NetworkPolicy"))
		err := kept.Get(ctx, client.ObjectKeyFromObject(p), m)
		return err == nil && m.ResourceVersion == version && len(m.ManagedFields) == 0 && translated(m), nil
	}); err != nil {
		t.Fatal("the cache does not have the mark of the policy")
	}
	reconciled()
	reads := reader.gets["large"]
	reconciled()
	if reader.gets["large"] != reads {
		t.Error("a checked policy was read again")
	}

	if cached.lists != 0 || len(cached.gets) != 0 {
		t.Errorf("whole policies are read through the cache: %d lists, reads %v", cached.lists, cached.gets)
	}
	services := &corev1.ServiceList{}
	if err := kept.List(ctx, services, client.InNamespace(workload)); err != nil || len(services.Items) != 0 {
		t.Errorf("the cache holds %d Services of the syncer, %v", len(services.Items), err)
	}
	if err := kept.List(ctx, services, client.InNamespace(names.SystemNamespace("cached"))); err != nil || len(services.Items) == 0 {
		t.Errorf("the cache lacks the Services of the operator, %v", err)
	}
}

type cachedClient struct {
	client.Client
	reads *wholeReads
}

func (c cachedClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return c.reads.Get(ctx, key, obj, opts...)
}

func (c cachedClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return c.reads.List(ctx, list, opts...)
}

// wholeReads counts how the operator reads whole NetworkPolicies.
type wholeReads struct {
	client.Reader
	lists int
	gets  map[string]int
}

func (r *wholeReads) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*networkingv1.NetworkPolicy); ok {
		if r.gets == nil {
			r.gets = map[string]int{}
		}
		r.gets[key.Name]++
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func (r *wholeReads) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*networkingv1.NetworkPolicyList); ok {
		r.lists++
	}
	return r.Reader.List(ctx, list, opts...)
}
