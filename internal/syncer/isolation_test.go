// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/frans-hub-io/fastcluster/internal/translate"
)

// closeAll selects every Pod of the namespace for ingress.
func (w *world) closeAll() {
	w.Helper()
	w.policy("close", networkingv1.NetworkPolicySpec{PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}})
}

func (w *world) isolated(name string) bool {
	return w.hostPod(name).Labels[translate.LabelIsolatedIngress] == "true"
}

func (w *world) refuse(fault func(verb string, obj client.Object, host bool) error) {
	w.fault.Store(&fault)
}

func forbidden(obj client.Object) error {
	return apierrors.NewForbidden(schema.GroupResource{Resource: "test"}, obj.GetName(), nil)
}

func withToken(p *corev1.Pod) {
	p.Spec.ServiceAccountName = "default"
	p.Spec.Volumes = []corev1.Volume{{Name: "t", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
		Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "t", ExpirationSeconds: new(int64(600))}}},
	}}}}
}

func debugContainer(name string) corev1.EphemeralContainer {
	return corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
		Name: name, Image: "example.com/debug", TerminationMessagePolicy: corev1.TerminationMessageReadFile, ImagePullPolicy: corev1.PullIfNotPresent,
	}, TargetContainerName: "main"}
}

// TestIsolationWhenTheTokenCannotBeRenewed deletes the ServiceAccount of a running Pod whose token is due.
func TestIsolationWhenTheTokenCannotBeRenewed(t *testing.T) {
	w := newWorld(t)
	w.start()
	w.pod("web", withToken)
	w.run("web")
	w.stop()
	w.must(w.virtual.Delete(t.Context(), &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: "default"}}))
	secret := &corev1.Secret{}
	w.must(w.host.Get(t.Context(), client.ObjectKey{Namespace: w.workload(), Name: translate.TokenSecretName(w.hostPod("web").Name)}, secret))
	before := secret.DeepCopy()
	secret.Annotations[AnnotationRenewAt] = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	w.must(w.host.Patch(t.Context(), secret, client.MergeFrom(before)))
	w.start()
	w.closeAll()
	w.eventually("the Pod is isolated", func() bool { return w.isolated("web") })
}

// TestIsolationAndLabelsAfterARefusedDebugContainer uses a host namespace that is stricter than the translator.
func TestIsolationAndLabelsAfterARefusedDebugContainer(t *testing.T) {
	w := newWorld(t)
	namespace := &corev1.Namespace{}
	w.must(w.host.Get(t.Context(), client.ObjectKey{Name: w.workload()}, namespace))
	namespace.Labels["pod-security.kubernetes.io/enforce"] = "restricted"
	w.must(w.host.Update(t.Context(), namespace))
	w.start()
	restricted := &corev1.SecurityContext{AllowPrivilegeEscalation: new(false), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}}
	w.pod("web", func(p *corev1.Pod) {
		p.Spec.SecurityContext = &corev1.PodSecurityContext{RunAsNonRoot: new(true), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}}
		p.Spec.Containers[0].SecurityContext = restricted
	})
	p := w.run("web")
	refused, allowed := debugContainer("refused"), debugContainer("allowed")
	refused.SecurityContext = restricted.DeepCopy()
	refused.SecurityContext.RunAsNonRoot = new(false)
	allowed.SecurityContext = restricted
	p.Spec.EphemeralContainers = []corev1.EphemeralContainer{refused, allowed}
	w.must(w.virtual.SubResource("ephemeralcontainers").Update(t.Context(), p))
	w.eventually("the refusal of the host is reported", func() bool { return w.hasEvent(reasonDebug, `"refused": violates PodSecurity`) })
	w.eventually("the next debug container is on the host", func() bool { return len(w.hostPod("web").Spec.EphemeralContainers) == 1 })

	attempts := func() int { return len(w.hostWrites("patch *v1.Pod ephemeralcontainers")) }
	n := attempts()
	p = w.virtualPod("web")
	before := p.DeepCopy()
	p.Labels["tier"] = "front"
	p.Spec.Containers[0].Image = "example.com/web:2"
	w.must(w.virtual.Patch(t.Context(), p, client.MergeFrom(before)))
	w.closeAll()
	w.eventually("the Pod is isolated", func() bool { return w.isolated("web") })
	w.eventually("labels and images still follow", func() bool {
		h := w.hostPod("web")
		return h.Labels[translate.LabelKey("tier")] == "front" && h.Spec.Containers[0].Image == "example.com/web:2"
	})
	if attempts() != n {
		t.Error("the refused debug container was sent again")
	}
}

// TestIsolationComesFirst breaks everything else that the syncer does for a running Pod.
func TestIsolationComesFirst(t *testing.T) {
	image := func(w *world) {
		p := w.virtualPod("web")
		before := p.DeepCopy()
		p.Labels["tier"] = "front"
		p.Spec.Containers[0].Image = "example.com/web:2"
		w.must(w.virtual.Patch(w.Context(), p, client.MergeFrom(before)))
	}
	for name, c := range map[string]struct {
		fault  func(verb string, obj client.Object, host bool) error
		change func(w *world)
	}{
		"image refused by the host": {
			fault: func(_ string, obj client.Object, host bool) error {
				if p, ok := obj.(*corev1.Pod); ok && host && len(p.Spec.Containers) > 0 && p.Spec.Containers[0].Image == "example.com/web:2" {
					return forbidden(obj)
				}
				return nil
			},
			change: image,
		},
		"copy over the quota": {
			fault: func(_ string, obj client.Object, host bool) error {
				if _, ok := obj.(*corev1.Secret); ok && host {
					return forbidden(obj)
				}
				return nil
			},
			change: func(w *world) {
				s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: "s"}, StringData: map[string]string{"k": "2"}}
				w.must(w.virtual.Update(w.Context(), s))
				image(w)
			},
		},
		"webhook of the developer on the status": {
			fault: func(verb string, obj client.Object, host bool) error {
				if _, ok := obj.(*corev1.Pod); ok && !host && verb == "patch status" {
					return forbidden(obj)
				}
				return nil
			},
			change: func(w *world) {
				h := w.hostPod("web")
				h.Status.Message = "changed"
				w.must(w.host.Status().Update(w.Context(), h))
				image(w)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.must(w.virtual.Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: "s"}, StringData: map[string]string{"k": "1"}}))
			w.start()
			w.pod("web", func(p *corev1.Pod) {
				p.Spec.Volumes = []corev1.Volume{{Name: "s", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "s"}}}}
			})
			w.run("web")
			w.refuse(c.fault)
			c.change(w)
			time.Sleep(500 * time.Millisecond)
			w.closeAll()
			w.eventually("the Pod is isolated", func() bool { return w.isolated("web") })
			w.eventually("the label is on the host", func() bool { return w.hostPod("web").Labels[translate.LabelKey("tier")] == "front" })
			if w.hostPod("web").Spec.Containers[0].Image == "example.com/web:2" {
				t.Error("the fault had no effect")
			}
		})
	}
}

func TestIsolationOfOtherLivePods(t *testing.T) {
	w := newWorld(t)
	w.start()
	p := w.pod("bound", nil)
	w.eventually("the host Pod exists", func() bool { return w.hostPod("bound") != nil })
	w.must(w.virtual.SubResource("binding").Create(t.Context(), p, &corev1.Binding{Target: corev1.ObjectReference{Kind: "Node", Name: "elsewhere"}}))
	w.kubeletRun("bound")
	w.pod("leaving", nil)
	w.run("leaving")
	w.must(w.virtual.Delete(t.Context(), w.virtualPod("leaving"), client.GracePeriodSeconds(600)))
	w.eventually("the host Pod is told to stop", func() bool { return !w.hostPod("leaving").DeletionTimestamp.IsZero() })
	w.closeAll()
	w.eventually("the Pod on another node is isolated", func() bool { return w.isolated("bound") })
	w.eventually("the Pod that still stops is isolated", func() bool { return w.isolated("leaving") })
	w.must(w.virtual.Delete(t.Context(), w.virtualPod("bound")))
	w.kubeletStop("bound")
	w.kubeletStop("leaving")
}

func TestIsolationThatCannotBeWrittenIsReported(t *testing.T) {
	w := newWorld(t)
	w.start()
	w.pod("web", nil)
	w.run("web")
	w.refuse(func(_ string, obj client.Object, host bool) error {
		if host && strings.HasPrefix(obj.GetLabels()[translate.LabelIsolatedIngress], "true") {
			return forbidden(obj)
		}
		return nil
	})
	w.closeAll()
	w.eventually("the developer sees it", func() bool { return w.hasEvent(reasonOpen, "not in effect yet") })
	w.refuse(func(string, client.Object, bool) error { return nil })
	w.eventually("it is written when the host accepts it", func() bool { return w.isolated("web") })
}
