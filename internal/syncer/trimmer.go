// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"slices"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

// Trimmer removes addresses from the host EndpointSlices of the syncer when no running Pod of the cluster has them any
// more, because another cluster may get them next. It looks at the host only and can only take away. So it needs neither
// the virtual API nor the known database, and it works while everything else of the syncer waits.
type Trimmer struct {
	Cluster Cluster
	Host    Side
}

// NewTrimmer returns a manager of its own, because the manager of the virtual cluster starts only when the virtual API
// server answers.
func NewTrimmer(hostConfig *rest.Config, scheme *runtime.Scheme, c Cluster, budget *Budget) (ctrl.Manager, error) {
	all := HostCache(c).ByObject
	byObject := map[client.Object]cache.ByObject{}
	for obj, options := range all {
		switch obj.(type) {
		case *corev1.Pod, *discoveryv1.EndpointSlice:
			byObject[obj] = options
		}
	}
	mgr, err := ctrl.NewManager(hostConfig, ctrl.Options{
		Scheme: scheme, Cache: cache.Options{ByObject: byObject},
		Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Controller: config.Controller{SkipNameValidation: new(true)},
	})
	if err != nil {
		return nil, err
	}
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &discoveryv1.EndpointSlice{}, indexAddress, sliceAddresses); err != nil {
		return nil, err
	}
	err = ctrl.NewControllerManagedBy(mgr).Named("endpointslice-trimmer").
		For(&discoveryv1.EndpointSlice{}).
		// An update is mapped twice, with the old and with the new addresses.
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, pod client.Object) []reconcile.Request {
			var out []reconcile.Request
			for _, address := range podAddresses(pod) {
				out = append(out, requests(ctx, mgr.GetClient(), &discoveryv1.EndpointSliceList{}, client.MatchingFields{indexAddress: address})...)
			}
			return out
		})).
		Complete(&Trimmer{Cluster: c, Host: Side{Client: writer{mgr.GetClient(), budget}, Live: mgr.GetAPIReader()}})
	return mgr, err
}

// Reconcile implements reconcile.Reconciler. The request names a host EndpointSlice.
func (t *Trimmer) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	slice := &discoveryv1.EndpointSlice{}
	if err := t.Host.Get(ctx, req.NamespacedName, slice); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if changed, err := t.trim(ctx, t.Host, slice); err != nil || !changed {
		return ctrl.Result{}, err
	}
	// The cache may not know a new Pod yet.
	found, err := live(ctx, t.Host.Live, req.Namespace, req.Name, slice)
	if err != nil || !found {
		return ctrl.Result{}, err
	}
	before := slice.DeepCopy()
	if changed, err := t.trim(ctx, t.Host.Live, slice); err != nil || !changed {
		return ctrl.Result{}, err
	}
	err = t.Host.Patch(ctx, slice, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	if isDelayed(err) {
		// The address can belong to another cluster at once, so it cannot stay until the turn of the slice. The whole slice
		// goes instead, which stores nothing, and comes back from the virtual cluster at its turn.
		err = t.Host.Delete(ctx, before, client.Preconditions{UID: &before.UID, ResourceVersion: &before.ResourceVersion})
	}
	return ctrl.Result{}, client.IgnoreNotFound(err)
}

// trim leaves only addresses that a running Pod of this cluster has.
func (t *Trimmer) trim(ctx context.Context, reader client.Reader, slice *discoveryv1.EndpointSlice) (bool, error) {
	if !t.Cluster.owns(slice) || slice.Labels[discoveryv1.LabelManagedBy] != translate.SliceManager {
		return false, nil
	}
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.InNamespace(t.Cluster.workload()), client.MatchingLabels{names.LabelClusterUID: t.Cluster.UID}); err != nil {
		return false, err
	}
	running := map[string]bool{}
	for i := range pods.Items {
		if p := &pods.Items[i]; !terminal(p) {
			for _, address := range podAddresses(p) {
				running[address] = true
			}
		}
	}
	changed := false
	var endpoints []discoveryv1.Endpoint
	for _, e := range slice.Endpoints {
		kept := slices.DeleteFunc(slices.Clone(e.Addresses), func(address string) bool { return !running[address] })
		changed = changed || len(kept) != len(e.Addresses)
		if e.Addresses = kept; len(kept) > 0 {
			endpoints = append(endpoints, e)
		}
	}
	slice.Endpoints = endpoints
	return changed, nil
}
