// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"slices"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
	"github.com/frans-hub-io/fastcluster/internal/virtualapi"
)

const maxHostnames = 20

// routing reports the addresses of applications and closes the way from the Gateway when a cluster does not have it any
// more. It returns the settings for the syncer, which cannot start with a Gateway while the host has no Gateway API.
func (r *Reconciler) routing(ctx context.Context, vc *v1alpha1.VirtualCluster) (controlplane.Settings, error) {
	settings := r.Settings
	if !controlplane.Routed(vc, settings) {
		vc.Status.Routing = nil
		if vc.Spec.Routing.Gateway == v1alpha1.RoutingShared {
			setCondition(vc, v1alpha1.ConditionRoutingReady, false, "NoGateway", "this installation has no Gateway for applications")
		} else {
			meta.RemoveStatusCondition(&vc.Status.Conditions, v1alpha1.ConditionRoutingReady)
		}
		return settings, r.closeRouting(ctx, vc)
	}
	routes := &gatewayv1.HTTPRouteList{}
	err := r.APIReader.List(ctx, routes, ownRoutes(vc)...)
	if missingKind(err) {
		vc.Status.Routing = nil
		setCondition(vc, v1alpha1.ConditionRoutingReady, false, "NoGatewayAPI", "the host does not serve HTTPRoute v1 of the Gateway API")
		settings.AppGateway = controlplane.Gateway{}
		return settings, nil
	}
	if err != nil {
		return settings, err
	}
	vc.Status.Routing = routingStatus(vc.Name, settings.AppGateway, routes.Items)
	return settings, nil
}

func ownRoutes(vc *v1alpha1.VirtualCluster) []client.ListOption {
	return []client.ListOption{client.InNamespace(names.WorkloadNamespace(vc.Name)), client.MatchingLabels{names.LabelClusterUID: string(vc.UID)}}
}

func missingKind(err error) bool { return meta.IsNoMatchError(err) || apierrors.IsNotFound(err) }

// routingStatus lists the names that the Gateway has accepted. The syncer has written the routes, so the names are checked.
func routingStatus(cluster string, gateway controlplane.Gateway, routes []gatewayv1.HTTPRoute) *v1alpha1.RoutingStatus {
	var hostnames []string
	for _, route := range routes {
		if !slices.ContainsFunc(route.Status.Parents, func(p gatewayv1.RouteParentStatus) bool {
			ref := p.ParentRef
			return ref.Namespace != nil && string(*ref.Namespace) == gateway.Listener.Namespace && string(ref.Name) == gateway.Listener.Name &&
				ref.SectionName != nil && string(*ref.SectionName) == gateway.Listener.Section &&
				meta.IsStatusConditionTrue(p.Conditions, string(gatewayv1.RouteConditionAccepted))
		}) {
			continue
		}
		for _, hostname := range route.Spec.Hostnames {
			if translate.OwnsHostname(string(hostname), cluster, gateway.Domain) {
				hostnames = append(hostnames, string(hostname))
			}
		}
	}
	slices.Sort(hostnames)
	hostnames = slices.Compact(hostnames)
	return &v1alpha1.RoutingStatus{Count: int32(len(hostnames)), Hostnames: hostnames[:min(len(hostnames), maxHostnames)]}
}

// closeRouting takes back what routing has opened. Without the annotations the host refuses every new route, also from a
// syncer that still runs with the old settings. That is why they go first.
func (r *Reconciler) closeRouting(ctx context.Context, vc *v1alpha1.VirtualCluster) error {
	ns := &corev1.Namespace{}
	if err := r.Get(ctx, client.ObjectKey{Name: names.WorkloadNamespace(vc.Name)}, ns); err != nil {
		return client.IgnoreNotFound(err) // The cache does not have a new namespace yet, and nothing is open there.
	}
	before := ns.DeepCopy()
	delete(ns.Annotations, names.AnnotationRouteDomain)
	delete(ns.Annotations, names.AnnotationRouteParent)
	if len(ns.Annotations) != len(before.Annotations) {
		if err := r.Patch(ctx, ns, client.MergeFrom(before)); err != nil {
			return err
		}
	}
	policy := &networkingv1.NetworkPolicy{}
	err := r.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: names.GatewayPolicy}, policy)
	if err == nil {
		err = r.Delete(ctx, policy, client.Preconditions{UID: &policy.UID})
	}
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	routes := &gatewayv1.HTTPRouteList{}
	if err := r.APIReader.List(ctx, routes, append(ownRoutes(vc), client.Limit(1))...); err != nil || len(routes.Items) == 0 {
		if missingKind(err) {
			return nil
		}
		return err
	}
	return r.deleteRoutes(ctx, ns.Name)
}

// deleteRoutes removes every route of a namespace that belongs to a virtual cluster.
func (r *Reconciler) deleteRoutes(ctx context.Context, namespace string) error {
	err := r.DeleteAllOf(ctx, &gatewayv1.HTTPRoute{}, client.InNamespace(namespace))
	if missingKind(err) {
		return nil
	}
	return err
}

// installRoutes gives the virtual cluster the HTTPRoute kind. A definition that is there already belongs to the developer
// and stays as it is.
func (r *Reconciler) installRoutes(ctx context.Context, vc *v1alpha1.VirtualCluster, root map[string][]byte) {
	served, err := r.installRouteCRD(ctx, vc, root)
	switch {
	case err != nil:
		setCondition(vc, v1alpha1.ConditionRoutingReady, false, "KindNotInstalled", virtualapi.Error(err).Error())
	case !served:
		setCondition(vc, v1alpha1.ConditionRoutingReady, false, "KindNotServed", "the definition of HTTPRoute in the virtual cluster does not serve v1")
	default:
		setCondition(vc, v1alpha1.ConditionRoutingReady, true, "Available", "")
	}
}

func (r *Reconciler) installRouteCRD(ctx context.Context, vc *v1alpha1.VirtualCluster, root map[string][]byte) (served bool, err error) {
	virtual, err := r.VirtualDynamic(vc, root)
	if err != nil {
		return false, err
	}
	desired, err := controlplane.RouteCRD()
	if err != nil {
		return false, err
	}
	crds := virtual.Resource(schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"})
	live, err := crds.Get(ctx, desired.GetName(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		live, err = crds.Create(ctx, desired.DeepCopy(), metav1.CreateOptions{})
	}
	if err != nil {
		return false, err
	}
	versions, _, _ := unstructured.NestedSlice(live.Object, "spec", "versions")
	return slices.ContainsFunc(versions, func(v any) bool {
		version, _ := v.(map[string]any)
		return version["name"] == gatewayv1.SchemeGroupVersion.Version && version["served"] == true
	}), nil
}

// ConnectVirtualDynamic is ConnectVirtual for kinds without a Go client.
func ConnectVirtualDynamic(vc *v1alpha1.VirtualCluster, root map[string][]byte) (dynamic.Interface, error) {
	config, err := virtualConfig(vc, root)
	if err != nil {
		return nil, err
	}
	return dynamic.NewForConfig(virtualapi.Limited(config, maxVirtualAnswer))
}
