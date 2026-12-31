// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"errors"
	"time"

	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

// routesPatience is how long the routes may take to get into their cache before the syncer reports it.
const routesPatience = 15 * time.Second

// HostCache limits the host cache to what the syncer may read.
func HostCache(c Cluster) cache.Options {
	byObject := map[client.Object]cache.ByObject{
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
		&networkingv1.NetworkPolicy{}: {
			Namespaces: map[string]cache.Config{c.workload(): {}},
			Label:      labels.SelectorFromSet(labels.Set{names.LabelClusterUID: c.UID}),
		},
		&discoveryv1.EndpointSlice{}: {
			Namespaces: map[string]cache.Config{c.workload(): {}},
			Label:      labels.SelectorFromSet(labels.Set{names.LabelClusterUID: c.UID, discoveryv1.LabelManagedBy: translate.SliceManager}),
		},
		&corev1.Event{}:           {Namespaces: map[string]cache.Config{c.workload(): {}}},
		&corev1.Node{}:            {},
		&storagev1.StorageClass{}: {},
	}
	if c.AppGateway != nil {
		byObject[&gatewayv1.HTTPRoute{}] = cache.ByObject{
			Namespaces: map[string]cache.Config{c.workload(): {}},
			Label:      labels.SelectorFromSet(labels.Set{names.LabelClusterUID: c.UID}),
		}
	}
	return cache.Options{ByObject: byObject}
}

// Servers says where the servers for the virtual API server listen and where their files are.
type Servers struct {
	WebhookAddress, StreamingAddress, Dir string
	// KeysAddress publishes the key of console credentials.
	KeysAddress string
}

func virtualKey(host client.Object) []reconcile.Request {
	key := types.NamespacedName{Namespace: host.GetAnnotations()[translate.AnnotationNamespace], Name: host.GetAnnotations()[translate.AnnotationName]}
	if key.Name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: key}}
}

// requests lists objects of the virtual cluster to look at.
func requests(ctx context.Context, reader client.Reader, list client.ObjectList, options ...client.ListOption) []reconcile.Request {
	if err := reader.List(ctx, list, options...); err != nil {
		return nil
	}
	var out []reconcile.Request
	_ = meta.EachListItem(list, func(obj runtime.Object) error {
		out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(obj.(client.Object))})
		return nil
	})
	return out
}

// Setup registers everything on the manager of the virtual cluster. budget is that of the process, and
// wrap lets tests watch and break requests.
func Setup(mgr ctrl.Manager, host cluster.Cluster, c Cluster, servers Servers, budget *Budget, wrap func(host, virtual Side) (Side, Side)) (*Sweeper, error) {
	hostSide := Side{Client: host.GetClient(), Live: host.GetAPIReader()}
	virtualSide := Side{Client: mgr.GetClient(), Live: mgr.GetAPIReader()}
	if wrap != nil {
		hostSide, virtualSide = wrap(hostSide, virtualSide)
	}
	hostSide.Client = writer{hostSide.Client, budget}
	guard := &Guard{Cluster: c, Host: hostSide, Virtual: virtualSide}
	pods := &PodReconciler{
		Cluster: c, Host: hostSide, Virtual: virtualSide, Guard: guard,
		Events: textRecorder{mgr.GetEventRecorder("fastcluster")}, Now: time.Now, budget: budget,
	}
	syncState.watchTokens(&pods.renew)
	nodes := &NodeReconciler{Cluster: c, Host: hostSide, Virtual: virtualSide, Guard: guard}

	services := &ServiceReconciler{
		Cluster: c, Host: hostSide, Virtual: virtualSide, Guard: guard,
		Events: textRecorder{mgr.GetEventRecorder("fastcluster")}, Now: time.Now,
	}
	claims := &ClaimReconciler{Cluster: c, Host: hostSide, Virtual: virtualSide, Guard: guard, Events: textRecorder{mgr.GetEventRecorder("fastcluster")}}
	classes := &ClassReconciler{Cluster: c, Host: hostSide, Virtual: virtualSide, Guard: guard}
	warnings := NewWarnings(c)
	warnings.Host = hostSide
	webhook := &Server{
		Address: servers.WebhookAddress, Dir: servers.Dir, ClientCA: "webhook-client-ca.crt", ClientName: controlplane.WebhookClient,
		Handler: admissionHandler(&ServiceWebhook{Cluster: c, Host: hostSide, Virtual: virtualSide, Guard: guard, Now: time.Now}, warnings),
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
	if err := errors.Join(mgr.Add(host), mgr.Add(guard), mgr.Add(webhook), mgr.Add(streaming), mgr.Add(&KeyServer{Address: servers.KeysAddress, Dir: servers.Dir}), mgr.Add(sweeper)); err != nil {
		return nil, err
	}

	b := ctrl.NewControllerManagedBy(mgr).Named("pod").
		For(&corev1.Pod{}).
		// A Pod whose labels could not be written may be open, so an error never waits long.
		WithOptions(controller.Options{MaxConcurrentReconciles: 4, RateLimiter: workqueue.NewTypedMaxOfRateLimiter(
			workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](5*time.Millisecond, budgetRetry),
			&workqueue.TypedBucketRateLimiter[reconcile.Request]{Limiter: rate.NewLimiter(10, 100)},
		)}).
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
	b = b.Watches(&networkingv1.NetworkPolicy{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, policy client.Object) []reconcile.Request {
		return requests(ctx, mgr.GetClient(), &corev1.PodList{}, client.InNamespace(policy.GetNamespace()))
	}))
	if err := b.Complete(tracked("Pod", pods)); err != nil {
		return nil, err
	}

	if err := ctrl.NewControllerManagedBy(mgr).Named("service").
		For(&corev1.Service{}).
		WatchesRawSource(source.Kind(host.GetCache(), &corev1.Service{}, handler.TypedEnqueueRequestsFromMapFunc(
			func(_ context.Context, s *corev1.Service) []reconcile.Request {
				return virtualKey(s)
			}))).
		Complete(tracked("Service", services)); err != nil {
		return nil, err
	}

	if err := ctrl.NewControllerManagedBy(mgr).Named("persistentvolumeclaim").
		For(&corev1.PersistentVolumeClaim{}).
		WatchesRawSource(source.Kind(host.GetCache(), &corev1.PersistentVolumeClaim{}, handler.TypedEnqueueRequestsFromMapFunc(
			func(_ context.Context, claim *corev1.PersistentVolumeClaim) []reconcile.Request {
				return virtualKey(claim)
			}))).
		Complete(tracked("PersistentVolumeClaim", claims)); err != nil {
		return nil, err
	}
	if err := ctrl.NewControllerManagedBy(mgr).Named("storageclass").
		For(&storagev1.StorageClass{}).
		WatchesRawSource(source.Kind(host.GetCache(), &storagev1.StorageClass{}, handler.TypedEnqueueRequestsFromMapFunc(
			func(_ context.Context, class *storagev1.StorageClass) []reconcile.Request {
				return []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(class)}}
			}))).
		Complete(paced(classes)); err != nil {
		return nil, err
	}

	policies := &NetworkPolicyReconciler{
		Cluster: c, Host: hostSide, Virtual: virtualSide, Guard: guard, Events: textRecorder{mgr.GetEventRecorder("fastcluster")}, Now: time.Now,
	}
	if err := ctrl.NewControllerManagedBy(mgr).Named("networkpolicy").
		For(&networkingv1.NetworkPolicy{}).
		WatchesRawSource(source.Kind(host.GetCache(), &networkingv1.NetworkPolicy{}, handler.TypedEnqueueRequestsFromMapFunc(
			func(ctx context.Context, policy *networkingv1.NetworkPolicy) []reconcile.Request {
				if policy.Name == names.EgressPolicy {
					return requests(ctx, mgr.GetClient(), &networkingv1.NetworkPolicyList{})
				}
				return virtualKey(policy)
			}))).
		// Peers select namespaces by label.
		Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
			return requests(ctx, mgr.GetClient(), &networkingv1.NetworkPolicyList{})
		}), builder.WithPredicates(predicate.LabelChangedPredicate{})).
		Complete(tracked("NetworkPolicy", policies)); err != nil {
		return nil, err
	}

	if err := setupGateway(mgr, host, &GatewayReconciler{Cluster: c, Host: hostSide, Guard: guard, Events: textRecorder{mgr.GetEventRecorder("fastcluster")}}); err != nil {
		return nil, err
	}
	if c.AppGateway != nil {
		reconciler := &RouteReconciler{
			Cluster: c, Host: hostSide, Virtual: virtualSide, Guard: guard, Events: textRecorder{mgr.GetEventRecorder("fastcluster")}, Now: time.Now,
		}
		if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error { return startRoutes(ctx, mgr, host, reconciler) })); err != nil {
			return nil, err
		}
	}

	endpoints := &EndpointSliceReconciler{
		Cluster: c, Host: hostSide, Virtual: virtualSide, Guard: guard, Events: textRecorder{mgr.GetEventRecorder("fastcluster")}, Now: time.Now,
	}
	if err := errors.Join(
		host.GetFieldIndexer().IndexField(context.Background(), &corev1.Pod{}, indexPodIP, podAddresses),
		mgr.GetFieldIndexer().IndexField(context.Background(), &discoveryv1.EndpointSlice{}, indexAddress, sliceAddresses),
	); err != nil {
		return nil, err
	}
	if err := ctrl.NewControllerManagedBy(mgr).Named("endpointslice").
		For(&discoveryv1.EndpointSlice{}).
		WatchesRawSource(source.Kind(host.GetCache(), &discoveryv1.EndpointSlice{}, handler.TypedEnqueueRequestsFromMapFunc(
			func(_ context.Context, slice *discoveryv1.EndpointSlice) []reconcile.Request {
				return virtualKey(slice)
			}))).
		Watches(&corev1.Service{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, service client.Object) []reconcile.Request {
			return requests(ctx, mgr.GetClient(), &discoveryv1.EndpointSliceList{}, client.InNamespace(service.GetNamespace()),
				client.MatchingLabels{discoveryv1.LabelServiceName: service.GetName()})
		})).
		// The host Service gets and loses its selector later than the virtual one.
		WatchesRawSource(source.Kind(host.GetCache(), &corev1.Service{}, handler.TypedEnqueueRequestsFromMapFunc(
			func(ctx context.Context, service *corev1.Service) []reconcile.Request {
				origin := service.GetAnnotations()
				return requests(ctx, mgr.GetClient(), &discoveryv1.EndpointSliceList{}, client.InNamespace(origin[translate.AnnotationNamespace]),
					client.MatchingLabels{discoveryv1.LabelServiceName: origin[translate.AnnotationName]})
			}))).
		// The address of a Pod that is gone may belong to another cluster a moment later.
		WatchesRawSource(source.Kind(host.GetCache(), &corev1.Pod{}, handler.TypedEnqueueRequestsFromMapFunc(
			func(ctx context.Context, pod *corev1.Pod) []reconcile.Request {
				var out []reconcile.Request
				for _, address := range podAddresses(pod) {
					out = append(out, requests(ctx, mgr.GetClient(), &discoveryv1.EndpointSliceList{}, client.MatchingFields{indexAddress: address})...)
				}
				return out
			}))).
		Complete(tracked("EndpointSlice", endpoints)); err != nil {
		return nil, err
	}

	if err := ctrl.NewControllerManagedBy(mgr).Named("event").
		WatchesRawSource(source.Kind(host.GetCache(), &corev1.Event{}, handler.TypedEnqueueRequestsFromMapFunc(
			func(_ context.Context, event *corev1.Event) []reconcile.Request {
				return []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(event)}}
			}))).
		Complete(paced(&EventReconciler{Cluster: c, Host: hostSide, Virtual: virtualSide, Guard: guard})); err != nil {
		return nil, err
	}

	sameName := handler.TypedEnqueueRequestsFromMapFunc(func(_ context.Context, node *corev1.Node) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(node)}}
	})
	err = ctrl.NewControllerManagedBy(mgr).Named("node").
		For(&corev1.Node{}, builder.WithPredicates(predicate.ResourceVersionChangedPredicate{})).
		WatchesRawSource(source.Kind(host.GetCache(), &corev1.Node{}, sameName)).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(paced(nodes))
	return sweeper, err
}

// setupGateway watches the policies also in a cluster without a Gateway, to remove those that an earlier one has left.
func setupGateway(mgr ctrl.Manager, host cluster.Cluster, r *GatewayReconciler) error {
	request := func(service string) reconcile.Request {
		return reconcile.Request{NamespacedName: types.NamespacedName{Namespace: r.Cluster.workload(), Name: service}}
	}
	b := ctrl.NewControllerManagedBy(mgr).Named("gateway").
		WatchesRawSource(source.Kind(host.GetCache(), &networkingv1.NetworkPolicy{}, handler.TypedEnqueueRequestsFromMapFunc(
			func(_ context.Context, policy *networkingv1.NetworkPolicy) []reconcile.Request {
				if service, ok := translate.GatewayPolicyService(policy.Name); ok {
					return []reconcile.Request{request(service)}
				}
				return nil
			})))
	if r.Cluster.AppGateway != nil {
		if err := host.GetFieldIndexer().IndexField(context.Background(), &gatewayv1.HTTPRoute{}, indexBackend, func(obj client.Object) []string {
			return translate.Backends(obj.(*gatewayv1.HTTPRoute))
		}); err != nil {
			return err
		}
		b = b.WatchesRawSource(source.Kind(host.GetCache(), &corev1.Service{}, handler.TypedEnqueueRequestsFromMapFunc(
			func(_ context.Context, service *corev1.Service) []reconcile.Request {
				return []reconcile.Request{request(service.Name)}
			}))).
			// After a change these are the backends of both the old and the new route.
			WatchesRawSource(source.Kind(host.GetCache(), &gatewayv1.HTTPRoute{}, handler.TypedEnqueueRequestsFromMapFunc(
				func(_ context.Context, route *gatewayv1.HTTPRoute) []reconcile.Request {
					var out []reconcile.Request
					for _, service := range translate.Backends(route) {
						out = append(out, request(service))
					}
					return out
				})))
	}
	return b.Complete(tracked("GatewayPolicy", r))
}

// startRoutes adds the controller for routes as soon as the virtual cluster has their kind and the syncer has read them all.
// The operator installs the kind, but the developer can break it. Every controller waits for its whole cache and ends the
// syncer when that takes too long, so the routes have a cache of their own.
func startRoutes(ctx context.Context, mgr ctrl.Manager, host cluster.Cluster, r *RouteReconciler) error {
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(routeKind.GroupVersion().WithKind("HTTPRouteList"))
	for r.Virtual.Live.List(ctx, list, client.Limit(1)) != nil {
		if !sleep(ctx, watchPeriod) {
			return nil
		}
	}
	// Only the metadata is watched: what a developer puts into a route, or into the definition of the kind, cannot stop it.
	kind := &metav1.PartialObjectMetadata{}
	kind.SetGroupVersionKind(routeKind)
	routes, err := cache.New(mgr.GetConfig(), cache.Options{Scheme: mgr.GetScheme(), Mapper: mgr.GetRESTMapper()})
	if err != nil {
		return err
	}
	informer, err := routes.GetInformer(ctx, kind, cache.BlockUntilSynced(false))
	if err != nil {
		return err
	}
	if err := mgr.Add(manager.RunnableFunc(routes.Start)); err != nil {
		return err
	}
	for since := time.Now(); !informer.HasSynced(); {
		if time.Since(since) > routesPatience && !r.Guard.routesBlocked.Swap(true) {
			log.FromContext(ctx).Info("The routes of the cluster cannot be read, so they are not synchronized")
		}
		if !sleep(ctx, time.Second) {
			return nil
		}
	}
	r.Guard.routesBlocked.Store(false)
	inNamespace := func(ctx context.Context, namespace string) []reconcile.Request {
		return requests(ctx, routes, list.DeepCopy(), client.InNamespace(namespace))
	}
	return ctrl.NewControllerManagedBy(mgr).Named("httproute").
		WatchesRawSource(source.Kind(routes, kind, handler.TypedEnqueueRequestsFromMapFunc(
			func(_ context.Context, route *metav1.PartialObjectMetadata) []reconcile.Request {
				return []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(route)}}
			}))).
		WatchesRawSource(source.Kind(host.GetCache(), &gatewayv1.HTTPRoute{}, handler.TypedEnqueueRequestsFromMapFunc(
			func(_ context.Context, route *gatewayv1.HTTPRoute) []reconcile.Request {
				return virtualKey(route)
			}))).
		// Backends appear, disappear and lose their selectors.
		Watches(&corev1.Service{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, service client.Object) []reconcile.Request {
			return inNamespace(ctx, service.GetNamespace())
		})).
		WatchesRawSource(source.Kind(host.GetCache(), &corev1.Service{}, handler.TypedEnqueueRequestsFromMapFunc(
			func(ctx context.Context, service *corev1.Service) []reconcile.Request {
				if namespace := service.GetAnnotations()[translate.AnnotationNamespace]; namespace != "" {
					return inNamespace(ctx, namespace)
				}
				return nil
			}))).
		WatchesRawSource(source.Kind(host.GetCache(), &networkingv1.NetworkPolicy{}, handler.TypedEnqueueRequestsFromMapFunc(
			func(ctx context.Context, policy *networkingv1.NetworkPolicy) []reconcile.Request {
				if _, ok := translate.GatewayPolicyService(policy.Name); ok {
					return inNamespace(ctx, policy.GetAnnotations()[translate.AnnotationNamespace])
				}
				return nil
			}))).
		Complete(tracked("HTTPRoute", r))
}

// WaitHost returns when the host API server answers. Without it the syncer cannot start, and the kubelet restarts a Pod
// that fails again and again after longer and longer pauses.
func WaitHost(ctx context.Context, config *rest.Config) error {
	config = rest.CopyConfig(config)
	config.Timeout = watchPeriod
	host, err := discovery.NewDiscoveryClientForConfig(config)
	if err != nil {
		return err
	}
	return retry(ctx, func(context.Context) error {
		_, err := host.ServerGroups()
		return err
	})
}

// Wait returns when the virtual API server answers and the operator has given the syncer its rights.
func Wait(ctx context.Context, virtual client.Reader) error {
	return retry(ctx, func(ctx context.Context) error {
		if err := virtual.List(ctx, &corev1.PodList{}, client.Limit(1)); err != nil {
			return err
		}
		return virtual.Get(ctx, client.ObjectKey{Name: metav1.NamespaceSystem}, &corev1.Namespace{})
	})
}

// retry logs why it still waits at the first failure and then once a minute.
func retry(ctx context.Context, attempt func(context.Context) error) error {
	var logged time.Time
	for {
		limited, cancel := context.WithTimeout(ctx, watchPeriod)
		err := attempt(limited)
		cancel()
		if err == nil {
			return nil
		}
		if time.Since(logged) >= time.Minute {
			log.FromContext(ctx).Info("Still waiting", "reason", err.Error())
			logged = time.Now()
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
