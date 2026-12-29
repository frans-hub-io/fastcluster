// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strings"
	"testing"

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
