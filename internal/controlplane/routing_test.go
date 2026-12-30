// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controlplane_test

import (
	"bytes"
	"os"
	"testing"

	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/pki"
	"github.com/frans-hub-io/fastcluster/internal/testenv"
)

func TestRouteCRDIsTheOneOfTheModule(t *testing.T) {
	path, err := testenv.GatewayCRD("httproutes")
	if err != nil {
		t.Fatal(err)
	}
	official, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	embedded, err := os.ReadFile("crds/httproutes.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(official, embedded) {
		t.Errorf("crds/httproutes.yaml differs from %s", path)
	}
	if crd, err := controlplane.RouteCRD(); err != nil || crd.GetName() != "httproutes.gateway.networking.k8s.io" {
		t.Errorf("%s: %v", crd.GetName(), err)
	}
}

func TestOnlyRoutedClustersKeepTheRouteKind(t *testing.T) {
	for _, routes := range []bool{true, false} {
		found := false
		for _, file := range controlplane.AdmissionFiles("/x", "192.0.2.1:443", nil, pki.KeyPair{}, routes) {
			found = found || bytes.Contains(file, []byte("route-crd.static.k8s.io"))
		}
		if found != routes {
			t.Errorf("routes %t: policy %t", routes, found)
		}
	}
}
