// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"maps"
	"reflect"

	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/frans-hub-io/fastcluster/internal/names"
)

// apply creates desired or corrects the live object. It writes only when something differs, so a repeated
// reconcile sends no write requests. It never touches an object of another owner.
func (r *Reconciler) apply(ctx context.Context, desired client.Object) error {
	if hashed(desired) {
		hash, err := hashJSON(desired)
		if err != nil {
			return err
		}
		annotations := maps.Clone(desired.GetAnnotations())
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[names.AnnotationSpecHash] = hash
		desired.SetAnnotations(annotations)
	}

	live := reflect.New(reflect.TypeOf(desired).Elem()).Interface().(client.Object)
	key := client.ObjectKeyFromObject(desired)
	err := r.reader(desired).Get(ctx, key, live)
	if apierrors.IsNotFound(err) {
		err = r.Create(ctx, desired)
		if !apierrors.IsAlreadyExists(err) {
			return err
		}
		// The cache is behind, or the object belongs to someone else. Only the API server knows.
		err = r.APIReader.Get(ctx, key, live)
	}
	if err != nil {
		return err
	}
	if live.GetLabels()[names.LabelClusterUID] != desired.GetLabels()[names.LabelClusterUID] {
		return fmt.Errorf("%T %s exists and belongs to another owner", desired, key)
	}
	if !differs(desired, live) {
		return nil
	}
	updated := live.DeepCopyObject().(client.Object)
	updated.SetLabels(merge(live.GetLabels(), desired.GetLabels()))
	updated.SetAnnotations(merge(live.GetAnnotations(), desired.GetAnnotations()))
	copySpec(desired, updated)
	return r.Update(ctx, updated)
}

// reader returns the API server for kinds that the operator may not list across namespaces, that the host may not have or
// of which the cache has only the metadata.
func (r *Reconciler) reader(obj client.Object) client.Reader {
	switch obj.(type) {
	case *corev1.Secret, *corev1.ConfigMap, *coordinationv1.Lease, *networkingv1.NetworkPolicy, *gatewayv1.TLSRoute:
		return r.APIReader
	}
	return r.Client
}

// hashed kinds get defaults from the API server, so their live spec never equals the desired one.
func hashed(obj client.Object) bool {
	switch obj.(type) {
	case *appsv1.StatefulSet, *appsv1.Deployment, *corev1.Service, *gatewayv1.TLSRoute:
		return true
	}
	return false
}

func differs(desired, live client.Object) bool {
	if !contains(live.GetLabels(), desired.GetLabels()) || !contains(live.GetAnnotations(), desired.GetAnnotations()) {
		return true
	}
	equal := equality.Semantic
	switch d := desired.(type) {
	case *appsv1.StatefulSet:
		want, have := d.Spec, live.(*appsv1.StatefulSet).Spec
		want.PodManagementPolicy = have.PodManagementPolicy // Immutable.
		return !equal.DeepDerivative(want, have)
	case *appsv1.Deployment:
		return !equal.DeepDerivative(d.Spec, live.(*appsv1.Deployment).Spec)
	case *corev1.Service:
		return !equal.DeepDerivative(d.Spec, live.(*corev1.Service).Spec)
	case *gatewayv1.TLSRoute:
		return !equal.DeepDerivative(d.Spec, live.(*gatewayv1.TLSRoute).Spec)
	case *corev1.Secret:
		return !equal.DeepEqual(d.Data, live.(*corev1.Secret).Data)
	case *corev1.ResourceQuota:
		return !equal.DeepEqual(d.Spec, live.(*corev1.ResourceQuota).Spec)
	case *corev1.LimitRange:
		return !equal.DeepEqual(d.Spec, live.(*corev1.LimitRange).Spec)
	case *networkingv1.NetworkPolicy:
		return !equal.DeepEqual(d.Spec, live.(*networkingv1.NetworkPolicy).Spec)
	case *corev1.ServiceAccount:
		return !equal.DeepEqual(d.AutomountServiceAccountToken, live.(*corev1.ServiceAccount).AutomountServiceAccountToken)
	case *rbacv1.RoleBinding:
		return !equal.DeepEqual(d.Subjects, live.(*rbacv1.RoleBinding).Subjects)
	case *rbacv1.ClusterRoleBinding:
		return !equal.DeepEqual(d.Subjects, live.(*rbacv1.ClusterRoleBinding).Subjects)
	case *corev1.Namespace, *corev1.PersistentVolumeClaim, *corev1.ConfigMap, *coordinationv1.Lease:
		return false
	}
	panic(fmt.Sprintf("apply: unsupported type %T", desired))
}

func copySpec(desired, target client.Object) {
	switch d := desired.(type) {
	case *appsv1.StatefulSet:
		t := target.(*appsv1.StatefulSet)
		t.Spec.Replicas, t.Spec.Template, t.Spec.MinReadySeconds = d.Spec.Replicas, d.Spec.Template, d.Spec.MinReadySeconds
	case *appsv1.Deployment:
		t := target.(*appsv1.Deployment)
		t.Spec.Replicas, t.Spec.Template, t.Spec.MinReadySeconds, t.Spec.Strategy = d.Spec.Replicas, d.Spec.Template, d.Spec.MinReadySeconds, d.Spec.Strategy
	case *corev1.Service:
		t := target.(*corev1.Service)
		t.Spec.Type, t.Spec.Selector, t.Spec.Ports = d.Spec.Type, d.Spec.Selector, d.Spec.Ports
	case *gatewayv1.TLSRoute:
		target.(*gatewayv1.TLSRoute).Spec = d.Spec
	case *corev1.Secret:
		target.(*corev1.Secret).Data = d.Data
	case *corev1.ResourceQuota:
		target.(*corev1.ResourceQuota).Spec = d.Spec
	case *corev1.LimitRange:
		target.(*corev1.LimitRange).Spec = d.Spec
	case *networkingv1.NetworkPolicy:
		target.(*networkingv1.NetworkPolicy).Spec = d.Spec
	case *corev1.ServiceAccount:
		target.(*corev1.ServiceAccount).AutomountServiceAccountToken = d.AutomountServiceAccountToken
	case *rbacv1.RoleBinding:
		target.(*rbacv1.RoleBinding).Subjects = d.Subjects
	case *rbacv1.ClusterRoleBinding:
		target.(*rbacv1.ClusterRoleBinding).Subjects = d.Subjects
	}
}

func contains(have, want map[string]string) bool {
	for k, v := range want {
		if got, ok := have[k]; !ok || got != v {
			return false
		}
	}
	return true
}

func merge(base, extra map[string]string) map[string]string {
	out := maps.Clone(base)
	if out == nil {
		out = map[string]string{}
	}
	maps.Copy(out, extra)
	return out
}
