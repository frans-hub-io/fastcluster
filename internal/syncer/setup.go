// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"errors"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

// HostCache limits the host cache to what the syncer may read.
func HostCache(c Cluster) cache.Options {
	return cache.Options{ByObject: map[client.Object]cache.ByObject{
		&corev1.Pod{}: {
			Namespaces: map[string]cache.Config{c.workload(): {}},
			Label:      labels.SelectorFromSet(labels.Set{names.LabelClusterUID: c.UID}),
		},
		&corev1.Service{}: {
			Namespaces: map[string]cache.Config{c.workload(): {}},
			Label:      labels.SelectorFromSet(labels.Set{names.LabelClusterUID: c.UID}),
		},
		&corev1.PersistentVolumeClaim{}: {
			Namespaces: map[string]cache.Config{c.workload(): {}},
			Label:      labels.SelectorFromSet(labels.Set{names.LabelClusterUID: c.UID}),
		},
		&corev1.Node{}:            {},
		&storagev1.StorageClass{}: {},
	}}
}

// Servers says where the servers for the virtual API server listen and where their files are.
type Servers struct{ WebhookAddress, StreamingAddress, Dir string }

func virtualKey(host client.Object) []reconcile.Request {
	key := types.NamespacedName{Namespace: host.GetAnnotations()[translate.AnnotationNamespace], Name: host.GetAnnotations()[translate.AnnotationName]}
	if key.Name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: key}}
}

// Setup registers everything on the manager of the virtual cluster. wrap lets tests watch and break requests.
func Setup(mgr ctrl.Manager, host cluster.Cluster, c Cluster, servers Servers, wrap func(host, virtual Side) (Side, Side)) (*Sweeper, error) {
	hostSide := Side{Client: host.GetClient(), Live: host.GetAPIReader()}
	virtualSide := Side{Client: mgr.GetClient(), Live: mgr.GetAPIReader()}
	if wrap != nil {
		hostSide, virtualSide = wrap(hostSide, virtualSide)
	}
	guard := &Guard{Cluster: c, Host: hostSide, Virtual: virtualSide}
	pods := &PodReconciler{
		Cluster: c, Host: hostSide, Virtual: virtualSide, Guard: guard,
		Events: mgr.GetEventRecorder("fastcluster"), Now: time.Now,
	}
	nodes := &NodeReconciler{Cluster: c, Host: hostSide, Virtual: virtualSide, Guard: guard}

	services := &ServiceReconciler{
		Cluster: c, Host: hostSide, Virtual: virtualSide, Guard: guard,
		Events: mgr.GetEventRecorder("fastcluster"), Now: time.Now,
	}
	claims := &ClaimReconciler{Cluster: c, Host: hostSide, Virtual: virtualSide, Guard: guard, Events: mgr.GetEventRecorder("fastcluster")}
	classes := &ClassReconciler{Cluster: c, Host: hostSide, Virtual: virtualSide, Guard: guard}
	webhook := &Server{
		Address: servers.WebhookAddress, Dir: servers.Dir, ClientCA: "webhook-client-ca.crt", ClientName: controlplane.WebhookClient,
		Handler: (&ServiceWebhook{Cluster: c, Host: hostSide, Virtual: virtualSide, Guard: guard, Now: time.Now}).Handler(),
	}

	streams, err := NewStreaming(c, hostSide, virtualSide, host.GetConfig())
	if err != nil {
		return nil, err
	}
	streaming := &Server{
		Address: servers.StreamingAddress, Dir: servers.Dir, ClientCA: "streaming-client-ca.crt", ClientName: controlplane.StreamingClient,
		Handler: streams.Handler(),
	}
	sweeper := &Sweeper{pods}
	if err := errors.Join(mgr.Add(host), mgr.Add(guard), mgr.Add(webhook), mgr.Add(streaming), mgr.Add(sweeper)); err != nil {
		return nil, err
	}

	b := ctrl.NewControllerManagedBy(mgr).Named("pod").
		For(&corev1.Pod{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: 4}).
		WatchesRawSource(source.Kind(host.GetCache(), &corev1.Pod{}, handler.TypedEnqueueRequestsFromMapFunc(
			func(_ context.Context, pod *corev1.Pod) []reconcile.Request {
				return virtualKey(pod)
			})))
	for _, kind := range []string{"Secret", "ConfigMap"} {
		index := "references" + kind
		if err := mgr.GetFieldIndexer().IndexField(context.Background(), &corev1.Pod{}, index, func(obj client.Object) []string {
			return pods.references(obj, kind)
		}); err != nil {
			return nil, err
		}
		b = b.WatchesMetadata(metadata(kind), handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			list := &corev1.PodList{}
			if err := mgr.GetClient().List(ctx, list, client.InNamespace(obj.GetNamespace()), client.MatchingFields{index: obj.GetName()}); err != nil {
				return nil
			}
			var out []reconcile.Request
			for _, pod := range list.Items {
				out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&pod)})
			}
			return out
		}))
	}
	if err := b.Complete(pods); err != nil {
		return nil, err
	}

	if err := ctrl.NewControllerManagedBy(mgr).Named("service").
		For(&corev1.Service{}).
		WatchesRawSource(source.Kind(host.GetCache(), &corev1.Service{}, handler.TypedEnqueueRequestsFromMapFunc(
			func(_ context.Context, s *corev1.Service) []reconcile.Request {
				return virtualKey(s)
			}))).
		Complete(services); err != nil {
		return nil, err
	}

	if err := ctrl.NewControllerManagedBy(mgr).Named("persistentvolumeclaim").
		For(&corev1.PersistentVolumeClaim{}).
		WatchesRawSource(source.Kind(host.GetCache(), &corev1.PersistentVolumeClaim{}, handler.TypedEnqueueRequestsFromMapFunc(
			func(_ context.Context, claim *corev1.PersistentVolumeClaim) []reconcile.Request {
				return virtualKey(claim)
			}))).
		Complete(claims); err != nil {
		return nil, err
	}
	if err := ctrl.NewControllerManagedBy(mgr).Named("storageclass").
		For(&storagev1.StorageClass{}).
		WatchesRawSource(source.Kind(host.GetCache(), &storagev1.StorageClass{}, handler.TypedEnqueueRequestsFromMapFunc(
			func(_ context.Context, class *storagev1.StorageClass) []reconcile.Request {
				return []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(class)}}
			}))).
		Complete(classes); err != nil {
		return nil, err
	}

	sameName := handler.TypedEnqueueRequestsFromMapFunc(func(_ context.Context, node *corev1.Node) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(node)}}
	})
	err = ctrl.NewControllerManagedBy(mgr).Named("node").
		For(&corev1.Node{}, builder.WithPredicates(predicate.ResourceVersionChangedPredicate{})).
		WatchesRawSource(source.Kind(host.GetCache(), &corev1.Node{}, sameName)).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(nodes)
	return sweeper, err
}

// Wait returns when the virtual API server answers and the operator has given the syncer its rights.
func Wait(ctx context.Context, virtual client.Reader) error {
	for {
		attempt, cancel := context.WithTimeout(ctx, watchPeriod)
		err := virtual.List(attempt, &corev1.PodList{}, client.Limit(1))
		if err == nil {
			err = virtual.Get(attempt, client.ObjectKey{Name: metav1.NamespaceSystem}, &corev1.Namespace{})
		}
		cancel()
		if err == nil {
			return nil
		}
		if !sleep(ctx, time.Second) {
			return ctx.Err()
		}
	}
}

// Mapper knows the few kinds that are read before the virtual API server answers discovery.
func Mapper() meta.RESTMapper {
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{corev1.SchemeGroupVersion})
	mapper.Add(corev1.SchemeGroupVersion.WithKind("Pod"), meta.RESTScopeNamespace)
	mapper.Add(corev1.SchemeGroupVersion.WithKind("Namespace"), meta.RESTScopeRoot)
	return mapper
}
