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
	"slices"
	"strings"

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

// InstallChart applies the permissions and admission policies of the chart, with a console.
func InstallChart(ctx context.Context, api client.Client, root string) error {
	if err := api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: OperatorNamespace}}); err != nil {
		return err
	}
	out, err := exec.CommandContext(ctx, "helm", "template", "fastcluster", filepath.Join(root, "charts", "fastcluster"),
		"--namespace", OperatorNamespace, "--kube-version", "1.37.0",
		"--set", "console.enabled=true,console.publicUrl=https://console.example.com,console.database.existingSecret=x",
		"--set", "console.oidc.issuer=x,console.oidc.clientId=x,console.oidc.existingSecret=x", "--set-json", `console.access=[{"subject":"x","role":"x","global":true}]`,
		"--show-only", "templates/rbac.yaml", "--show-only", "templates/policies.yaml").Output()
	if err != nil {
		return fmt.Errorf("helm template: %w", err)
	}
	return create(ctx, api, out, nil)
}

// InstallConsole applies what limits the console on the host: its roles and its admission policy. It can run again.
func InstallConsole(ctx context.Context, api client.Client, root string) error {
	out, err := exec.CommandContext(ctx, "helm", "template", "fastcluster", filepath.Join(root, "charts", "fastcluster"),
		"--namespace", OperatorNamespace, "--kube-version", "1.37.0", "--show-only", "templates/console.yaml",
		"--set", "console.enabled=true,console.publicUrl=https://console.example.com,console.database.existingSecret=database",
		"--set", "console.oidc.issuer=https://idp.example.com,console.oidc.clientId=console,console.oidc.existingSecret=oidc",
		"--set", "console.access[0].subject=group:dev,console.access[0].role=developer,console.access[0].global=true").Output()
	if err != nil {
		return fmt.Errorf("helm template: %w", err)
	}
	return create(ctx, api, out, []string{
		"ClusterRole", "ClusterRoleBinding", "Role", "RoleBinding", "ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding",
	})
}

// create applies the objects of a manifest. Without kinds it applies all of them.
func create(ctx context.Context, api client.Client, manifest []byte, kinds []string) error {
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifest), 4096)
	for {
		obj := &unstructured.Unstructured{}
		if err := decoder.Decode(&obj.Object); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		if len(obj.Object) == 0 || kinds != nil && !slices.Contains(kinds, obj.GetKind()) {
			continue
		}
		if err := api.Create(ctx, obj); client.IgnoreAlreadyExists(err) != nil {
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

// GatewayCRD returns the path of a CRD of the Gateway API, in the version of the Go module.
func GatewayCRD(resource string) (string, error) {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "sigs.k8s.io/gateway-api").Output()
	if err != nil {
		return "", fmt.Errorf("go list: %w", err)
	}
	return filepath.Join(strings.TrimSpace(string(out)), "config", "crd", "standard", "gateway.networking.k8s.io_"+resource+".yaml"), nil
}
