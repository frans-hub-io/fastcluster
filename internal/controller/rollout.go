// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
)

// rollout writes the four workloads of a control plane. Nothing else writes them, so a limit on updates belongs here.
func (r *Reconciler) rollout(ctx context.Context, _ *v1alpha1.VirtualCluster, workloads []client.Object) error {
	for _, obj := range workloads {
		if err := r.apply(ctx, obj); err != nil {
			return err
		}
	}
	return nil
}
