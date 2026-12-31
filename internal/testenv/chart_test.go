// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package testenv

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func consoleTemplate(t *testing.T, set ...string) string {
	t.Helper()
	out, err := renderConsole(t, set...)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	return out
}

func renderConsole(t *testing.T, set ...string) (string, error) {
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
	return string(out), err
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

// TestBothPartsMeasureLifetimesAlike: otherwise the console would tell another end than the one that comes.
func TestBothPartsMeasureLifetimesAlike(t *testing.T) {
	render := func(set string) string {
		out, _ := exec.CommandContext(t.Context(), "helm", "template", "fastcluster", "../../charts/fastcluster", "--kube-version", "1.37.0",
			"--set", "console.enabled=true,console.publicUrl=https://console.example.com,console.database.existingSecret=database,console.oidc.existingSecret=oidc,console.oidc.issuer=https://idp.example.com,console.oidc.clientId=console",
			"--set", "console.access[0].subject=group:developers,console.access[0].role=developer,console.access[0].global=true", "--set", set).CombinedOutput()
		return string(out)
	}
	if out := render("testing.lifetimeHourMinutes=2,testing.deletesClustersEarly=true"); !strings.Contains(out, "- --lifetime-hour=2m\n") || !strings.Contains(out, "lifetimeHourMinutes: 2\n") {
		t.Error("the operator and the console do not have the same hour")
	}
	if out := render("testing.lifetimeHourMinutes=60"); strings.Contains(out, "--lifetime-hour") || !strings.Contains(out, "lifetimeHourMinutes: 60\n") {
		t.Error("an hour is not an hour without a rehearsal")
	}
	for _, minutes := range []string{"1", "59"} {
		for _, second := range []string{"", ",testing.deletesClustersEarly=false"} {
			if out := render("testing.lifetimeHourMinutes=" + minutes + second); !strings.Contains(out, "set testing.deletesClustersEarly: true as well") || strings.Contains(out, "kind: Deployment") {
				t.Errorf("clusters end early without the second value: %s minutes%s", minutes, second)
			}
		}
	}
	for _, minutes := range []string{"0", "61", "null"} {
		if out := render("testing.deletesClustersEarly=true,testing.lifetimeHourMinutes=" + minutes); !strings.Contains(out, "lifetimeHourMinutes") || strings.Contains(out, "kind: Deployment") {
			t.Errorf("%s minutes are accepted", minutes)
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

func TestConsoleKnowsWhoHelps(t *testing.T) {
	const want = "support:\n      text: \"Platform team\"\n      url: \"https://help.example.com\""
	if strings.Contains(consoleTemplate(t), "support:\n") {
		t.Error("the configuration names helpers although the values name none")
	}
	if out := consoleTemplate(t, "console.support.text=Platform team", "console.support.url=https://help.example.com"); !strings.Contains(out, want) {
		t.Errorf("the configuration has no %q", want)
	}
	for _, set := range []string{"url=http://help.example.com", "url=https://a:b@help.example.com", "text=Platform\tteam"} {
		if _, err := renderConsole(t, "console.support."+set); err == nil {
			t.Errorf("%q is accepted", set)
		}
	}
}

func TestChartRefusesAProfileThatTheInstallationCannotServe(t *testing.T) {
	const gateway = "appGateway.listener=gateways/shared/apps,appGateway.domain=apps.example.com,appGateway.pods=gateways/app=proxy"
	const profile = "console.profiles[0].name=p,console.profiles[0].maxAge=1d,console.profiles[0].egress.internet=true,console.profiles[0].budget.cpu=1,console.profiles[0].budget.memory=1Gi,console.profiles[0].budget.pods=1,console.profiles[0].budget.storage=1Gi,console.profiles[0].storageClasses[0].name=standard"
	const shared, allow = "console.profiles[0].routing.gateway=Shared", "console.profiles[0].egress.allow[0].cidr=198.51.100.0/24"
	for _, c := range []struct {
		reason string // Empty means accepted.
		set    []string
	}{
		{"which needs appGateway", []string{shared}},
		{"", []string{shared, gateway}},
		{"which needs hostCIDRs", []string{allow}},
		{"", []string{allow, "hostCIDRs[0]=203.0.113.0/24"}},
		{"which needs hostCIDRs", []string{shared, gateway, allow}},
	} {
		out, err := renderConsole(t, append([]string{profile}, c.set...)...)
		if (err == nil) != (c.reason == "") || !strings.Contains(out, c.reason) {
			t.Errorf("%v: %v\n%.300s", c.set, err, out)
		}
	}
}

// TestChartTakesTheValuesOfTheInstallationGuide keeps the guide true.
func TestChartTakesTheValuesOfTheInstallationGuide(t *testing.T) {
	guide, err := os.ReadFile("../../docs/install.md")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, found := strings.Cut(string(guide), "## 5. Values\n\n```yaml\n")
	values, _, end := strings.Cut(rest, "\n```\n")
	if !found || !end {
		t.Fatal("the guide has no values")
	}
	file := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(file, []byte(values), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.CommandContext(t.Context(), "helm", "template", "fastcluster", "../../charts/fastcluster", "--kube-version", "1.36.0", "-n", "fastcluster", "-f", file).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%.1000s", err, out)
	}
}

// TestNotesOfTheChart renders what helm prints after an installation. Helm itself shows that text only with a cluster, so the
// test puts it into a manifest of a copy of the chart.
func TestNotesOfTheChart(t *testing.T) {
	chart := t.TempDir()
	if err := os.CopyFS(chart, os.DirFS("../../charts/fastcluster")); err != nil {
		t.Fatal(err)
	}
	text, err := os.ReadFile(filepath.Join(chart, "templates", "NOTES.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"_notes.tpl": `{{ define "notes" }}` + string(text) + `{{ end }}`,
		"notes.yaml": `notes: {{ include "notes" . | quote }}`,
	} {
		if err := os.WriteFile(filepath.Join(chart, "templates", name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	notes := func(sets ...string) string {
		out, err := exec.CommandContext(t.Context(), "helm", append([]string{"template", "fastcluster", chart, "--kube-version", "1.37.0", "--show-only", "templates/notes.yaml"}, sets...)...).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "runs in the namespace") {
			t.Fatalf("%v\n%.500s", err, out)
		}
		return string(out)
	}
	if text := notes("--set", "testing.lifetimeHourMinutes=2,testing.deletesClustersEarly=true", "--set-json", `hostCIDRs=["198.51.100.0/24"]`); !strings.Contains(text, "REHEARSAL: an hour of every lifetime lasts 2 min.") || strings.Contains(text, "hostCIDRs") {
		t.Errorf("a rehearsal:\n%s", text)
	}
	if text := notes(); strings.Contains(text, "REHEARSAL") || !strings.Contains(text, "hostCIDRs is empty") {
		t.Errorf("without values:\n%s", text)
	}
}
