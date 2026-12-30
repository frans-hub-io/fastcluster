// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/testenv"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

func (h *harness) syncer(cluster string) client.Client {
	h.t.Helper()
	c, err := client.New(testenv.As(hostConfig, names.SystemNamespace(cluster), names.ComponentSyncer), client.Options{Scheme: api.Scheme()})
	if err != nil {
		h.t.Fatal(err)
	}
	return c
}

// openBlock is the address block in every largestPolicy. The policy changes when spec.egress does not allow it any more.
const openBlock = "203.0.113.0/24"

// largestPolicy returns the NetworkPolicy that takes the most memory of those that the host admits from a syncer: a list of
// empty strings, which are three bytes each for the admission policy, and sixteen and more in a process.
func largestPolicy(vc *v1alpha1.VirtualCluster, name string) *networkingv1.NetworkPolicy {
	p := &networkingv1.NetworkPolicy{ObjectMeta: largestMetadata(vc, name, "networking.k8s.io/v1")}
	p.Spec.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}
	p.Spec.PodSelector.MatchLabels = map[string]string{"example.com/load": "none"}
	p.Spec.Egress = []networkingv1.NetworkPolicyEgressRule{{To: []networkingv1.NetworkPolicyPeer{
		{IPBlock: &networkingv1.IPBlock{CIDR: openBlock}},
		{PodSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
			{Key: "a", Operator: metav1.LabelSelectorOpIn, Values: slices.Repeat([]string{""}, 21700)},
		}}},
	}}}
	return p
}

// largestRoute returns a route with as many parts as the Gateway API takes. Its values are longer as JSON than for the
// admission policy.
func largestRoute(vc *v1alpha1.VirtualCluster, name string, gateway controlplane.Gateway) *gatewayv1.HTTPRoute {
	r := &gatewayv1.HTTPRoute{ObjectMeta: largestMetadata(vc, name, "gateway.networking.k8s.io/v1")}
	listener := gateway.Listener
	r.Spec.ParentRefs = []gatewayv1.ParentReference{{
		Namespace: new(gatewayv1.Namespace(listener.Namespace)), Name: gatewayv1.ObjectName(listener.Name), SectionName: new(gatewayv1.SectionName(listener.Section)),
	}}
	r.Spec.Hostnames = []gatewayv1.Hostname{gatewayv1.Hostname(name + "--" + vc.Name + "." + gateway.Domain)}
	backend := gatewayv1.HTTPBackendRef{}
	backend.Name, backend.Port = "web", new(gatewayv1.PortNumber(80))
	for range 16 {
		rule := gatewayv1.HTTPRouteRule{BackendRefs: []gatewayv1.HTTPBackendRef{backend}}
		for range 8 {
			match := gatewayv1.HTTPRouteMatch{}
			for i := range 16 {
				match.Headers = append(match.Headers, gatewayv1.HTTPHeaderMatch{Name: gatewayv1.HTTPHeaderName(fmt.Sprintf("h%02d", i)), Value: strings.Repeat("<", 7)})
			}
			rule.Matches = append(rule.Matches, match)
		}
		r.Spec.Rules = append(r.Spec.Rules, rule)
	}
	return r
}

func largestMetadata(vc *v1alpha1.VirtualCluster, name, apiVersion string) metav1.ObjectMeta {
	m := metav1.ObjectMeta{
		Namespace: names.WorkloadNamespace(vc.Name), Name: name, Labels: controlplane.Labels(vc, ""), Annotations: map[string]string{translate.AnnotationUID: "u"},
	}
	for i := len(m.Labels); i < 8; i++ {
		m.Labels[fmt.Sprintf("%sload-%d", names.Prefix, i)] = strings.Repeat("x", 63)
	}
	for i := len(m.Annotations); i < 8; i++ {
		m.Annotations[fmt.Sprintf("%sload-%d", names.Prefix, i)] = strings.Repeat("<", 253)
	}
	var fields []string
	for i := range 900 {
		fields = append(fields, fmt.Sprintf(`"f:%05d":{}`, i))
	}
	for i := range 3 { // The API server adds the fourth.
		m.ManagedFields = append(m.ManagedFields, metav1.ManagedFieldsEntry{
			Manager: fmt.Sprintf("load-%d", i), Operation: metav1.ManagedFieldsOperationUpdate, APIVersion: apiVersion,
			FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:annotations":{` + strings.Join(fields, ",") + `}}}`)},
		})
	}
	return m
}

// TestLargestObjects shows that the objects of the memory tests are admitted, and hardly larger ones are not.
func TestLargestObjects(t *testing.T) {
	h := newHarness(t)
	vc := h.routed("largest")
	h.ready("largest")
	syncer := h.syncer("largest")
	policy, route := largestPolicy(vc, "p"), largestRoute(vc, "r", h.Settings.AppGateway)
	for _, obj := range []client.Object{policy, route} {
		if err := syncer.Create(t.Context(), obj.DeepCopyObject().(client.Object), client.DryRunAll); err != nil {
			t.Errorf("%T: %.500v", obj, err)
		}
	}
	values := &policy.Spec.Egress[0].To[1].PodSelector.MatchExpressions[0].Values
	*values = append(*values, make([]string, 400)...)
	for i := range route.Spec.Rules[0].Matches {
		route.Spec.Rules[0].Matches[i].Headers[0].Value += fmt.Sprintf("%01024d", i)
	}
	for _, obj := range []client.Object{policy, route} {
		refused(t, fmt.Sprintf("a larger %T", obj), "at most 64 KiB", syncer.Create(t.Context(), obj, client.DryRunAll))
	}
}

// TestOperatorMemory measures the operator with four clusters that hold as much as the host admits. It takes
// gigabytes in the API server, so it runs only when FASTCLUSTER_LOAD is set. TestLargestObjects shows that a syncer may write them.
func TestOperatorMemory(t *testing.T) {
	if os.Getenv("FASTCLUSTER_LOAD") == "" {
		t.Skip("FASTCLUSTER_LOAD is not set")
	}
	const policies, routes, limit = 190, 50, 256 << 20
	h := newHarness(t)
	h.events.Events = make(chan string, 100000)
	all := []string{"load-0", "load-1", "load-2", "load-3"}
	var writers sync.WaitGroup
	for _, name := range all {
		vc := h.routed(name)
		h.ready(name)
		writers.Go(func() {
			for i := range policies {
				if err := api.Create(t.Context(), largestPolicy(vc, fmt.Sprintf("p%03d", i))); err != nil {
					t.Errorf("policy %d: %.300v", i, err)
					return
				}
			}
			for i := range routes {
				if err := api.Create(t.Context(), largestRoute(vc, fmt.Sprintf("r%02d", i), h.Settings.AppGateway)); err != nil {
					t.Errorf("route %d: %.300v", i, err)
					return
				}
			}
		})
	}
	writers.Wait()
	if t.Failed() {
		return
	}
	for _, obj := range []client.Object{&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "p000"}}, &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: "r00"}}} {
		h.get(obj, names.WorkloadNamespace(all[0]), obj.GetName())
		data, _ := json.Marshal(obj)
		t.Logf("%T: %d KiB as JSON", obj, len(data)>>10)
	}

	h.narrowed.Clear() // A new operator knows nothing.
	stop := peakMemory()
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
	h.Client, h.APIReader, h.Concurrency = mgr.GetClient(), mgr.GetAPIReader(), 4
	if err := h.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	defer func() { cancel(); <-done }()
	report := func(what string, began time.Time) {
		heap, sys := stop()
		t.Logf("%s: %s, peak heap %d MiB, process %d MiB", what, time.Since(began).Round(time.Second), heap>>20, sys>>20)
		if heap > limit/2 {
			t.Errorf("%s: the heap is above half of the limit of the chart, which the garbage collector may double", what)
		}
		stop = peakMemory()
	}
	closed := func() bool {
		for _, name := range all {
			vc := &v1alpha1.VirtualCluster{}
			if api.Get(ctx, client.ObjectKey{Name: name}, vc) != nil || vc.Status.ObservedGeneration != vc.Generation || h.egress(name) == nil || h.egress(name).Status != metav1.ConditionTrue {
				return false
			}
			if _, looked := h.narrowed.Load(vc.UID); !looked {
				return false
			}
		}
		return true
	}
	wantClosed := func() {
		t.Helper()
		if err := wait.PollUntilContextTimeout(ctx, time.Second, 5*time.Minute, true, func(context.Context) (bool, error) { return closed(), nil }); err != nil {
			t.Fatal(err)
		}
	}
	began := time.Now()
	wantClosed()
	report("a new operator reads everything", began)
	began = time.Now()
	for _, name := range all {
		h.setEgress(name, `{"internet":false}`)
	}
	wantClosed()
	report("every policy is narrowed", began)
}

// peakMemory samples the memory of this process until stop is called.
func peakMemory() (stop func() (heap, sys uint64)) {
	runtime.GC()
	var heap, sys uint64
	done, ended := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		for {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			heap, sys = max(heap, m.HeapAlloc), max(sys, m.Sys-m.HeapReleased)
			select {
			case <-done:
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	return func() (uint64, uint64) {
		close(done)
		<-ended
		return heap, sys
	}
}
