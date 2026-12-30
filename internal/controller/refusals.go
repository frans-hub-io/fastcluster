// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import "github.com/frans-hub-io/fastcluster/api/v1alpha1"

// refusals will copy the refused fields from the checked record of the syncer to the status.
func refusals(_ *v1alpha1.VirtualCluster, _ map[string]string) {}
