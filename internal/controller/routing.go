// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
	"github.com/frans-hub-io/fastcluster/internal/virtualapi"
)

const (
	maxHostnames = 20
	// A route of a syncer has up to 64 KiB, so the operator holds only a few of them at a time.
	routesPerPage = 10
)

// routing reports the addresses of applications and closes the way from the Gateway when a cluster does not have it any
// more. It returns the settings for the syncer, which cannot start with a Gateway while the host has no Gateway API.
func (r *Reconciler) routing(ctx context.Context, vc *v1alpha1.VirtualCluster) (controlplane.Settings, error) {
	settings := r.Settings
	if err := r.removeOpenPolicy(ctx, vc); err != nil {
		return settings, err
	}
	if !controlplane.Routed(vc, settings) {
		vc.Status.Routing = nil
		if vc.Spec.Routing.Gateway == v1alpha1.RoutingShared {
			setCondition(vc, v1alpha1.ConditionRoutingReady, false, "NoGateway", "this installation has no Gateway for applications")
		} else {
			meta.RemoveStatusCondition(&vc.Status.Conditions, v1alpha1.ConditionRoutingReady)
		}
		return settings, r.closeRouting(ctx, vc)
	}
	hostnames, err := r.acceptedHostnames(ctx, vc, settings.AppGateway)
	if missingKind(err) {
		vc.Status.Routing = nil
		setCondition(vc, v1alpha1.ConditionRoutingReady, false, "NoGatewayAPI", "the host does not serve HTTPRoute v1 of the Gateway API")
		settings.AppGateway = controlplane.Gateway{}
		return settings, nil
	}
	if err != nil {
		return settings, err
	}
	vc.Status.Routing = &v1alpha1.RoutingStatus{Count: int32(len(hostnames)), Hostnames: hostnames[:min(len(hostnames), maxHostnames)]}
	return settings, nil
}

// acceptedHostnames returns the names that the Gateway has accepted. It deletes the routes that do not belong to the present
// Gateway and domain. The host refuses new ones, but the syncer can be old, away or paused.
func (r *Reconciler) acceptedHostnames(ctx context.Context, vc *v1alpha1.VirtualCluster, gateway controlplane.Gateway) ([]string, error) {
	namespace := client.InNamespace(names.WorkloadNamespace(vc.Name))
	var hostnames, unfit []string
	for next := ""; ; {
		routes := &gatewayv1.HTTPRouteList{}
		if err := r.APIReader.List(ctx, routes, namespace, client.Limit(routesPerPage), client.Continue(next)); err != nil {
			return nil, err
		}
		for i := range routes.Items {
			switch route := &routes.Items[i]; {
			case !route.DeletionTimestamp.IsZero():
			case !fits(route, vc, gateway):
				unfit = append(unfit, strings.Clone(route.Name))
			case accepted(route, gateway):
				for _, hostname := range route.Spec.Hostnames {
					hostnames = append(hostnames, strings.Clone(string(hostname)))
				}
			}
		}
		if next = routes.Continue; next == "" {
			break
		}
	}
	for _, name := range unfit {
		log.FromContext(ctx).Info("Deleting a route that does not belong to the present Gateway and domain", "route", name)
		if err := r.DeleteAllOf(ctx, &gatewayv1.HTTPRoute{}, namespace, client.MatchingFields{metav1.ObjectNameField: name}); err != nil {
			return nil, err
		}
	}
	slices.Sort(hostnames)
	return slices.Compact(hostnames), nil
}

func fits(route *gatewayv1.HTTPRoute, vc *v1alpha1.VirtualCluster, gateway controlplane.Gateway) bool {
	return contains(route.Labels, controlplane.Labels(vc, "")) && len(route.Spec.ParentRefs) == 1 && attached(route.Spec.ParentRefs[0], gateway) &&
		len(route.Spec.Hostnames) > 0 && !slices.ContainsFunc(route.Spec.Hostnames, func(h gatewayv1.Hostname) bool {
		return !translate.OwnsHostname(string(h), vc.Name, gateway.Domain)
	})
}

func attached(ref gatewayv1.ParentReference, gateway controlplane.Gateway) bool {
	return ref.Namespace != nil && string(*ref.Namespace) == gateway.Listener.Namespace && string(ref.Name) == gateway.Listener.Name &&
		ref.SectionName != nil && string(*ref.SectionName) == gateway.Listener.Section
}

func accepted(route *gatewayv1.HTTPRoute, gateway controlplane.Gateway) bool {
	return slices.ContainsFunc(route.Status.Parents, func(p gatewayv1.RouteParentStatus) bool {
		return attached(p.ParentRef, gateway) && meta.IsStatusConditionTrue(p.Conditions, string(gatewayv1.RouteConditionAccepted))
	})
}

func missingKind(err error) bool { return meta.IsNoMatchError(err) || apierrors.IsNotFound(err) }

// removeOpenPolicy takes away the policy with which earlier versions let the Gateway reach every Pod of a cluster.
func (r *Reconciler) removeOpenPolicy(ctx context.Context, vc *v1alpha1.VirtualCluster) error {
	policy := &networkingv1.NetworkPolicy{}
	err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: names.WorkloadNamespace(vc.Name), Name: names.GatewayPolicy}, policy)
	if err == nil {
		err = r.Delete(ctx, policy, client.Preconditions{UID: &policy.UID})
	}
	return client.IgnoreNotFound(err)
}

// closeRouting deletes the routes. isolate has emptied the annotations and closed the policies for the Gateway before, so
// the host refuses every new route, also from a syncer that still runs with the old settings.
func (r *Reconciler) closeRouting(ctx context.Context, vc *v1alpha1.VirtualCluster) error {
	ns := &corev1.Namespace{}
	if err := r.Get(ctx, client.ObjectKey{Name: names.WorkloadNamespace(vc.Name)}, ns); err != nil {
		return client.IgnoreNotFound(err) // The cache does not have a new namespace yet, and nothing is open there.
	}
	// Every route of the namespace, also one without the labels of the cluster.
	routes := &gatewayv1.HTTPRouteList{}
	if err := r.APIReader.List(ctx, routes, client.InNamespace(ns.Name), client.Limit(1)); err != nil || len(routes.Items) == 0 {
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
// and stays as it is. readable is what the syncer says about the routes.
func (r *Reconciler) installRoutes(ctx context.Context, vc *v1alpha1.VirtualCluster, root map[string][]byte, readable bool) {
	served, err := r.installRouteCRD(ctx, vc, root)
	switch {
	case err != nil:
		setCondition(vc, v1alpha1.ConditionRoutingReady, false, "KindNotInstalled", virtualapi.Error(err).Error())
	case !served:
		setCondition(vc, v1alpha1.ConditionRoutingReady, false, "KindNotServed", "the definition of HTTPRoute in the virtual cluster does not serve v1")
	case !readable:
		setCondition(vc, v1alpha1.ConditionRoutingReady, false, "KindNotReadable", "the syncer cannot read the HTTPRoutes of the virtual cluster; look at the definition of the kind there")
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
