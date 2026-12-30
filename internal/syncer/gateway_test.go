// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

// open returns the ports on which the Gateway reaches the Pods of a Service, after a look at the rest of the policy.
func (w *world) open(service string) string {
	w.Helper()
	p := &networkingv1.NetworkPolicy{}
	key := client.ObjectKey{Namespace: w.workload(), Name: translate.GatewayPolicyName(translate.ServiceName(w.namespace, service, true))}
	if err := w.host.Get(w.Context(), key, p); err != nil {
		w.must(client.IgnoreNotFound(err))
		return ""
	}
	if len(p.Spec.Ingress) != 1 || !equality.Semantic.DeepEqual(p.Spec.Ingress[0].From, []networkingv1.NetworkPolicyPeer{*w.GatewayPods}) || len(p.Spec.PodSelector.MatchLabels) < 4 {
		w.Errorf("policy %+v", p.Spec)
	}
	var ports []string
	for _, port := range p.Spec.Ingress[0].Ports {
		ports = append(ports, port.Port.String())
	}
	return strings.Join(ports, " ")
}

// opened returns how many Services have such a policy.
func (w *world) opened() int {
	w.Helper()
	list := &networkingv1.NetworkPolicyList{}
	w.must(w.host.List(w.Context(), list, client.InNamespace(w.workload())))
	return len(slices.DeleteFunc(list.Items, func(p networkingv1.NetworkPolicy) bool {
		_, ok := translate.GatewayPolicyService(p.Name)
		return !ok
	}))
}

func (w *world) changeService(name string, change func(*corev1.Service)) {
	w.Helper()
	s := w.virtualService(name)
	before := s.DeepCopy()
	change(s)
	w.must(w.virtual.Patch(w.Context(), s, client.MergeFrom(before)))
}

// acceptRoute waits for the host route and plays the Gateway.
func (w *world) acceptRoute(name string, status metav1.ConditionStatus) {
	w.Helper()
	w.eventually(name+" is on the host", func() bool { return w.hostRoute(name) != nil })
	w.gatewaySays(name, metav1.Condition{Type: "Accepted", Status: status, Reason: "Accepted"}, metav1.Condition{Type: "ResolvedRefs", Status: "True", Reason: "ResolvedRefs"})
}

func TestTheGatewayReachesOnlyRoutedPorts(t *testing.T) {
	w := routedWorld(t)
	w.serve()
	w.routeKind()
	w.must(w.virtual.Create(t.Context(), w.service("web", func(s *corev1.Service) {
		s.Spec.Ports = []corev1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromString("http")}, {Name: "admin", Port: 81, TargetPort: intstr.FromInt32(9090)}, {Name: "metrics", Port: 82}}
	})))
	w.confirmed("web")
	w.must(w.virtual.Create(t.Context(), w.service("private", nil)))
	w.confirmed("private")
	// The developer has a policy with the name of the Service. It is another object.
	w.must(w.virtual.Create(t.Context(), &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: "web"}, Spec: networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}, PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
	}}))
	second := route(w.namespace, "admin", w.hostname("admin"))
	second.Spec.Rules[0].BackendRefs[0].Port = new(gatewayv1.PortNumber(81))
	w.must(w.virtual.Create(t.Context(), route(w.namespace, "web", w.hostname("web"))))
	w.must(w.virtual.Create(t.Context(), second))
	w.eventually("both routes are on the host", func() bool { return w.hostRoute("web") != nil && w.hostRoute("admin") != nil })
	w.eventually("the Gateway has not answered", func() bool {
		return w.says("web", gatewayv1.RouteConditionAccepted, metav1.ConditionUnknown, "Pending")
	})
	if n := w.opened(); n != 0 {
		t.Errorf("%d Services are open before the Gateway accepts a route", n)
	}

	w.acceptRoute("web", metav1.ConditionTrue)
	w.eventually("the port of the route is open", func() bool { return w.open("web") == "http" })
	w.eventually("the developer sees it", func() bool {
		return w.says("web", gatewayv1.RouteConditionResolvedRefs, metav1.ConditionTrue, "ResolvedRefs")
	})
	w.acceptRoute("admin", metav1.ConditionTrue)
	w.eventually("the port of the second route too", func() bool { return w.open("web") == "http 9090" })
	w.changeRoute("admin", func(r *gatewayv1.HTTPRoute) { r.Spec.Rules[0].BackendRefs[0].Port = new(gatewayv1.PortNumber(82)) })
	w.eventually("it follows the route", func() bool { return w.open("web") == "http 82" })
	w.changeService("web", func(s *corev1.Service) { s.Spec.Ports[0].TargetPort = intstr.FromInt32(8080) })
	w.eventually("and the Service", func() bool { return w.open("web") == "8080 82" })
	w.changeService("web", func(s *corev1.Service) { s.Spec.Selector = map[string]string{"app": "web", "track": "new"} })
	w.eventually("with its selector", func() bool {
		p := &networkingv1.NetworkPolicy{}
		host := w.hostService("web")
		w.must(w.host.Get(t.Context(), client.ObjectKey{Namespace: w.workload(), Name: translate.GatewayPolicyName(host.Name)}, p))
		return len(host.Spec.Selector) == 5 && equality.Semantic.DeepEqual(p.Spec.PodSelector.MatchLabels, host.Spec.Selector)
	})
	if n := w.opened(); n != 1 {
		t.Errorf("%d Services are open", n)
	}

	writes := len(w.hostWrites(""))
	w.stop()
	w.start()
	time.Sleep(2 * time.Second)
	if got := w.hostWrites("")[writes:]; slices.ContainsFunc(got, func(v string) bool { return strings.Contains(v, "NetworkPolicy") }) {
		t.Errorf("writes for settled policies: %v", got)
	}

	w.gatewaySays("admin", metav1.Condition{Type: "Accepted", Status: "False", Reason: "NoMatchingListenerHostname"})
	w.eventually("a route that the Gateway refuses opens nothing", func() bool { return w.open("web") == "8080" })
	w.must(w.virtual.Delete(t.Context(), w.virtualRoute("web")))
	w.eventually("the last route closes the Service", func() bool { return w.open("web") == "" })
	w.must(w.virtual.Delete(t.Context(), w.virtualRoute("admin")))

	w.must(w.virtual.Create(t.Context(), route(w.namespace, "again", w.hostname("again"))))
	w.acceptRoute("again", metav1.ConditionTrue)
	w.eventually("a new route opens it again", func() bool { return w.open("web") == "8080" })
	w.changeService("web", func(s *corev1.Service) { s.Spec.Selector = nil })
	w.eventually("a Service without a selector is closed", func() bool { return w.open("web") == "" })
	w.changeService("web", func(s *corev1.Service) { s.Spec.Selector = map[string]string{"app": "web"} })
	w.eventually("and open with one", func() bool { return w.open("web") == "8080" })
	w.must(w.virtual.Delete(t.Context(), w.virtualService("web")))
	w.eventually("a deleted Service leaves nothing", func() bool { return w.opened() == 0 })
}

// TestAFullQuotaClosesTheWay uses the real quota of the host.
func TestAFullQuotaClosesTheWay(t *testing.T) {
	const policies = "count/networkpolicies.networking.k8s.io"
	w := routedWorld(t)
	w.serve()
	w.routeKind()
	w.must(w.virtual.Create(t.Context(), w.service("web", nil)))
	w.confirmed("web")
	used := func(count resource.Quantity) {
		t.Helper()
		quota := &corev1.ResourceQuota{}
		w.must(hostAPI.Get(t.Context(), client.ObjectKey{Namespace: w.workload(), Name: controlplane.BudgetName}, quota))
		quota.Status.Used[policies] = count
		w.must(hostAPI.Status().Update(t.Context(), quota))
	}
	used(resource.MustParse("200"))
	w.eventually("the quota is full", func() bool {
		err := mustClient(asHostSyncer(w)).Create(t.Context(), &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{
			Namespace: w.workload(), Name: "one-more", Labels: w.labels(), Annotations: map[string]string{translate.AnnotationUID: "u"},
		}}, client.DryRunAll)
		return err != nil && strings.Contains(err.Error(), "exceeded quota")
	})
	w.must(w.virtual.Create(t.Context(), route(w.namespace, "web", w.hostname("web"))))
	w.acceptRoute("web", metav1.ConditionTrue)
	w.eventually("an Event has the reason", func() bool { return w.hasEvent(reasonBudget, policies) })
	w.eventually("the route says it too", func() bool {
		return w.says("web", gatewayv1.RouteConditionResolvedRefs, metav1.ConditionFalse, reasonNotOpen) &&
			w.says("web", gatewayv1.RouteConditionAccepted, metav1.ConditionTrue, "Accepted")
	})
	if w.open("web") != "" {
		t.Error("the Service is open")
	}
	used(resource.MustParse("0"))
	w.changeService("web", func(s *corev1.Service) { s.Spec.Ports[0].TargetPort = intstr.FromInt32(8080) })
	w.eventually("the Service is open", func() bool { return w.open("web") == "8080" })
	w.eventually("the route is well", func() bool {
		return w.says("web", gatewayv1.RouteConditionResolvedRefs, metav1.ConditionTrue, "ResolvedRefs")
	})

	// The host refuses a change. What the old form has opened does not stay.
	w.annotate(map[string]string{names.AnnotationRoutePods: "gateways;app=other"})
	w.eventually("the host refuses the change", func() bool {
		w.changeService("web", func(s *corev1.Service) { s.Spec.Ports[0].TargetPort.IntVal++ })
		time.Sleep(200 * time.Millisecond)
		return w.open("web") == ""
	})
	w.eventually("the route shows that", func() bool {
		return w.says("web", gatewayv1.RouteConditionResolvedRefs, metav1.ConditionFalse, reasonNotOpen)
	})
}

// TestTheSyncerRemovesWhatAnEarlierGatewayNeeded starts the syncer without a Gateway.
func TestTheSyncerRemovesWhatAnEarlierGatewayNeeded(t *testing.T) {
	w := routedWorld(t)
	w.serve()
	w.routeKind()
	w.must(w.virtual.Create(t.Context(), w.service("web", nil)))
	w.confirmed("web")
	w.must(w.virtual.Create(t.Context(), route(w.namespace, "web", w.hostname("web"))))
	w.acceptRoute("web", metav1.ConditionTrue)
	w.eventually("the Service is open", func() bool { return w.open("web") == "80" })
	w.stop()
	w.AppGateway, w.AppDomain, w.GatewayPods = nil, "", nil
	w.start()
	w.eventually("the policy is gone", func() bool { return w.opened() == 0 })
}
