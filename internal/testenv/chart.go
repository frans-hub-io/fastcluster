// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

// Package testenv prepares API servers for tests.
package testenv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// OperatorNamespace and OperatorAccount are where InstallChart puts the operator.
	OperatorNamespace = "fastcluster"
	OperatorAccount   = "fastcluster-operator"
)

// InstallChart applies the permissions and admission policies of the chart.
func InstallChart(ctx context.Context, api client.Client, root string) error {
	if err := api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: OperatorNamespace}}); err != nil {
		return err
	}
	out, err := exec.CommandContext(ctx, "helm", "template", "fastcluster", filepath.Join(root, "charts", "fastcluster"),
		"--namespace", OperatorNamespace, "--kube-version", "1.37.0",
		"--show-only", "templates/rbac.yaml", "--show-only", "templates/policies.yaml").Output()
	if err != nil {
		return fmt.Errorf("helm template: %w", err)
	}
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	for {
		obj := &unstructured.Unstructured{}
		if err := decoder.Decode(&obj.Object); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		if len(obj.Object) == 0 {
			continue
		}
		if err := api.Create(ctx, obj); err != nil {
			return fmt.Errorf("%s %s: %w", obj.GetKind(), obj.GetName(), err)
		}
	}
}

// As returns a configuration that acts as a ServiceAccount.
func As(config *rest.Config, namespace, name string) *rest.Config {
	config = rest.CopyConfig(config)
	config.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:" + namespace + ":" + name,
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:" + namespace, "system:authenticated"},
	}
	return config
}
