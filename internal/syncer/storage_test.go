// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

func (w *world) claim(name string, change func(*corev1.PersistentVolumeClaimSpec)) *corev1.PersistentVolumeClaim {
	w.Helper()
	c := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: name},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: new("fast"),
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
		},
	}
	if change != nil {
		change(&c.Spec)
	}
	w.must(w.virtual.Create(w.Context(), c))
	return c
}

func (w *world) virtualClaim(name string) *corev1.PersistentVolumeClaim {
	c := &corev1.PersistentVolumeClaim{}
	if w.virtual.Get(context.Background(), client.ObjectKey{Namespace: w.namespace, Name: name}, c) != nil {
		return nil
	}
	return c
}

func (w *world) hostClaim(name string) *corev1.PersistentVolumeClaim {
	c := &corev1.PersistentVolumeClaim{}
	if w.host.Get(context.Background(), client.ObjectKey{Namespace: w.workload(), Name: translate.HostName(w.namespace, name)}, c) != nil {
		return nil
	}
	return c
}

// bind plays the volume controller of the host.
func (w *world) bind(name string) *corev1.PersistentVolumeClaim {
	w.Helper()
	w.eventually("the host claim of "+name, func() bool { return w.hostClaim(name) != nil })
	h := w.hostClaim(name)
	h.Spec.VolumeName = "host-volume-" + w.Name
	w.must(w.host.Update(w.Context(), h))
	h.Status.Phase = corev1.ClaimBound
	h.Status.AccessModes = h.Spec.AccessModes
	h.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}
	w.must(w.host.Status().Update(w.Context(), h))
	w.eventually(name+" is bound", func() bool { return w.virtualClaim(name).Status.Phase == corev1.ClaimBound })
	return w.virtualClaim(name)
}

func (w *world) dropFinalizers(c client.Client, obj client.Object, keep ...string) {
	w.Helper()
	obj.SetFinalizers(keep)
	w.must(client.IgnoreNotFound(c.Update(w.Context(), obj)))
}

func (w *world) hasEvent(reason, text string) bool {
	events := &corev1.EventList{}
	_ = w.virtual.List(context.Background(), events, client.InNamespace(w.namespace))
	return slices.ContainsFunc(events.Items, func(e corev1.Event) bool { return e.Reason == reason && strings.Contains(e.Message, text) })
}

func TestStorageClasses(t *testing.T) {
	w := newWorld(t)
	w.start()
	class := func(name string) *storagev1.StorageClass {
		c := &storagev1.StorageClass{}
		if w.virtual.Get(context.Background(), client.ObjectKey{Name: name}, c) != nil {
			return nil
		}
		return c
	}
	correct := func() bool {
		c := class("fast")
		return c != nil && c.DeletionTimestamp.IsZero() && c.Provisioner == Provisioner && len(c.Parameters) == 0 && *c.AllowVolumeExpansion &&
			*c.VolumeBindingMode == storagev1.VolumeBindingWaitForFirstConsumer && c.Annotations[annotationDefaultClass] == "true"
	}
	w.eventually("the class is visible", correct)
	c := class("fast")
	c.AllowVolumeExpansion, c.Annotations = new(false), nil
	w.must(w.virtual.Update(t.Context(), c))
	w.eventually("an edit is reverted", correct)
	w.must(w.virtual.Delete(t.Context(), c))
	w.must(client.IgnoreAlreadyExists(w.virtual.Create(t.Context(), &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "fast"}, Provisioner: "mine.example.com"})))
	w.eventually("a class of the developer under this name is replaced", correct)
	if class("secret") != nil || class("absent") != nil {
		t.Error("a class that is not allowed or does not exist is visible")
	}
}

func TestVolumeLifecycle(t *testing.T) {
	w := newWorld(t)
	w.start()
	w.eventually("the class is visible", func() bool {
		return w.virtual.Get(context.Background(), client.ObjectKey{Name: "fast"}, &storagev1.StorageClass{}) == nil
	})
	time.Sleep(200 * time.Millisecond) // The admission plugin has its own cache.
	w.claim("data", func(s *corev1.PersistentVolumeClaimSpec) { s.StorageClassName = nil })
	v := w.bind("data")
	if v.Spec.VolumeName != translate.VolumeName(v) || *v.Spec.StorageClassName != "fast" || !slices.Contains(v.Finalizers, Finalizer) || !slices.Contains(v.Finalizers, finalizerInUse) {
		t.Errorf("virtual claim %+v %v", v.Spec, v.Finalizers)
	}

	v.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("2Gi")
	w.must(w.virtual.Update(t.Context(), v))
	w.eventually("the host claim grows", func() bool {
		got := w.hostClaim("data").Spec.Resources.Requests[corev1.ResourceStorage]
		return got.String() == "2Gi"
	})

	w.must(w.virtual.Delete(t.Context(), v))
	time.Sleep(500 * time.Millisecond)
	if !w.hostClaim("data").DeletionTimestamp.IsZero() {
		t.Error("the host claim is deleted while a virtual Pod may use it")
	}
	v = w.virtualClaim("data")
	v.Finalizers = []string{finalizerInUse}
	if err := w.virtual.Update(t.Context(), v); err == nil || !strings.Contains(err.Error(), "counterpart on the host") {
		t.Errorf("the finalizer of a deleting claim was removed: %v", err)
	}
	w.dropFinalizers(w.virtual, w.virtualClaim("data"), Finalizer) // The claim protection controller.
	w.eventually("the host claim is deleted", func() bool { return !w.hostClaim("data").DeletionTimestamp.IsZero() })
	if w.virtualClaim("data") == nil {
		t.Error("the name is free before the host claim is gone")
	}
	w.dropFinalizers(w.host, w.hostClaim("data"))
	w.eventually("the claim is gone", func() bool { return w.virtualClaim("data") == nil })
}

func TestVolumeRefusals(t *testing.T) {
	w := newWorld(t)
	w.start()
	for name, c := range map[string]struct {
		change       func(*corev1.PersistentVolumeClaimSpec)
		reason, text string
	}{
		"not-allowed": {func(s *corev1.PersistentVolumeClaimSpec) { s.StorageClassName = new("secret") }, reasonRejected, "not available"},
		"no-class":    {func(s *corev1.PersistentVolumeClaimSpec) { s.StorageClassName = new("") }, reasonRejected, "not available"},
		"foreign":     {func(s *corev1.PersistentVolumeClaimSpec) { s.VolumeName = "pv-of-somebody" }, reasonRejected, "spec.volumeName"},
		"clone": {func(s *corev1.PersistentVolumeClaimSpec) {
			s.DataSource = &corev1.TypedLocalObjectReference{Kind: "PersistentVolumeClaim", Name: "x"}
		}, reasonRejected, "spec.dataSource"},
		"too-large": {func(s *corev1.PersistentVolumeClaimSpec) {
			s.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("100Gi")
		}, reasonBudget, "exceeded quota"},
	} {
		w.claim(name, c.change)
		w.eventually(name+" is explained", func() bool { return w.hasEvent(c.reason, c.text) })
		if w.hostClaim(name) != nil {
			t.Errorf("%s has a host claim", name)
		}
	}
}

func TestLostVolumeIsNotReplaced(t *testing.T) {
	w := newWorld(t)
	w.start()
	w.claim("data", nil)
	w.bind("data")
	h := w.hostClaim("data")
	w.must(w.host.Delete(t.Context(), h))
	w.dropFinalizers(w.host, w.hostClaim("data"))
	w.eventually("the claim is lost", func() bool { return w.virtualClaim("data").Status.Phase == corev1.ClaimLost })
	w.stop()
	w.start()
	time.Sleep(time.Second)
	if w.hostClaim("data") != nil {
		t.Error("the lost volume was replaced by an empty one")
	}
}

// TestObjectsUnknownToTheDatabase restores a database that is less than a minute older, which the epoch cannot show.
func TestObjectsUnknownToTheDatabase(t *testing.T) {
	w := newWorld(t)
	w.serve()
	mount := func(p *corev1.Pod) {
		p.Spec.Volumes = []corev1.Volume{{Name: "v", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"}}}}
	}
	w.claim("data", nil)
	w.bind("data")
	w.pod("db-0", mount)
	w.run("db-0")
	w.must(w.virtual.Create(t.Context(), w.service("db", nil)))
	w.confirmed("db")
	before := []client.Object{w.hostPod("db-0"), w.hostClaim("data"), w.hostService("db")}

	lose := func(objects ...client.Object) {
		for _, obj := range objects {
			w.dropFinalizers(w.virtual, obj)
			w.must(w.virtual.Delete(t.Context(), obj, client.GracePeriodSeconds(0)))
		}
	}
	w.stop()
	lose(w.virtualPod("db-0"))
	w.start()
	// The Pod is unknown and the volume is not: a second Pod must not write to it.
	w.pod("db-1", mount)
	w.eventually("the second Pod waits", func() bool { return condition(w.virtualPod("db-1"), corev1.PodScheduled).Reason == reasonVolumeInUse })

	w.stop()
	lose(w.virtualClaim("data"), w.virtualService("db"))
	w.claim("data", nil)
	w.pod("db-2", mount)
	w.mu.Lock()
	w.verbs = nil
	w.mu.Unlock()
	w.start()
	w.eventually("a Pod with the volume of another claim waits", func() bool { return condition(w.virtualPod("db-2"), corev1.PodScheduled).Reason == reasonVolumeInUse })
	w.eventually("the new claim does not take the old volume", func() bool { return w.hasEvent(reasonConflict, "a volume of this name") })
	state := &corev1.ConfigMap{}
	w.eventually("the objects are listed", func() bool {
		w.must(w.host.Get(t.Context(), client.ObjectKey{Namespace: names.SystemNamespace(w.Name), Name: names.StateConfigMap}, state))
		return state.Data[names.StateHeldCount] == "3"
	})
	for _, obj := range before {
		if !strings.Contains(state.Data[names.StateHeld], obj.GetName()+" "+obj.GetAnnotations()[translate.AnnotationUID]) {
			t.Errorf("%s is missing in %q", obj.GetName(), state.Data[names.StateHeld])
		}
	}
	if state.Data[names.StateAcceptToken] != "" {
		t.Error("an accept token without a pause")
	}
	for i, obj := range []client.Object{w.hostPod("db-0"), w.hostClaim("data"), w.hostService("db")} {
		if obj.GetUID() != before[i].GetUID() || !obj.GetDeletionTimestamp().IsZero() {
			t.Errorf("%s was replaced or deleted", obj.GetName())
		}
	}
	if d := w.hostWrites("delete"); len(d) > 0 {
		t.Errorf("host deletes %v", d)
	}
}

func TestSweeper(t *testing.T) {
	w := newWorld(t)
	w.start()
	for _, name := range []string{"used", "unused"} {
		w.must(w.virtual.Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: name}, Data: map[string][]byte{"k": []byte("v")}}))
		w.pod("pod-"+name, func(p *corev1.Pod) {
			p.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: name}}}}
		})
		w.run("pod-" + name)
	}
	copied := func(name string) bool {
		return w.host.Get(context.Background(), client.ObjectKey{Namespace: w.workload(), Name: translate.HostName(w.namespace, name)}, &corev1.Secret{}) == nil
	}
	w.must(w.virtual.Delete(t.Context(), w.virtualPod("pod-unused")))
	w.kubeletStop("pod-unused")
	w.gone("pod-unused")
	// The source is gone, but a Pod still needs the copy when it restarts.
	w.must(w.virtual.Delete(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: w.namespace, Name: "used"}}))

	w.must(w.sweeper.Sweep(t.Context(), time.Now()))
	if !copied("used") || !copied("unused") {
		t.Error("a new copy was removed")
	}
	w.must(w.sweeper.Sweep(t.Context(), time.Now().Add(sweepAge+time.Minute)))
	if !copied("used") || copied("unused") {
		t.Errorf("used copy %v, unused copy %v", copied("used"), copied("unused"))
	}
	links := client.ObjectKey{Namespace: w.workload(), Name: translate.ServiceLinksName(w.namespace)}
	w.must(w.host.Get(t.Context(), links, &corev1.ConfigMap{}))

	w.pod("pod-again", func(p *corev1.Pod) {
		p.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "unused"}}}}
	})
	w.run("pod-again")
	if !copied("unused") {
		t.Error("the copy did not come back")
	}
}
