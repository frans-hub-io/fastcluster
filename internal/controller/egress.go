// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

// isolate writes the namespaces and everything that limits the network of the cluster, and tells in the status whether
// spec.egress is in force. It returns the Service ranges of the host.
func (r *Reconciler) isolate(ctx context.Context, vc *v1alpha1.VirtualCluster) ([]string, error) {
	cidrs, problems, err := r.applyIsolation(ctx, vc)
	var blocked *blockedError
	switch {
	case errors.As(err, &blocked):
		setCondition(vc, v1alpha1.ConditionEgressApplied, false, blocked.reason, blocked.message)
	case err != nil:
		setCondition(vc, v1alpha1.ConditionEgressApplied, false, "ApplyFailed", err.Error())
	case len(problems) > 0:
		setCondition(vc, v1alpha1.ConditionEgressApplied, false, "EntryNotApplied", strings.Join(problems, "; "))
	default:
		setCondition(vc, v1alpha1.ConditionEgressApplied, true, "Applied", "")
	}
	return cidrs, err
}

func (r *Reconciler) applyIsolation(ctx context.Context, vc *v1alpha1.VirtualCluster) (cidrs, problems []string, err error) {
	if cidrs, err = r.serviceCIDRs(ctx); err != nil {
		return nil, nil, err
	}
	egress, problems := controlplane.Egress(vc, r.Settings, cidrs)
	// The annotation of the workload namespace goes first. From then on the host refuses wider policies of the syncer.
	for _, ns := range controlplane.Namespaces(vc, r.Settings, egress) {
		if err := r.applyNamespace(ctx, vc, ns); err != nil {
			return nil, nil, err
		}
	}
	if err := r.bindOperator(ctx, vc, names.WorkloadNamespace(vc.Name), names.SystemNamespace(vc.Name)); err != nil {
		return nil, nil, err
	}
	for _, policy := range controlplane.NetworkPolicies(vc, r.Settings, egress) {
		if err := r.apply(ctx, policy); err != nil {
			return nil, nil, err
		}
	}
	return cidrs, problems, r.narrowPolicies(ctx, vc, egress, controlplane.GatewayPeer(vc, r.Settings))
}

// policiesPerPage is how many policies of a syncer the operator lists at a time, as metadata.
const policiesPerPage = 50

// narrowedPolicies are the resource versions of the policies that are inside an allowance.
type narrowedPolicies struct {
	allowance string
	versions  map[types.UID]string
}

// narrowPolicies cuts the policies that the syncer has written down to the allowance and closes them for every Gateway but
// the present one, which can be nil. The admission policy stops only new writes, and the syncer may be away, paused or old.
func (r *Reconciler) narrowPolicies(ctx context.Context, vc *v1alpha1.VirtualCluster, allowed []translate.Allowance, gateway *networkingv1.NetworkPolicyPeer) error {
	allowance, err := hashJSON([]any{allowed, gateway})
	if err != nil {
		return err
	}
	last, _ := r.narrowed.Load(vc.UID)
	known, _ := last.(narrowedPolicies)
	// The cache can lack a policy that was written just before the allowance changed.
	var reader client.Reader = r.Client
	options := client.ListOptions{Namespace: names.WorkloadNamespace(vc.Name), LabelSelector: labels.SelectorFromSet(labels.Set{names.LabelClusterUID: string(vc.UID)})}
	if known.allowance != allowance {
		reader, known = r.APIReader, narrowedPolicies{}
		options.Limit = policiesPerPage // The cache has no pages.
	}
	checked := map[types.UID]string{}
	var failures []error
	for {
		// A syncer has written them, so they are read whole only one at a time.
		policies := &metav1.PartialObjectMetadataList{}
		policies.SetGroupVersionKind(networkingv1.SchemeGroupVersion.WithKind("NetworkPolicyList"))
		if err := reader.List(ctx, policies, &options); err != nil {
			return err
		}
		for i := range policies.Items {
			p := &policies.Items[i]
			if !translated(p) {
				continue
			}
			version := known.versions[p.UID]
			if version != p.ResourceVersion {
				if version, err = r.narrow(ctx, client.ObjectKeyFromObject(p), names.SystemNamespace(vc.Name), allowed, gateway); err != nil {
					failures = append(failures, fmt.Errorf("NetworkPolicy %s: %w", p.Name, err))
					continue
				}
			}
			checked[p.UID] = version
		}
		if options.Continue = policies.Continue; options.Continue == "" || options.Limit == 0 {
			break
		}
	}
	if len(failures) > 0 {
		r.narrowed.Delete(vc.UID)
		return errors.Join(failures...)
	}
	r.narrowed.Store(vc.UID, narrowedPolicies{allowance, checked})
	return nil
}

// translated reports whether a syncer has written the policy. The value of the mark does not matter.
func translated(p client.Object) bool {
	_, ok := p.GetAnnotations()[translate.AnnotationUID]
	return ok
}

// narrow returns the resource version that is inside the allowance.
func (r *Reconciler) narrow(ctx context.Context, key client.ObjectKey, system string, allowed []translate.Allowance, gateway *networkingv1.NetworkPolicyPeer) (version string, err error) {
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		live := &networkingv1.NetworkPolicy{}
		if err := r.APIReader.Get(ctx, key, live); err != nil {
			return client.IgnoreNotFound(err)
		}
		version = live.ResourceVersion
		rules, changed := translate.Narrow(live.Spec.Egress, allowed)
		sources, closed := translate.NarrowSources(live.Spec.Ingress, system, gateway)
		if !changed && !closed {
			return nil
		}
		log.FromContext(ctx).Info("Narrowing a NetworkPolicy to what its cluster may open", "policy", live.Name)
		live.Spec.Egress, live.Spec.Ingress = rules, sources
		err := r.Update(ctx, live)
		if err != nil && !apierrors.IsConflict(err) && !apierrors.IsNotFound(err) {
			// The result may not fit. Without rules the policy still closes its Pods.
			live.Spec.Egress = nil
			err = r.Update(ctx, live)
		}
		version = live.ResourceVersion
		return client.IgnoreNotFound(err)
	})
	return version, err
}
