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
	return cidrs, problems, r.narrowPolicies(ctx, vc, egress)
}

// narrowedPolicies are the resource versions of the policies that are inside an allowance.
type narrowedPolicies struct {
	allowance string
	versions  map[types.UID]string
}

// narrowPolicies cuts the policies that the syncer has written down to the allowance. The admission policy stops only new
// writes, and the syncer may be away, paused or old.
func (r *Reconciler) narrowPolicies(ctx context.Context, vc *v1alpha1.VirtualCluster, allowed []translate.Allowance) error {
	allowance, err := hashJSON(allowed)
	if err != nil {
		return err
	}
	last, _ := r.narrowed.Load(vc.UID)
	known, _ := last.(narrowedPolicies)
	// The cache can lack a policy that was written just before the allowance changed.
	var reader client.Reader = r.Client
	if known.allowance != allowance {
		reader, known = r.APIReader, narrowedPolicies{}
	}
	policies := &networkingv1.NetworkPolicyList{}
	// They can be large, and nothing here changes the ones in the cache.
	if err := reader.List(ctx, policies, client.InNamespace(names.WorkloadNamespace(vc.Name)),
		client.MatchingLabels{names.LabelClusterUID: string(vc.UID)}, client.UnsafeDisableDeepCopy); err != nil {
		return err
	}
	checked := map[types.UID]string{}
	var failures []error
	for i := range policies.Items {
		p := &policies.Items[i]
		if p.Annotations[translate.AnnotationUID] == "" {
			continue
		}
		if known.versions[p.UID] != p.ResourceVersion {
			if err := r.narrow(ctx, p, allowed); err != nil {
				failures = append(failures, fmt.Errorf("NetworkPolicy %s: %w", p.Name, err))
				continue
			}
		}
		checked[p.UID] = p.ResourceVersion
	}
	if len(failures) > 0 {
		r.narrowed.Delete(vc.UID)
		return errors.Join(failures...)
	}
	r.narrowed.Store(vc.UID, narrowedPolicies{allowance, checked})
	return nil
}

func (r *Reconciler) narrow(ctx context.Context, live *networkingv1.NetworkPolicy, allowed []translate.Allowance) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		rules, changed := translate.Narrow(live.Spec.Egress, allowed)
		if !changed {
			return nil
		}
		log.FromContext(ctx).Info("Narrowing a NetworkPolicy to the allowance of its cluster", "policy", live.Name)
		updated := live.DeepCopy()
		updated.Spec.Egress = (&networkingv1.NetworkPolicySpec{Egress: rules}).DeepCopy().Egress
		err := r.Update(ctx, updated)
		if err != nil && !apierrors.IsConflict(err) && !apierrors.IsNotFound(err) {
			// The result may not fit. Without rules the policy still closes its Pods.
			updated = live.DeepCopy()
			updated.Spec.Egress = nil
			err = r.Update(ctx, updated)
		}
		if apierrors.IsConflict(err) {
			fresh := &networkingv1.NetworkPolicy{}
			if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(live), fresh); err != nil {
				return client.IgnoreNotFound(err)
			}
			live = fresh
		}
		return client.IgnoreNotFound(err)
	})
}
