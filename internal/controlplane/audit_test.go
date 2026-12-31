// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/frans-hub-io/fastcluster/api/v1beta1"
	"github.com/frans-hub-io/fastcluster/internal/pki"
)

// TestAPIServerWritesAuditEvents: the events go to standard output, by the policy that the operator writes.
func TestAPIServerWritesAuditEvents(t *testing.T) {
	vc := &v1beta1.VirtualCluster{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "x"}}
	spec := APIServer(vc, Images{}, []string{"198.51.100.0/24"}, "hash").Spec.Template.Spec
	command := spec.Containers[0].Command
	if !slices.Contains(command, "--audit-log-path=-") {
		t.Error("no audit events on standard output")
	}
	i := slices.IndexFunc(command, func(s string) bool { return strings.HasPrefix(s, "--audit-policy-file=") })
	if i < 0 {
		t.Fatal("no audit policy")
	}
	path := strings.TrimPrefix(command[i], "--audit-policy-file="+staticDir+"/")
	volume := spec.Volumes[slices.IndexFunc(spec.Volumes, func(v corev1.Volume) bool { return v.Name == "static" })]
	item := slices.IndexFunc(volume.Secret.Items, func(k corev1.KeyToPath) bool { return k.Path == path })
	if item < 0 {
		t.Fatalf("%s is not mounted: %+v", path, volume.Secret.Items)
	}
	policy := string(AdmissionFiles(staticDir, "192.0.2.1:443", nil, pki.KeyPair{}, false)[volume.Secret.Items[item].Key])
	if !strings.HasSuffix(policy, "- level: Metadata\n") || strings.Contains(policy, "level: Request") {
		t.Errorf("the policy records content, or not everything else:\n%s", policy)
	}
}
