// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/pki"
)

func (h *harness) withConsole() *harness {
	h.Settings.ConsoleURL = "https://console.example.com"
	return h
}

func (h *harness) withGateway() *harness {
	h.t.Helper()
	gateway, err := controlplane.ParseGateway("gateways/shared/api", "api.example.com", "proxies/app=proxy")
	if err != nil {
		h.t.Fatal(err)
	}
	h.Settings.APIGateway = gateway
	return h
}

func (h *harness) secret(namespace, name string) *corev1.Secret {
	h.t.Helper()
	out := &corev1.Secret{}
	h.get(out, namespace, name)
	return out
}

func (h *harness) forgetKey() {
	h.t.Helper()
	key := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: operatorNamespace, Name: names.CredentialKeySecret}}
	if err := client.IgnoreNotFound(api.Delete(context.Background(), key)); err != nil {
		h.t.Fatal(err)
	}
}

// workloads returns the versions of everything that restarts when it changes.
func (h *harness) workloads(cluster string) map[string]string {
	h.t.Helper()
	ns, out := names.SystemNamespace(cluster), map[string]string{}
	server := &appsv1.StatefulSet{}
	h.get(server, ns, names.ComponentAPIServer)
	out[server.Name] = server.ResourceVersion
	for _, name := range []string{names.ComponentControllerManager, names.ComponentSyncer, names.ComponentDNS} {
		deploy := &appsv1.Deployment{}
		h.get(deploy, ns, name)
		out[name] = deploy.ResourceVersion
	}
	return out
}

func TestCredentialKeyReachesTheClusters(t *testing.T) {
	h := newHarness(t)
	h.forgetKey()
	t.Cleanup(h.forgetKey)
	for _, name := range []string{"cred-a", "cred-b"} {
		h.create(cluster(name))
		h.ready(name)
	}
	server := func(name string) string {
		return string(h.secret(names.SystemNamespace(name), "apiserver").Data["authentication.yaml"])
	}
	published := func(name string) string {
		return string(h.secret(names.SystemNamespace(name), names.ComponentSyncer).Data[controlplane.KeysFile])
	}
	missing := func(what string) {
		t.Helper()
		err := api.Get(t.Context(), client.ObjectKey{Namespace: operatorNamespace, Name: names.CredentialKeySecret}, &corev1.Secret{})
		if !apierrors.IsNotFound(err) || strings.Contains(server("cred-a"), "jwt") || published("cred-a") != "" {
			t.Errorf("%s: a key %v, or a token issuer in\n%s", what, err, server("cred-a"))
		}
	}
	missing("without a console")

	before := h.workloads("cred-a")
	h.withConsole()
	vc := h.mustReconcile("cred-a")
	h.mustReconcile("cred-b")
	if !strings.Contains(server("cred-a"), `audiences: ["fastcluster:`+string(vc.UID)+`"]`) || !strings.Contains(server("cred-a"), `url: "https://console.example.com/credentials"`) {
		t.Errorf("configuration\n%s", server("cred-a"))
	}
	if strings.Contains(server("cred-b"), string(vc.UID)) {
		t.Error("the second cluster accepts the audience of the first")
	}
	key := func() string {
		t.Helper()
		private, err := controlplane.ParseCredentialKey(h.secret(operatorNamespace, names.CredentialKeySecret).Data[controlplane.CredentialKeyFile])
		if err != nil {
			t.Fatal(err)
		}
		id, err := controlplane.KeyID(&private.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := key()
	for _, name := range []string{"cred-a", "cred-b"} {
		if !strings.Contains(published(name), first) {
			t.Errorf("%s publishes %s, the key is %s", name, published(name), first)
		}
	}
	for _, name := range []string{"apiserver", names.ComponentSyncer, names.PKISecret, names.KubeconfigSecret} {
		for file, data := range h.secret(names.SystemNamespace("cred-a"), name).Data {
			if strings.Contains(string(data), "BEGIN PRIVATE KEY") || strings.Contains(string(data), `"d":`) {
				t.Errorf("the signing key is in %s/%s", name, file)
			}
		}
	}

	h.forgetKey()
	h.mustReconcile("cred-a")
	h.mustReconcile("cred-b")
	if second := key(); second == first || !strings.Contains(published("cred-a"), second) || !strings.Contains(published("cred-b"), second) || strings.Contains(published("cred-a"), first) {
		t.Errorf("after a new key %s: %s", second, published("cred-a"))
	}

	if second := key(); !strings.Contains(server("cred-a"), "/credentials/"+second+"/.well-known/") {
		t.Errorf("the configuration does not name the new key %s:\n%s", second, server("cred-a"))
	}

	unchanged := func(when string) {
		t.Helper()
		if after := h.workloads("cred-a"); !reflect.DeepEqual(before, after) {
			t.Errorf("%s restarts a workload: %v, then %v", when, before, after)
		}
	}
	unchanged("a new key")
	trusted, keys := server("cred-a"), published("cred-a")
	for what, data := range map[string]map[string][]byte{"a damaged key": {controlplane.CredentialKeyFile: []byte("x")}, "a Secret without data": nil} {
		damaged := h.secret(operatorNamespace, names.CredentialKeySecret)
		damaged.Data = data
		if err := api.Update(t.Context(), damaged); err != nil {
			t.Fatal(err)
		}
		certificate := func() string {
			return string(h.secret(names.SystemNamespace("cred-a"), names.ComponentSyncer).Data["tls.crt"])
		}
		old := certificate()
		h.now = h.now.Add(70 * 24 * time.Hour)
		h.mustReconcile("cred-a")
		if server("cred-a") != trusted || published("cred-a") != keys {
			t.Errorf("%s changes the trust of a cluster:\n%s", what, server("cred-a"))
		}
		if certificate() == old {
			t.Errorf("%s stops the renewal of certificates", what)
		}
		h.events.Events = make(chan string, 100)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		_ = h.keepCredentialKey(ctx)
		cancel()
		if len(h.events.Events) != 1 || !strings.Contains(<-h.events.Events, "CredentialKeyDamaged") {
			t.Errorf("%s is not reported", what)
		}
		if changed := h.secret(operatorNamespace, names.CredentialKeySecret); changed.ResourceVersion != damaged.ResourceVersion {
			t.Errorf("%s: the operator changed the Secret", what)
		}
	}
	h.create(cluster("cred-new"))
	h.ready("cred-new")
	if strings.Contains(server("cred-new"), "jwt") || published("cred-new") != "" {
		t.Errorf("a new cluster trusts a damaged key:\n%s", server("cred-new"))
	}
	h.forgetKey()
	h.mustReconcile("cred-new")
	if !strings.Contains(server("cred-new"), key()) {
		t.Errorf("a new cluster does not get the new key:\n%s", server("cred-new"))
	}

	h.mustReconcile("cred-a")
	h.forgetKey()
	before = h.workloads("cred-a")
	h.Settings.ConsoleURL = ""
	h.mustReconcile("cred-a")
	missing("after the console is gone")
	unchanged("the end of the console")
}

func TestCredentialKeyIsMadeBeforeTheFirstCluster(t *testing.T) {
	h := newHarness(t).withConsole()
	h.forgetKey()
	t.Cleanup(h.forgetKey)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() { done <- h.keepCredentialKey(ctx) }()
	first := &corev1.Secret{}
	var err error
	for range 100 {
		if err = api.Get(t.Context(), client.ObjectKey{Namespace: operatorNamespace, Name: names.CredentialKeySecret}, first); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	if err := errors.Join(err, <-done); err != nil {
		t.Fatal(err)
	}
	if _, err := h.credentialKey(t.Context()); err != nil {
		t.Fatal(err)
	}
	if second := h.secret(operatorNamespace, names.CredentialKeySecret); second.ResourceVersion != first.ResourceVersion {
		t.Error("an existing key was changed")
	}
}

func TestOperatorHasOneSecretInItsNamespace(t *testing.T) {
	h := newHarness(t)
	h.forgetKey()
	t.Cleanup(h.forgetKey)
	ctx := t.Context()
	other := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: operatorNamespace, Name: "database"}}
	if err := api.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	refused(t, "read another Secret", "forbidden", asOperator.Get(ctx, client.ObjectKeyFromObject(other), &corev1.Secret{}))
	refused(t, "list Secrets", "forbidden", asOperator.List(ctx, &corev1.SecretList{}, client.InNamespace(operatorNamespace)))
	const only = "the only Secret of the operator"
	secret := func(name string, kind corev1.SecretType) *corev1.Secret {
		return &corev1.Secret{Type: kind, ObjectMeta: metav1.ObjectMeta{
			Namespace: operatorNamespace, Name: name, Annotations: map[string]string{corev1.ServiceAccountNameKey: operatorAccount},
		}}
	}
	refused(t, "create another Secret", only, asOperator.Create(ctx, secret("other", corev1.SecretTypeOpaque)))
	generated := secret("", corev1.SecretTypeOpaque)
	generated.GenerateName = names.CredentialKeySecret
	refused(t, "create a Secret with a generated name", only, asOperator.Create(ctx, generated))
	refused(t, "get a token through the Secret", only, asOperator.Create(ctx, secret(names.CredentialKeySecret, corev1.SecretTypeServiceAccountToken)))
	key := secret(names.CredentialKeySecret, corev1.SecretTypeOpaque)
	if err := asOperator.Create(ctx, key); err != nil {
		t.Errorf("the key: %v", err)
	}
	refused(t, "change the key", "forbidden", asOperator.Update(ctx, key))
	refused(t, "delete the key", "forbidden", asOperator.Delete(ctx, key))
}

func TestAPIAddress(t *testing.T) {
	h := newHarness(t).withGateway()
	h.create(cluster("address"))
	h.create(cluster("address-other"))
	h.mustReconcile("address-other")
	vc := h.ready("address")
	ns := names.SystemNamespace("address")
	route := func() (*gatewayv1.TLSRoute, error) {
		out := &gatewayv1.TLSRoute{}
		return out, api.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: names.APIService}, out)
	}
	gatewayMayConnect := func() bool {
		t.Helper()
		policy := &networkingv1.NetworkPolicy{}
		h.get(policy, ns, names.ComponentAPIServer)
		if len(policy.Spec.Ingress) != 1 || len(policy.Spec.Ingress[0].Ports) != 1 || policy.Spec.Ingress[0].Ports[0].Port.IntValue() != 6443 {
			t.Errorf("ingress %+v", policy.Spec.Ingress)
		}
		return slices.ContainsFunc(policy.Spec.Ingress[0].From, func(p networkingv1.NetworkPolicyPeer) bool {
			return p.NamespaceSelector != nil && p.NamespaceSelector.MatchLabels[corev1.LabelMetadataName] == "proxies" &&
				p.PodSelector != nil && reflect.DeepEqual(p.PodSelector.MatchLabels, map[string]string{"app": "proxy"})
		})
	}
	serves := func(name string) bool {
		t.Helper()
		cert, err := pki.ParseCert(h.secret(ns, "apiserver").Data["tls.crt"])
		if err != nil {
			t.Fatal(err)
		}
		return cert.VerifyHostname(name) == nil
	}
	kubeconfig := func() string { return string(h.secret(ns, names.KubeconfigSecret).Data["kubeconfig"]) }

	got, err := route()
	if err != nil {
		t.Fatal(err)
	}
	parent, backend := got.Spec.ParentRefs[0], got.Spec.Rules[0].BackendRefs[0]
	if !slices.Equal(got.Spec.Hostnames, []gatewayv1.Hostname{"address.api.example.com"}) || len(got.Spec.ParentRefs) != 1 ||
		*parent.Namespace != "gateways" || parent.Name != "shared" || *parent.SectionName != "api" ||
		backend.Name != names.APIService || *backend.Port != 443 || backend.Namespace != nil {
		t.Errorf("route %+v", got.Spec)
	}
	if !serves("address.api.example.com") || serves("address-other.api.example.com") || !gatewayMayConnect() {
		t.Error("the certificate or the NetworkPolicy does not fit the address")
	}
	if vc.Status.Endpoint != "https://address.api.example.com" || !strings.Contains(kubeconfig(), vc.Status.Endpoint) {
		t.Errorf("endpoint %s", vc.Status.Endpoint)
	}
	if ca := h.secret(ns, names.PKISecret).Data["serving-ca.crt"]; len(ca) == 0 || string(vc.Status.CertificateAuthority) != string(ca) {
		t.Errorf("certificate authority %s", vc.Status.CertificateAuthority)
	}
	for name, want := range map[string]string{ns: "true", names.WorkloadNamespace("address"): ""} {
		namespace := &corev1.Namespace{}
		h.get(namespace, "", name)
		if got := namespace.Labels[names.LabelSystem]; got != want {
			t.Errorf("namespace %s has the label %q", name, got)
		}
	}

	got.Spec.Hostnames = []gatewayv1.Hostname{"address-other.api.example.com"}
	if err := api.Update(t.Context(), got); err != nil {
		t.Fatal(err)
	}
	h.mustReconcile("address")
	if got, err = route(); err != nil || got.Spec.Hostnames[0] != "address.api.example.com" {
		t.Errorf("a changed route stays: %+v %v", got.Spec, err)
	}

	hostname := func(value string) *v1alpha1.VirtualCluster {
		t.Helper()
		if err := api.Patch(t.Context(), cluster("address"), client.RawPatch(types.MergePatchType, []byte(`{"spec":{"access":{"hostname":`+value+`}}}`))); err != nil {
			t.Fatal(err)
		}
		return h.mustReconcile("address")
	}
	vc = hostname(`"own.example.net"`)
	if _, err := route(); !apierrors.IsNotFound(err) || gatewayMayConnect() || serves("address.api.example.com") || !serves("own.example.net") || vc.Status.Endpoint != "https://own.example.net" {
		t.Errorf("an address of the administrator does not replace the one on the Gateway: %v %s", err, vc.Status.Endpoint)
	}
	hostname("null")
	if _, err := route(); err != nil || !gatewayMayConnect() {
		t.Errorf("the address on the Gateway does not come back: %v", err)
	}
	h.Settings.APIGateway = controlplane.Gateway{}
	vc = h.mustReconcile("address")
	if _, err := route(); !apierrors.IsNotFound(err) || gatewayMayConnect() || serves("address.api.example.com") || vc.Status.Endpoint != "https://"+names.APIHost("address") {
		t.Errorf("the cluster is still published without the Gateway: %v %s", err, vc.Status.Endpoint)
	}

	foreign := &gatewayv1.TLSRoute{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: names.APIService}, Spec: got.Spec}
	if err := api.Create(t.Context(), foreign); err != nil {
		t.Fatal(err)
	}
	h.mustReconcile("address")
	if _, err := route(); err != nil {
		t.Errorf("the operator removed a route of somebody else: %v", err)
	}
	h.withGateway()
	refused(t, "take over a route of somebody else", "belongs to another owner", h.reconcile("address"))
}

func TestRetainedNamespaceHasNoRoute(t *testing.T) {
	h := newHarness(t).withGateway()
	vc := cluster("address-kept")
	vc.Spec.DeletionPolicy.PersistentVolumeClaims = v1alpha1.Retain
	h.create(vc)
	h.ready("address-kept")
	if err := api.Delete(t.Context(), vc); err != nil {
		t.Fatal(err)
	}
	_ = h.reconcile("address-kept")
	err := api.Get(t.Context(), client.ObjectKey{Namespace: names.SystemNamespace("address-kept"), Name: names.APIService}, &gatewayv1.TLSRoute{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("the route survived: %v", err)
	}
}

func TestChartWithAndWithoutConsole(t *testing.T) {
	render := func(args ...string) (string, error) {
		out, err := exec.CommandContext(t.Context(), "helm", append([]string{"template", "fastcluster", filepath.Join("..", "..", "charts", "fastcluster"),
			"--namespace", operatorNamespace, "--kube-version", "1.37.0"}, args...)...).CombinedOutput()
		return string(out), err
	}
	console := func(url string) []string {
		return []string{
			"--set", "console.enabled=true,console.database.existingSecret=x,console.oidc.issuer=x,console.oidc.clientId=x,console.oidc.existingSecret=x",
			"--set-json", `console.access=[{"subject":"x","role":"x","global":true}]`, "--set", "console.publicUrl=" + url,
		}
	}
	const right = `resourceNames: ["` + names.CredentialKeySecret + `"]`
	if out, err := render(); err != nil || strings.Contains(out, right) || strings.Contains(out, "--console-url") {
		t.Errorf("without a console the operator gets a right on the key: %v", err)
	}
	if out, err := render(console("https://console.example.com")...); err != nil || !strings.Contains(out, right) || !strings.Contains(out, "--console-url=https://console.example.com") {
		t.Errorf("with a console: %v", err)
	}
	if out, err := render(console("http://localhost:8080")...); err == nil || !strings.Contains(out, "console.publicUrl must start with https://") {
		t.Errorf("an http console: %v %.300s", err, out)
	}
}
