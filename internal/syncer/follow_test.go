// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/expfmt"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/frans-hub-io/fastcluster/internal/translate"
)

func TestChangesOfARunningPod(t *testing.T) {
	w := newWorld(t)
	w.start()
	w.pod("web", func(p *corev1.Pod) {
		p.Labels["version"] = "1"
		p.Spec.Volumes = []corev1.Volume{{Name: "info", VolumeSource: corev1.VolumeSource{DownwardAPI: &corev1.DownwardAPIVolumeSource{
			Items: []corev1.DownwardAPIVolumeFile{{Path: "labels", FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.labels"}}},
		}}}}
	})
	p := w.run("web")
	uid := w.hostPod("web").UID

	before := p.DeepCopy()
	p.Labels = map[string]string{"app": "shop"}
	p.Spec.Containers[0].Image = "example.com/web:2"
	p.Spec.ActiveDeadlineSeconds = new(int64(600))
	w.must(w.virtual.Patch(t.Context(), p, client.MergeFrom(before)))
	w.eventually("the changes are on the host", func() bool {
		h := w.hostPod("web")
		info := false
		for _, value := range h.Annotations {
			info = info || value == `app="shop"`
		}
		_, old := h.Labels[translate.LabelKey("version")]
		return info && !old && h.Labels[translate.LabelKey("app")] == "shop" && h.Spec.Containers[0].Image == "example.com/web:2" &&
			h.Spec.ActiveDeadlineSeconds != nil && *h.Spec.ActiveDeadlineSeconds == 600
	})

	p = w.virtualPod("web")
	p.Spec.EphemeralContainers = []corev1.EphemeralContainer{
		{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
			Name: "root", Image: "example.com/debug", TerminationMessagePolicy: corev1.TerminationMessageReadFile, ImagePullPolicy: corev1.PullIfNotPresent,
			SecurityContext: &corev1.SecurityContext{Privileged: new(true)},
		}},
		{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
			Name: "debug", Image: "example.com/debug", TerminationMessagePolicy: corev1.TerminationMessageReadFile, ImagePullPolicy: corev1.PullIfNotPresent,
		}, TargetContainerName: "main"},
	}
	w.must(w.virtual.SubResource("ephemeralcontainers").Update(t.Context(), p))
	w.eventually("the debug container is on the host", func() bool { return len(w.hostPod("web").Spec.EphemeralContainers) > 0 })
	h := w.hostPod("web")
	if c := h.Spec.EphemeralContainers; len(c) != 1 || c[0].Name != "debug" || c[0].TargetContainerName != "main" || c[0].Env[0].Value != w.APIAddress {
		t.Errorf("ephemeral containers %+v", c)
	}
	w.eventually("the privileged one is reported", func() bool { return w.hasEvent(reasonDebug, "securityContext.privileged") })
	if h.UID != uid {
		t.Error("the Pod was replaced")
	}
	if c := condition(w.virtualPod("web"), corev1.PodScheduled); c.Status != corev1.ConditionTrue {
		t.Errorf("a refused debug container changed the state of the Pod: %+v", c)
	}
	w.eventually("the host has seen the last generation", func() bool {
		return w.hostPod("web").Annotations[translate.AnnotationGeneration] == strconv.FormatInt(w.virtualPod("web").Generation, 10)
	})
	time.Sleep(300 * time.Millisecond)
	writes := len(w.hostWrites("patch *v1.Pod"))
	time.Sleep(time.Second)
	if n := len(w.hostWrites("patch *v1.Pod")); n != writes {
		t.Errorf("%d more writes without a change", n-writes)
	}
}

// TestBindingOfTheDeveloper covers a Pod that somebody bound to another node before the host has chosen one.
func TestBindingOfTheDeveloper(t *testing.T) {
	w := newWorld(t)
	w.start()
	p := w.pod("web", nil)
	w.eventually("the host Pod exists", func() bool { return w.hostPod("web") != nil })
	w.must(w.virtual.SubResource("binding").Create(t.Context(), p, &corev1.Binding{Target: corev1.ObjectReference{Kind: "Node", Name: "elsewhere"}}))
	w.kubeletRun("web")
	w.eventually("the difference is reported", func() bool { return w.hasEvent(reasonConflict, "another node") })
	if v := w.virtualPod("web"); v.Status.PodIP != "" || v.Status.Phase == corev1.PodRunning {
		t.Errorf("the status was copied: %+v", v.Status)
	}
	w.must(w.virtual.Delete(t.Context(), w.virtualPod("web")))
	w.kubeletStop("web")
	w.gone("web")
}

func TestMetrics(t *testing.T) {
	path := field.NewPath("spec", "containers").Index(3).Child("securityContext", "privileged")
	key := field.NewPath("spec", "nodeSelector").Key("chosen.example.com/by-the-developer")
	before := testutil.ToFloat64(rejectedMetric.WithLabelValues("test", "spec.containers.securityContext.privileged"))
	countRefusal("test", field.ErrorList{field.Forbidden(path, ""), field.Forbidden(path, ""), field.Forbidden(key, "")})
	if n := testutil.ToFloat64(rejectedMetric.WithLabelValues("test", "spec.containers.securityContext.privileged")); n != before+1 {
		t.Errorf("counted %v", n-before)
	}
	if n := testutil.ToFloat64(rejectedMetric.WithLabelValues("test", "spec.nodeSelector")); n < 1 {
		t.Error("the key of a map is part of the label")
	}
	if !haveServers {
		return
	}

	w := newWorld(t)
	w.serve()
	w.pod("refused", func(p *corev1.Pod) { p.Spec.HostPID = true })
	text := func() string {
		out, err := testutil.CollectAndFormat(syncState, expfmt.TypeTextPlain,
			"fastcluster_syncer_unsynced_objects", "fastcluster_syncer_unsynced_age_seconds", "fastcluster_syncer_token_remaining_seconds")
		w.must(err)
		return string(out)
	}
	// Pods of other worlds are in the same virtual API.
	unsynced := func(name string) bool {
		syncState.mu.Lock()
		defer syncState.mu.Unlock()
		_, ok := syncState.unsynced["Pod"][types.NamespacedName{Namespace: w.namespace, Name: name}]
		return ok
	}
	w.eventually("the refused Pod is counted", func() bool { return unsynced("refused") })
	if out := text(); !strings.Contains(out, `fastcluster_syncer_unsynced_objects{kind="Pod"} `) || !strings.Contains(out, `fastcluster_syncer_unsynced_age_seconds{kind="Pod"} `) || strings.Contains(out, w.namespace) {
		t.Error(out)
	}
	w.must(w.virtual.Delete(t.Context(), w.virtualPod("refused")))
	w.eventually("the Pod is forgotten", func() bool { return !unsynced("refused") })
	w.pod("token", func(p *corev1.Pod) {
		p.Spec.ServiceAccountName = "default"
		p.Spec.Volumes = []corev1.Volume{{Name: "t", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
			Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "t", ExpirationSeconds: new(int64(600))}}},
		}}}}
	})
	w.run("token")
	w.eventually("the token is measured", func() bool { return strings.Contains(text(), "fastcluster_syncer_token_remaining_seconds 5") })
	if testutil.ToFloat64(epochMetric) < 1 || testutil.ToFloat64(epochTimeMetric) < float64(metav1.Now().Unix()-120) {
		t.Error("no epoch")
	}
	if testutil.CollectAndCount(webhookMetric) == 0 {
		t.Error("no webhook duration")
	}
}
