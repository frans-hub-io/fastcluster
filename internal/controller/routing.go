// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
)

// routing will prepare application addresses and report them. It runs before the syncer is written, which needs the result.
func (r *Reconciler) routing(_ context.Context, _ *v1alpha1.VirtualCluster) error { return nil }
