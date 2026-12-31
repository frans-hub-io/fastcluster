// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package testenv

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func consoleTemplate(t *testing.T, set ...string) string {
	t.Helper()
	// go test caches a result by the files that the test itself opens, not by those of helm.
	for _, name := range []string{"values.yaml", "values.schema.json", "templates/console.yaml", "templates/_helpers.tpl"} {
		if _, err := os.ReadFile("../../charts/fastcluster/" + name); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{
		"template", "fastcluster", "../../charts/fastcluster", "--kube-version", "1.37.0", "--show-only", "templates/console.yaml",
		"--set", "console.enabled=true", "--set", "console.publicUrl=https://console.example.com",
		"--set", "console.database.existingSecret=database",
		"--set", "console.oidc.issuer=https://idp.example.com", "--set", "console.oidc.clientId=console",
		"--set", "console.oidc.existingSecret=oidc",
		"--set", "console.access[0].subject=group:developers", "--set", "console.access[0].role=developer", "--set", "console.access[0].global=true",
	}
	for _, s := range set {
		args = append(args, "--set", s)
	}
	out, err := exec.CommandContext(t.Context(), "helm", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	return string(out)
}

func TestConsoleTrustsAPrivateCAOfTheIdentityProvider(t *testing.T) {
	const variable = "FASTCLUSTER_CONSOLE_OIDC_CA_FILE"
	if strings.Contains(consoleTemplate(t), variable) {
		t.Error("a CA file is configured although the values name none")
	}
	if want := variable + "\n              value: /etc/fastcluster-console/oidc/ca.crt"; !strings.Contains(consoleTemplate(t, "console.oidc.caKey=ca.crt"), want) {
		t.Errorf("the Deployment has no %q", want)
	}
}

func TestConsoleHasTheKeyAndTheLeaseButNoRightOnSecrets(t *testing.T) {
	out := consoleTemplate(t)
	for _, want := range []string{
		"kind: Lease\nmetadata:\n  name: fastcluster-console\n",
		"secretName: fastcluster-credential-key",
		"mountPath: /etc/fastcluster-console/credential-key\n              readOnly: true",
		"keyFile: /etc/fastcluster-console/credential-key/key.pem",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the chart has no %q", want)
		}
	}
	if strings.Contains(out, "optional: true") {
		t.Error("a replica may start without the key and refuse credentials until the kubelet brings it")
	}
	if strings.Contains(out, `"secrets"`) {
		t.Error("a role of the console names Secrets")
	}
}

func TestChartRefusesNestedDomains(t *testing.T) {
	if _, err := os.ReadFile("../../charts/fastcluster/templates/deployment.yaml"); err != nil {
		t.Fatal(err)
	}
	for domain, allowed := range map[string]bool{"apps.example.com": true, "api.example.com": false, "example.com": false, "x.api.example.com": false} {
		out, err := exec.CommandContext(t.Context(), "helm", "template", "fastcluster", "../../charts/fastcluster", "--kube-version", "1.37.0", "--show-only", "templates/deployment.yaml",
			"--set", "apiGateway.listener=gateways/shared/api,apiGateway.domain=api.example.com,apiGateway.pods=gateways/app=proxy",
			"--set", "appGateway.listener=gateways/shared/apps,appGateway.pods=gateways/app=proxy,appGateway.domain="+domain).CombinedOutput()
		if (err == nil) != allowed || !allowed && !strings.Contains(string(out), "must be separate") {
			t.Errorf("%s: %v\n%.300s", domain, err, out)
		}
	}
}

func TestChartRefusesAConsoleInsideADomainOfClusters(t *testing.T) {
	if _, err := os.ReadFile("../../charts/fastcluster/templates/deployment.yaml"); err != nil {
		t.Fatal(err)
	}
	for host, allowed := range map[string]bool{
		"console.example.com": true, "myapps.example.com": true, "console.example.com:8443": true,
		"apps.example.com": false, "console.apps.example.com": false, "Console.Apps.example.com:8443": false, "console.apps.example.com.": false,
		"api.example.com": false, "console.api.example.com": false, "a.b.api.example.com": false,
	} {
		out, err := exec.CommandContext(t.Context(), "helm", "template", "fastcluster", "../../charts/fastcluster", "--kube-version", "1.37.0", "--show-only", "templates/deployment.yaml",
			"--set", "apiGateway.listener=gateways/shared/api,apiGateway.domain=api.example.com,apiGateway.pods=gateways/app=proxy",
			"--set", "appGateway.listener=gateways/shared/apps,appGateway.domain=apps.example.com,appGateway.pods=gateways/app=proxy",
			"--set", "console.enabled=true,console.database.existingSecret=database,console.oidc.existingSecret=oidc,console.oidc.issuer=https://idp.example.com,console.oidc.clientId=console",
			"--set", "console.access[0].subject=group:developers,console.access[0].role=developer,console.access[0].global=true",
			"--set", "console.publicUrl=https://"+host).CombinedOutput()
		if (err == nil) != allowed || !allowed && !strings.Contains(string(out), "console.publicUrl must be separate") {
			t.Errorf("%s: %v\n%.300s", host, err, out)
		}
	}
}

func TestConsoleKnowsTheDomainOfApplications(t *testing.T) {
	const want = "applications:\n      domain: \"apps.example.com\""
	if strings.Contains(consoleTemplate(t), "applications:\n") {
		t.Error("a domain is configured although the values name none")
	}
	if out := consoleTemplate(t, "appGateway.listener=gateways/shared/apps", "appGateway.domain=apps.example.com", "appGateway.pods=gateways/app=proxy"); !strings.Contains(out, want) {
		t.Errorf("the configuration has no %q", want)
	}
}
