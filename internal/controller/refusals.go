// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strconv"
	"strings"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

// maxRefusedLength is more than MaxRefused lines can have.
const maxRefusedLength = 8 << 10

// refusals copies the refused fields from the checked record of the syncer to the status.
func refusals(vc *v1alpha1.VirtualCluster, state map[string]string) {
	vc.Status.Refused = parseRefused(state[names.StateRefused])
}

// refusedRecord returns the record when all of it has the expected form.
func refusedRecord(v string) string {
	if len(parseRefused(v)) == 0 {
		return ""
	}
	return v
}

// parseRefused reads lines with a kind, a number of objects and a field of that kind. One wrong line makes all of them
// worthless, because the syncer writes no such line.
func parseRefused(v string) []v1alpha1.RefusedField {
	if v == "" || len(v) > maxRefusedLength {
		return nil
	}
	lines := strings.Split(v, "\n")
	if len(lines) > names.MaxRefused {
		return nil
	}
	var out []v1alpha1.RefusedField
	seen := map[[2]string]bool{}
	for _, line := range lines {
		parts := strings.Split(line, " ")
		if len(parts) != 3 {
			return nil
		}
		kind, path := parts[0], parts[2]
		count, err := strconv.ParseInt(parts[1], 10, 32)
		if err != nil || count < 1 || !translate.IsReportedField(kind, path) || seen[[2]string{kind, path}] {
			return nil
		}
		seen[[2]string{kind, path}] = true
		out = append(out, v1alpha1.RefusedField{Kind: kind, Field: path, Count: int32(count)})
	}
	return out
}
