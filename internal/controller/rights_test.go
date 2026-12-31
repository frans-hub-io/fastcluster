// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/testenv"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

func refused(t *testing.T, name, reason string, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), reason) {
		t.Errorf("%s: want a refusal with %q, got %v", name, reason, err)
	}
}

func TestOperatorStaysInItsNamespaces(t *testing.T) {
	h := newHarness(t)
	h.create(cluster("rights"))
	h.ready("rights")
	ctx := t.Context()

	refused(t, "list Secrets of the host", "forbidden", asOperator.List(ctx, &corev1.SecretList{}))
	refused(t, "read a Secret in kube-system", "forbidden", asOperator.Get(ctx, client.ObjectKey{Namespace: "kube-system", Name: "x"}, &corev1.Secret{}))
	if err := asOperator.Get(ctx, client.ObjectKey{Namespace: names.SystemNamespace("rights"), Name: names.PKISecret}, &corev1.Secret{}); err != nil {
		t.Errorf("own Secret: %v", err)
	}

	bind := func(namespace, role string) error {
		return asOperator.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "extra"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
			Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: operatorNamespace, Name: operatorAccount}},
		})
	}
	refused(t, "bind itself in kube-system", "does not belong to a virtual cluster", bind("kube-system", names.RoleTenantOperator))
	refused(t, "bind cluster-admin", "", bind(names.WorkloadNamespace("rights"), "cluster-admin"))
	refused(t, "create another namespace", "prefix vc-", asOperator.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "other"}}))

	foreign := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "vc-somebody"}}
	if err := api.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	refused(t, "delete a foreign vc- namespace", "does not belong to a virtual cluster", asOperator.Delete(ctx, foreign))
	refused(t, "write into a foreign vc- namespace", "does not belong to a virtual cluster", asOperator.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: foreign.Name, Name: "x"}}))
}

// TestOperatorBindsEachRoleOnlyWhereItIsNeeded: a role of the chart goes to one ServiceAccount, in the namespaces of a
// cluster. Only the role without namespaced resources is bound for the whole host.
func TestOperatorBindsEachRoleOnlyWhereItIsNeeded(t *testing.T) {
	h := newHarness(t)
	h.create(cluster("bind"))
	h.ready("bind")
	h.create(cluster("bind-other"))
	h.ready("bind-other")
	ctx := t.Context()
	const reason = "only to the ServiceAccount and in the namespace that need it"
	workload, system := names.WorkloadNamespace("bind"), names.SystemNamespace("bind")
	account := func(namespace, name string) rbacv1.Subject {
		return rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: namespace, Name: name}
	}
	operator, syncer := account(operatorNamespace, operatorAccount), account(system, names.ComponentSyncer)
	role := func(name string) rbacv1.RoleRef {
		return rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name}
	}
	inNamespace := func(namespace, name string, subjects ...rbacv1.Subject) client.Object {
		return &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "extra"}, RoleRef: role(name), Subjects: subjects}
	}
	onHost := func(binding, name string, subjects ...rbacv1.Subject) client.Object {
		return &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: binding}, RoleRef: role(name), Subjects: subjects}
	}

	for name, obj := range map[string]client.Object{
		"operator in the workload namespace": inNamespace(workload, names.RoleTenantOperator, operator),
		"operator in the system namespace":   inNamespace(system, names.RoleTenantOperator, operator),
		"syncer in the workload namespace":   inNamespace(workload, names.RoleSyncerWorkload, syncer),
		"syncer in the system namespace":     inNamespace(system, names.RoleSyncerSystem, syncer),
		"syncer of the next cluster":         onHost("fastcluster-syncer-next", names.RoleSyncerCluster, account("vc-next-system", names.ComponentSyncer)),
	} {
		if err := asOperator.Create(ctx, obj, client.DryRunAll); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, obj := range map[string]client.Object{
		"operator for the whole host":         onHost("extra", names.RoleTenantOperator, operator),
		"operator under the name of a syncer": onHost("fastcluster-syncer-next", names.RoleTenantOperator, operator),
		"workload role for the whole host":    onHost("fastcluster-syncer-next", names.RoleSyncerWorkload, account("vc-next-system", names.ComponentSyncer)),
		"system role for the whole host":      onHost("fastcluster-syncer-next", names.RoleSyncerSystem, account("vc-next-system", names.ComponentSyncer)),
		"node role for the operator":          onHost("fastcluster-syncer-next", names.RoleSyncerCluster, operator),
		"node role under another name":        onHost("extra", names.RoleSyncerCluster, syncer),
		"node role for another cluster":       onHost("fastcluster-syncer-next", names.RoleSyncerCluster, syncer),
		"node role for a second subject":      onHost("fastcluster-syncer-next", names.RoleSyncerCluster, account("vc-next-system", names.ComponentSyncer), syncer),
		"another account":                     inNamespace(workload, names.RoleTenantOperator, account("default", "default")),
		"another account of the system":       inNamespace(workload, names.RoleSyncerWorkload, account(system, "helper")),
		"a syncer as operator":                inNamespace(workload, names.RoleTenantOperator, syncer),
		"the operator as syncer":              inNamespace(workload, names.RoleSyncerWorkload, operator),
		"the syncer of another cluster":       inNamespace(workload, names.RoleSyncerWorkload, account(names.SystemNamespace("bind-other"), names.ComponentSyncer)),
		"workload role in the system":         inNamespace(system, names.RoleSyncerWorkload, syncer),
		"system role in the workload":         inNamespace(workload, names.RoleSyncerSystem, syncer),
		"node role in a namespace":            inNamespace(workload, names.RoleSyncerCluster, syncer),
		"a user":                              inNamespace(workload, names.RoleTenantOperator, rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: operatorAccount}),
		"a group":                             inNamespace(workload, names.RoleTenantOperator, rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "system:serviceaccounts"}),
	} {
		refused(t, name, reason, asOperator.Create(ctx, obj, client.DryRunAll))
	}
	refused(t, "its role in its own namespace", "manages no", asOperator.Create(ctx, inNamespace(operatorNamespace, names.RoleTenantOperator, operator), client.DryRunAll))

	// The rules hold for changes too, and a binding with an old subject can be put right.
	binding := &rbacv1.RoleBinding{}
	if err := api.Get(ctx, client.ObjectKey{Namespace: workload, Name: "operator"}, binding); err != nil {
		t.Fatal(err)
	}
	wider := binding.DeepCopy()
	wider.Subjects = append(wider.Subjects, account("default", "default"))
	refused(t, "a second subject later", reason, asOperator.Update(ctx, wider, client.DryRunAll))
	binding.Subjects = []rbacv1.Subject{account("earlier", "earlier-operator")}
	if err := api.Update(ctx, binding); err != nil {
		t.Fatal(err)
	}
	h.mustReconcile("bind")
	if err := api.Get(ctx, client.ObjectKeyFromObject(binding), binding); err != nil || len(binding.Subjects) != 1 || binding.Subjects[0] != operator {
		t.Errorf("the binding after a change of the release: %v, %v", binding.Subjects, err)
	}
	node := &rbacv1.ClusterRoleBinding{}
	if err := api.Get(ctx, client.ObjectKey{Name: "fastcluster-syncer-bind"}, node); err != nil {
		t.Fatal(err)
	}
	node.Subjects = nil
	if err := api.Update(ctx, node); err != nil {
		t.Fatal(err)
	}
	h.mustReconcile("bind")
	if err := api.Get(ctx, client.ObjectKeyFromObject(node), node); err != nil || len(node.Subjects) != 1 || node.Subjects[0] != syncer {
		t.Errorf("the binding of the syncer after a repair: %v, %v", node.Subjects, err)
	}
}

// TestOperatorKeepsPodSecurityAndMakesNoTokens: the rules for namespaces, workloads and token Secrets of the operator.
func TestOperatorKeepsPodSecurityAndMakesNoTokens(t *testing.T) {
	h := newHarness(t)
	h.create(cluster("levels"))
	h.ready("levels")
	ctx := t.Context()
	workload, system := names.WorkloadNamespace("levels"), names.SystemNamespace("levels")

	const enforce = "pod-security.kubernetes.io/enforce"
	namespace := func(change func(map[string]string)) *corev1.Namespace {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "vc-levels-next", Labels: map[string]string{names.LabelClusterUID: "x", enforce: "baseline"}}}
		change(ns.Labels)
		return ns
	}
	if err := asOperator.Create(ctx, namespace(func(map[string]string) {}), client.DryRunAll); err != nil {
		t.Errorf("a namespace with a level: %v", err)
	}
	const level = "enforces the level baseline or restricted"
	refused(t, "a namespace without a level", level, asOperator.Create(ctx, namespace(func(l map[string]string) { delete(l, enforce) }), client.DryRunAll))
	refused(t, "a privileged namespace", level, asOperator.Create(ctx, namespace(func(l map[string]string) { l[enforce] = "privileged" }), client.DryRunAll))
	live := &corev1.Namespace{}
	if err := api.Get(ctx, client.ObjectKey{Name: workload}, live); err != nil {
		t.Fatal(err)
	}
	change := func(as client.Client, set map[string]string) error {
		updated := live.DeepCopy()
		for k, v := range set {
			updated.Labels[k] = v
		}
		return as.Patch(ctx, updated, client.MergeFrom(live))
	}
	refused(t, "a level taken away", level, change(asOperator, map[string]string{enforce: "privileged"}))
	// An administrator decided so. The operator can still mark, repair and delete the namespace.
	if err := change(api, map[string]string{enforce: "privileged"}); err != nil {
		t.Fatal(err)
	}
	if err := api.Get(ctx, client.ObjectKey{Name: workload}, live); err != nil {
		t.Fatal(err)
	}
	if err := change(asOperator, map[string]string{"example.com/mark": "x"}); err != nil {
		t.Errorf("a namespace with a level of the administrator: %v", err)
	}
	h.mustReconcile("levels")
	if err := api.Get(ctx, client.ObjectKey{Name: workload}, live); err != nil || live.Labels[enforce] != "baseline" {
		t.Errorf("the level after a reconcile: %q, %v", live.Labels[enforce], err)
	}

	refused(t, "a token Secret", "no ServiceAccount tokens", asOperator.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: system, Name: "token", Annotations: map[string]string{corev1.ServiceAccountNameKey: names.ComponentSyncer}},
		Type:       corev1.SecretTypeServiceAccountToken,
	}, client.DryRunAll))

	// In its own namespace are the Secrets and the ServiceAccount of the console.
	for name, obj := range map[string]client.Object{
		"a ServiceAccount": &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: operatorNamespace, Name: "extra"}},
		"a Service":        &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: operatorNamespace, Name: "extra"}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}}},
		"a Deployment": &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: operatorNamespace, Name: "extra"}, Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"a": "b"}},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"a": "b"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "x"}}}},
		}},
	} {
		refused(t, name+" in its own namespace", "manages no", asOperator.Create(ctx, obj, client.DryRunAll))
	}
	if err := asOperator.Create(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: operatorNamespace, Name: "extra"}}, client.DryRunAll); err != nil {
		t.Errorf("a Lease in its own namespace: %v", err)
	}
}

// TestOperatorLeavesVolumesAndAddressesToTheHost: the rules for Services, claims and workloads in the namespaces of a cluster.
func TestOperatorLeavesVolumesAndAddressesToTheHost(t *testing.T) {
	h := newHarness(t)
	h.create(cluster("volumes"))
	h.ready("volumes")
	ctx := t.Context()
	system := names.SystemNamespace("volumes")
	meta := metav1.ObjectMeta{Namespace: system, Name: "extra"}

	service := func(change func(*corev1.ServiceSpec)) *corev1.Service {
		s := &corev1.Service{ObjectMeta: *meta.DeepCopy(), Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 443}}}}
		change(&s.Spec)
		return s
	}
	claim := func(volume string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: *meta.DeepCopy(), Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, VolumeName: volume,
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
		}}
	}
	labels := map[string]string{"app": "extra"}
	template := func(volumes ...corev1.Volume) corev1.PodTemplateSpec {
		return corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "c", Image: "example.com/x"}}, Volumes: volumes,
		}}
	}
	set := func(claims ...corev1.PersistentVolumeClaim) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{ObjectMeta: *meta.DeepCopy(), Spec: appsv1.StatefulSetSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: template(), VolumeClaimTemplates: claims}}
	}
	ephemeral := corev1.Volume{Name: "v", VolumeSource: corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{Spec: claim("").Spec}}}}
	deployment := func(volumes ...corev1.Volume) *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: *meta.DeepCopy(), Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: template(volumes...)}}
	}

	for name, obj := range map[string]client.Object{
		"a Service": service(func(*corev1.ServiceSpec) {}), "a claim": claim(""), "a StatefulSet": set(),
		"a Deployment": deployment(corev1.Volume{Name: "v", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}),
	} {
		if err := asOperator.Create(ctx, obj, client.DryRunAll); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	const address, volume, own = "only Services of the type ClusterIP", "the host chooses the volume", "no claims of their own"
	withEphemeral := set()
	withEphemeral.Spec.Template = template(ephemeral)
	for _, c := range []struct {
		name, reason string
		obj          client.Object
	}{
		{"an external address", address, service(func(s *corev1.ServiceSpec) { s.ExternalIPs = []string{"203.0.113.10"} })},
		{"a LoadBalancer", address, service(func(s *corev1.ServiceSpec) { s.Type = corev1.ServiceTypeLoadBalancer })},
		{"a NodePort", address, service(func(s *corev1.ServiceSpec) { s.Type = corev1.ServiceTypeNodePort })},
		{"an external name", address, service(func(s *corev1.ServiceSpec) { s.Type, s.ExternalName = corev1.ServiceTypeExternalName, "example.com" })},
		{"a claim for one volume", volume, claim("some-volume")},
		{"a StatefulSet with claims", own, set(*claim("some-volume"))},
		{"a StatefulSet with an ephemeral volume", own, withEphemeral},
		{"a Deployment with an ephemeral volume", own, deployment(ephemeral)},
	} {
		refused(t, c.name, c.reason, asOperator.Create(ctx, c.obj, client.DryRunAll))
	}

	// The same for changes. A claim that the host has bound can still be changed.
	existing := &corev1.Service{}
	if err := api.Get(ctx, client.ObjectKey{Namespace: system, Name: "kube-apiserver"}, existing); err != nil {
		t.Fatal(err)
	}
	existing.Spec.ExternalIPs = []string{"203.0.113.10"}
	refused(t, "an external address later", address, asOperator.Update(ctx, existing, client.DryRunAll))
	state := &corev1.PersistentVolumeClaim{}
	if err := api.Get(ctx, client.ObjectKey{Namespace: system, Name: names.StatePVC}, state); err != nil {
		t.Fatal(err)
	}
	named := state.DeepCopy()
	named.Spec.VolumeName = "some-volume"
	refused(t, "a volume later", volume, asOperator.Update(ctx, named, client.DryRunAll))
	if err := api.Update(ctx, named); err != nil {
		t.Fatal(err)
	}
	named.Labels = map[string]string{"example.com/mark": "x"}
	if err := asOperator.Update(ctx, named, client.DryRunAll); err != nil {
		t.Errorf("a bound claim: %v", err)
	}
	h.mustReconcile("volumes")
}

// TestHostPolicies plays a syncer with a bug: an administrator who sends what the translator would never send.
func TestHostPolicies(t *testing.T) {
	h := newHarness(t)
	h.create(cluster("policy"))
	h.ready("policy")
	namespace := names.WorkloadNamespace("policy")
	good := func() *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "p"},
			Spec: corev1.PodSpec{
				ServiceAccountName: names.WorkloadServiceAccount, AutomountServiceAccountToken: new(false),
				Containers: []corev1.Container{{Name: "c", Image: "x", Resources: corev1.ResourceRequirements{Limits: translate.DefaultLimits}}},
			},
		}
	}
	if err := api.Create(t.Context(), good(), client.DryRunAll); err != nil {
		t.Fatalf("a correct Pod: %v", err)
	}
	volume := func(source corev1.VolumeSource) func(*corev1.Pod) {
		return func(p *corev1.Pod) { p.Spec.Volumes = []corev1.Volume{{Name: "v", VolumeSource: source}} }
	}
	for name, c := range map[string]struct {
		change func(*corev1.Pod)
		reason string
	}{
		"token mount":    {func(p *corev1.Pod) { p.Spec.AutomountServiceAccountToken = nil }, "without its token"},
		"ServiceAccount": {func(p *corev1.Pod) { p.Spec.ServiceAccountName = "default" }, "ServiceAccount workload"},
		"nodeName":       {func(p *corev1.Pod) { p.Spec.NodeName = "n" }, "nodeName"},
		"toleration":     {func(p *corev1.Pod) { p.Spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}} }, "tolerations"},
		"zero limit": {func(p *corev1.Pod) {
			p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("0")}
		}, "minimum cpu usage per Container"},
		"token volume":    {volume(corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "t"}}}}}), "volume type"},
		"nfs volume":      {volume(corev1.VolumeSource{NFS: &corev1.NFSVolumeSource{Server: "x", Path: "/"}}), "volume type"},
		"hostPath volume": {volume(corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/"}}), ""},
	} {
		p := good()
		c.change(p)
		refused(t, name, c.reason, api.Create(t.Context(), p, client.DryRunAll))
	}

	// The policy alone, in a namespace without the LimitRange.
	bare := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "bare", Labels: map[string]string{names.LabelWorkload: "true"}}}
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: bare.Name, Name: names.WorkloadServiceAccount}}
	for _, obj := range []client.Object{bare, account} {
		if err := api.Create(t.Context(), obj); err != nil {
			t.Fatal(err)
		}
	}
	for name, limits := range map[string]corev1.ResourceList{"no limits": nil, "zero limits": {
		corev1.ResourceCPU: resource.MustParse("0"), corev1.ResourceMemory: resource.MustParse("0"), corev1.ResourceEphemeralStorage: resource.MustParse("0"),
	}} {
		p := good()
		p.Namespace = bare.Name
		p.Spec.Containers[0].Resources.Limits = limits
		refused(t, name, "limits above zero", api.Create(t.Context(), p, client.DryRunAll))
	}
	service := func(change func(*corev1.ServiceSpec)) *corev1.Service {
		s := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "s"}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}}}
		change(&s.Spec)
		return s
	}
	if err := api.Create(t.Context(), service(func(*corev1.ServiceSpec) {}), client.DryRunAll); err != nil {
		t.Errorf("a correct Service: %v", err)
	}
	refused(t, "ExternalName Service", "ClusterIP", api.Create(t.Context(), service(func(s *corev1.ServiceSpec) {
		s.Type, s.ExternalName = corev1.ServiceTypeExternalName, "example.com"
	}), client.DryRunAll))
	refused(t, "external address", "ClusterIP", api.Create(t.Context(), service(func(s *corev1.ServiceSpec) { s.ExternalIPs = []string{"192.0.2.1"} }), client.DryRunAll))

	claim := func(change func(*corev1.PersistentVolumeClaimSpec)) *corev1.PersistentVolumeClaim {
		c := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "c"}, Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
		}}
		change(&c.Spec)
		return c
	}
	if err := api.Create(t.Context(), claim(func(*corev1.PersistentVolumeClaimSpec) {}), client.DryRunAll); err != nil {
		t.Errorf("a correct claim: %v", err)
	}
	for name, change := range map[string]func(*corev1.PersistentVolumeClaimSpec){
		"volumeName": func(s *corev1.PersistentVolumeClaimSpec) { s.VolumeName = "pv-of-somebody" },
		"selector": func(s *corev1.PersistentVolumeClaimSpec) {
			s.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"a": "b"}}
		},
		"dataSource": func(s *corev1.PersistentVolumeClaimSpec) {
			s.DataSource = &corev1.TypedLocalObjectReference{Kind: "PersistentVolumeClaim", Name: "other"}
		},
		"volumeAttributesClassName": func(s *corev1.PersistentVolumeClaimSpec) { s.VolumeAttributesClassName = new("gold") },
	} {
		refused(t, name, "denied request", api.Create(t.Context(), claim(change), client.DryRunAll))
	}
	// The host binder sets volumeName later. The syncer never may.
	if err := api.Create(t.Context(), claim(func(*corev1.PersistentVolumeClaimSpec) {})); err != nil {
		t.Fatal(err)
	}
	bind := func(as client.Client, volume string) error {
		live := &corev1.PersistentVolumeClaim{}
		if err := api.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: "c"}, live); err != nil {
			return err
		}
		before := live.DeepCopy()
		live.Spec.VolumeName = volume
		live.Annotations = map[string]string{"test": volume}
		return as.Patch(t.Context(), live, client.MergeFrom(before))
	}
	syncer, err := client.New(testenv.As(hostConfig, names.SystemNamespace("policy"), names.ComponentSyncer), client.Options{Scheme: api.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	refused(t, "volumeName set by the syncer", "volumeName is chosen by the host", bind(syncer, "pv-of-somebody"))
	if err := bind(api, "pv-1"); err != nil {
		t.Errorf("the host binds a claim: %v", err)
	}
	if err := bind(syncer, "pv-1"); err != nil {
		t.Errorf("the syncer changes a bound claim: %v", err)
	}
	refused(t, "token Secret", "token Secrets", api.Create(t.Context(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "s", Annotations: map[string]string{corev1.ServiceAccountNameKey: names.WorkloadServiceAccount}},
		Type:       corev1.SecretTypeServiceAccountToken,
	}, client.DryRunAll))
}
