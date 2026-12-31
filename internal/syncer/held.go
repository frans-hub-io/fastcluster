// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

const (
	maxHeldNames = 100

	sweepPeriod = 5 * time.Minute
	sweepAge    = 10 * time.Minute
)

type heldObject struct{ kind, name, virtualUID string }

// findHeld lists the host objects of this cluster whose virtual object does not exist. The syncer never deletes them:
// the virtual database may have lost them.
func (g *Guard) findHeld(ctx context.Context) ([]heldObject, error) {
	var out []heldObject
	for _, k := range []struct {
		kind    string
		list    client.ObjectList
		virtual func() client.Object
	}{
		{"Pod", &corev1.PodList{}, func() client.Object { return &corev1.Pod{} }},
		{"Service", &corev1.ServiceList{}, func() client.Object { return &corev1.Service{} }},
		{"PersistentVolumeClaim", &corev1.PersistentVolumeClaimList{}, func() client.Object { return &corev1.PersistentVolumeClaim{} }},
	} {
		if err := g.Host.List(ctx, k.list, client.InNamespace(g.Cluster.workload())); err != nil {
			return nil, err
		}
		objects, err := meta.ExtractList(k.list)
		if err != nil {
			return nil, err
		}
		count := 0
		for _, object := range objects {
			host := object.(client.Object)
			if service, ok := host.(*corev1.Service); ok && pending(service) {
				continue
			}
			annotations, cached := host.GetAnnotations(), k.virtual()
			key := client.ObjectKey{Namespace: annotations[translate.AnnotationNamespace], Name: annotations[translate.AnnotationName]}
			if g.Virtual.Get(ctx, key, cached) == nil && string(cached.GetUID()) == annotations[translate.AnnotationUID] {
				continue
			}
			held, err := isHeld(ctx, g.Virtual, host, k.virtual())
			if err != nil {
				return nil, err
			}
			if held {
				count++
				out = append(out, heldObject{k.kind, host.GetName(), annotations[translate.AnnotationUID]})
			}
		}
		heldMetric.WithLabelValues(k.kind).Set(float64(count))
	}
	return out, nil
}

// report writes the held objects and the refused fields into the state record, where the operator reads them.
func (g *Guard) report(ctx context.Context) error {
	held, err := g.findHeld(ctx)
	if err != nil {
		return err
	}
	refused, unreadable, refusedErr := g.refusedFields(ctx) // The held objects matter more, so an error waits until they are written.
	r, err := g.read(ctx)
	if err != nil {
		return err
	}
	data := maps.Clone(r.host.Data)
	if data == nil {
		data = map[string]string{}
	}
	delete(data, names.StateHeld)
	delete(data, names.StateHeldCount)
	if refusedErr == nil {
		delete(data, names.StateRefused)
		if refused != "" {
			data[names.StateRefused] = refused
		}
		delete(data, names.StateRoutes)
		if unreadable {
			data[names.StateRoutes] = names.RoutesUnreadable
		}
	}
	if len(held) > 0 {
		lines := make([]string, 0, maxHeldNames)
		for _, h := range held[:min(len(held), maxHeldNames)] {
			lines = append(lines, h.kind+" "+h.name+" "+h.virtualUID)
		}
		slices.Sort(lines)
		data[names.StateHeld], data[names.StateHeldCount] = strings.Join(lines, "\n"), strconv.Itoa(len(held))
	}
	if maps.Equal(data, r.host.Data) {
		return refusedErr
	}
	if len(held) > 0 {
		log.FromContext(ctx).Info("Holding host objects without a virtual object", "count", len(held))
	}
	r.host.Data = data
	return errors.Join(refusedErr, g.Host.Update(urgent(ctx), r.host))
}

// Sweeper removes copies of Secrets and ConfigMaps that no host Pod uses and no virtual Pod waits for. A copy in use stays,
// even when its virtual source is gone.
type Sweeper struct{ Pods *PodReconciler }

// Start implements manager.Runnable.
func (s *Sweeper) Start(ctx context.Context) error {
	for sleep(ctx, sweepPeriod) {
		if !s.Pods.Guard.Writable() {
			continue
		}
		if err := s.Sweep(ctx, s.Pods.Now()); err != nil {
			log.FromContext(ctx).Error(err, "Cannot remove unused copies")
		}
	}
	return nil
}

// Sweep runs once.
func (s *Sweeper) Sweep(ctx context.Context, now time.Time) error {
	r := s.Pods
	// A Pod that is being created has its copies before it exists itself.
	r.copying.Lock()
	defer r.copying.Unlock()

	in := client.InNamespace(r.Cluster.workload())
	pods := &corev1.PodList{}
	if err := r.Host.Live.List(ctx, pods, in); err != nil {
		return err
	}
	used := map[string]bool{}
	for i := range pods.Items {
		addReferences(used, &pods.Items[i])
	}
	if err := r.addWaiting(ctx, used, pods.Items); err != nil {
		return err
	}
	for _, kind := range []string{"Secret", "ConfigMap"} {
		list := &metav1.PartialObjectMetadataList{}
		list.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind(kind + "List"))
		if err := r.Host.Live.List(ctx, list, in, client.MatchingLabels{names.LabelClusterUID: r.Cluster.UID}); err != nil {
			return err
		}
		for i := range list.Items {
			copied := &list.Items[i]
			namespace, ours := copied.Annotations[translate.AnnotationNamespace]
			if !ours || used[kind+"/"+copied.Name] || len(copied.OwnerReferences) > 0 || now.Sub(copied.CreationTimestamp.Time) < sweepAge {
				continue
			}
			copied.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind(kind))
			// Forget it first: after a failure an extra copy is made, and never one too few.
			r.copies.Delete(copyKey(kind, client.ObjectKey{Namespace: namespace, Name: copied.Annotations[translate.AnnotationName]}))
			err := r.Host.Delete(ctx, copied, client.Preconditions{UID: &copied.UID, ResourceVersion: &copied.ResourceVersion})
			if client.IgnoreNotFound(err) != nil {
				return err
			}
		}
	}
	return nil
}

// addWaiting adds what virtual Pods need that are not on the host yet. They can wait longer than sweepAge, and some of their
// copies are there already.
func (r *PodReconciler) addWaiting(ctx context.Context, used map[string]bool, hosts []corev1.Pod) error {
	there := map[string]bool{}
	for i := range hosts {
		there[hosts[i].Name] = true
	}
	list := &corev1.PodList{}
	if err := r.Virtual.List(ctx, list); err != nil {
		return err
	}
	for i := range list.Items {
		virtual := &list.Items[i]
		if there[translate.HostName(virtual.Namespace, virtual.Name)] || terminal(virtual) || !virtual.DeletionTimestamp.IsZero() {
			continue
		}
		options := r.Cluster.options()
		options.ServiceLinks = translate.ServiceLinksName(virtual.Namespace)
		if pod, problems := translate.TranslatePod(virtual, options); len(problems) == 0 {
			addReferences(used, pod.Host)
		}
	}
	return nil
}

func addReferences(used map[string]bool, pod *corev1.Pod) {
	secret := func(name string) { used["Secret/"+name] = true }
	config := func(name string) { used["ConfigMap/"+name] = true }
	for _, s := range pod.Spec.ImagePullSecrets {
		secret(s.Name)
	}
	for _, v := range pod.Spec.Volumes {
		switch {
		case v.Secret != nil:
			secret(v.Secret.SecretName)
		case v.ConfigMap != nil:
			config(v.ConfigMap.Name)
		case v.Projected != nil:
			for _, p := range v.Projected.Sources {
				if p.Secret != nil {
					secret(p.Secret.Name)
				}
				if p.ConfigMap != nil {
					config(p.ConfigMap.Name)
				}
			}
		}
	}
	environment := func(env []corev1.EnvVar, from []corev1.EnvFromSource) {
		for _, e := range env {
			if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
				secret(e.ValueFrom.SecretKeyRef.Name)
			}
			if e.ValueFrom != nil && e.ValueFrom.ConfigMapKeyRef != nil {
				config(e.ValueFrom.ConfigMapKeyRef.Name)
			}
		}
		for _, f := range from {
			if f.SecretRef != nil {
				secret(f.SecretRef.Name)
			}
			if f.ConfigMapRef != nil {
				config(f.ConfigMapRef.Name)
			}
		}
	}
	for _, c := range slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers) {
		environment(c.Env, c.EnvFrom)
	}
	for _, c := range pod.Spec.EphemeralContainers {
		environment(c.Env, c.EnvFrom)
	}
}
