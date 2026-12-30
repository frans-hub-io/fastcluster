// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

// Package controller reconciles VirtualCluster objects.
package controller

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/frans-hub-io/fastcluster/api/v1alpha1"
	"github.com/frans-hub-io/fastcluster/internal/controlplane"
	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
	"github.com/frans-hub-io/fastcluster/internal/virtualapi"
)

const (
	// The state record of the syncer is read this often. Watching it would need a cluster-wide right.
	resyncPeriod  = 2 * time.Minute
	retryPeriod   = 5 * time.Second
	expiryWarning = 7 * 24 * time.Hour

	maxVirtualAnswer = 4 << 20

	adminBinding  = "fastcluster:admins"
	syncerBinding = "fastcluster:syncer"
	dnsRole       = "fastcluster:dns"
)

// Reconciler brings the host in line with VirtualCluster objects.
type Reconciler struct {
	client.Client
	// APIReader bypasses the cache where stale data could cause damage.
	APIReader client.Reader
	Images    controlplane.Images
	// Namespace and ServiceAccount identify the operator.
	Namespace, ServiceAccount string
	// HostAPIPorts are the ports of the host API server that syncers may reach.
	HostAPIPorts []int
	// VirtualClient connects to a virtual API server as administrator.
	VirtualClient func(vc *v1alpha1.VirtualCluster, pki map[string][]byte) (kubernetes.Interface, error)
	// ConsoleServiceAccount in Namespace may read the developer kubeconfigs. Empty means no console.
	ConsoleServiceAccount string
	Events                events.EventRecorder
	Now                   func() time.Time
	Concurrency           int
}

// CacheOptions limits the cache to objects that belong to virtual clusters.
func CacheOptions() (cache.Options, error) {
	owned, err := labels.NewRequirement(names.LabelClusterUID, selection.Exists, nil)
	if err != nil {
		return cache.Options{}, err
	}
	selector := cache.ByObject{Label: labels.NewSelector().Add(*owned)}
	byObject := map[client.Object]cache.ByObject{}
	for _, obj := range children() {
		byObject[obj] = selector
	}
	return cache.Options{ByObject: byObject}, nil
}

func children() []client.Object {
	return []client.Object{
		&corev1.Namespace{}, &corev1.Service{}, &corev1.ServiceAccount{},
		&corev1.PersistentVolumeClaim{}, &corev1.ResourceQuota{}, &corev1.LimitRange{},
		&networkingv1.NetworkPolicy{}, &appsv1.StatefulSet{}, &appsv1.Deployment{},
		&rbacv1.RoleBinding{}, &rbacv1.ClusterRoleBinding{},
	}
}

// SetupWithManager registers the controller.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	toCluster := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
		name := obj.GetLabels()[names.LabelCluster]
		if name == "" {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: name}}}
	})
	b := ctrl.NewControllerManagedBy(mgr).
		Named("virtualcluster").
		For(&v1alpha1.VirtualCluster{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WithOptions(controller.Options{MaxConcurrentReconciles: r.Concurrency})
	for _, obj := range children() {
		b = b.Watches(obj, toCluster)
	}
	return b.Complete(r)
}

// blockedError stops the reconcile until an administrator acts.
type blockedError struct{ reason, message string }

func (e *blockedError) Error() string { return e.message }

// Reconcile implements reconcile.Reconciler.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	vc := &v1alpha1.VirtualCluster{}
	if err := r.Get(ctx, req.NamespacedName, vc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	before := vc.DeepCopy()
	if !vc.DeletionTimestamp.IsZero() {
		return r.delete(ctx, before, vc)
	}

	now := r.Now()
	expiresAt, err := expiry(vc)
	if err != nil {
		return ctrl.Result{}, reconcile.TerminalError(err)
	}
	if expiresAt != nil && !now.Before(expiresAt.Time) {
		log.FromContext(ctx).Info("Deleting an expired virtual cluster", "expiresAt", expiresAt)
		r.Events.Eventf(vc, nil, corev1.EventTypeNormal, "Expired", "Delete", "the time to live is over")
		err := r.Delete(ctx, vc, client.Preconditions{UID: &vc.UID})
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if controllerutil.AddFinalizer(vc, names.Finalizer) {
		if err := r.Patch(ctx, vc, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, err
		}
		before = vc.DeepCopy()
	}

	vc.Status.ExpiresAt = expiresAt
	setExpiring(vc, now)
	next, syncErr := r.sync(ctx, vc, now)
	result := ctrl.Result{RequeueAfter: next}

	var blocked *blockedError
	if errors.As(syncErr, &blocked) {
		vc.Status.Phase = v1alpha1.PhaseBlocked
		setCondition(vc, v1alpha1.ConditionNamespaceRetained, true, blocked.reason, blocked.message)
		setCondition(vc, v1alpha1.ConditionReady, false, blocked.reason, blocked.message)
		result, syncErr = ctrl.Result{RequeueAfter: time.Minute}, nil
	} else if syncErr != nil {
		setCondition(vc, v1alpha1.ConditionReady, false, "ReconcileFailed", syncErr.Error())
	}
	r.announce(before, vc)
	vc.Status.ObservedGeneration = vc.Generation
	if expiresAt != nil {
		result.RequeueAfter = min(result.RequeueAfter, expiresAt.Sub(now))
	}
	if syncErr != nil {
		result = ctrl.Result{}
	}
	return result, errors.Join(syncErr, r.writeStatus(ctx, before, vc))
}

// sync creates and corrects everything on the host. It returns when to look again.
func (r *Reconciler) sync(ctx context.Context, vc *v1alpha1.VirtualCluster, now time.Time) (time.Duration, error) {
	for _, ns := range controlplane.Namespaces(vc) {
		if err := r.applyNamespace(ctx, vc, ns); err != nil {
			return 0, err
		}
	}
	meta.RemoveStatusCondition(&vc.Status.Conditions, v1alpha1.ConditionNamespaceRetained)

	if err := r.bindOperator(ctx, vc, names.WorkloadNamespace(vc.Name), names.SystemNamespace(vc.Name)); err != nil {
		return 0, err
	}

	// Isolation comes before anything that can run.
	for _, policy := range controlplane.NetworkPolicies(vc, r.Namespace, r.HostAPIPorts, translate.DefaultEgress()) {
		if err := r.apply(ctx, policy); err != nil {
			return 0, err
		}
	}
	if r.ConsoleServiceAccount != "" {
		subject := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: r.Namespace, Name: r.ConsoleServiceAccount}
		if err := r.apply(ctx, controlplane.ConsoleBinding(vc, subject)); err != nil {
			return 0, err
		}
	}
	for _, obj := range []client.Object{controlplane.Quota(vc), controlplane.Limits(vc), controlplane.WorkloadServiceAccount(vc)} {
		if err := r.apply(ctx, obj); err != nil {
			return 0, err
		}
	}
	if err := r.readQuota(ctx, vc); err != nil {
		return 0, err
	}

	cidrs, err := r.serviceCIDRs(ctx)
	if err != nil {
		return 0, err
	}
	addresses, err := r.applyServices(ctx, vc)
	if err != nil {
		return 0, err
	}
	certs, err := r.syncSecrets(ctx, vc, cidrs, addresses, now)
	if err != nil {
		return 0, err
	}
	vc.Status.Endpoint = controlplane.Endpoint(vc)
	vc.Status.KubeconfigSecret = &corev1.SecretReference{Namespace: names.SystemNamespace(vc.Name), Name: names.KubeconfigSecret}

	statefulSet := controlplane.APIServer(vc, r.Images, cidrs, certs.apiServerHash)
	deployment := controlplane.ControllerManager(vc, r.Images, certs.controllerManagerHash)
	for _, obj := range []client.Object{
		controlplane.StateVolume(vc), statefulSet, deployment, controlplane.DNS(vc, r.Images, certs.dnsHash),
	} {
		if err := r.apply(ctx, obj); err != nil {
			return 0, err
		}
	}
	if err := r.applySyncer(ctx, vc, addresses, certs.syncerHash); err != nil {
		return 0, err
	}

	if err := r.readSyncerState(ctx, vc); err != nil {
		return 0, err
	}

	ready, reason, err := r.controlPlaneReady(ctx, vc)
	if err != nil {
		return 0, err
	}
	if ready {
		if err := r.bootstrap(ctx, vc, certs.root); err != nil {
			return 0, virtualapi.Error(err)
		}
		// These two can start only after bootstrap has given them their rights.
		for _, name := range []string{names.ComponentSyncer, names.ComponentDNS} {
			if ready, err = r.deploymentReady(ctx, vc, name); err != nil {
				return 0, err
			}
			if !ready {
				reason = "waiting for the component " + name
				break
			}
		}
	}
	if ready {
		vc.Status.Phase = v1alpha1.PhaseReady
		setCondition(vc, v1alpha1.ConditionControlPlaneReady, true, "Available", "")
		setCondition(vc, v1alpha1.ConditionReady, true, "Available", "")
		return min(resyncPeriod, max(certs.renewAt.Sub(now), retryPeriod)), nil
	}
	if vc.Status.Phase != v1alpha1.PhaseReady {
		vc.Status.Phase = v1alpha1.PhaseProvisioning
	}
	setCondition(vc, v1alpha1.ConditionControlPlaneReady, false, "NotReady", reason)
	setCondition(vc, v1alpha1.ConditionReady, false, "ControlPlaneNotReady", reason)
	return retryPeriod * 6, nil
}

// applyNamespace creates a namespace or checks that the existing one belongs to this cluster.
func (r *Reconciler) applyNamespace(ctx context.Context, vc *v1alpha1.VirtualCluster, desired *corev1.Namespace) error {
	live := &corev1.Namespace{}
	err := r.Get(ctx, client.ObjectKeyFromObject(desired), live)
	if apierrors.IsNotFound(err) {
		// The cache holds only labelled namespaces, so a foreign one is visible only in the API.
		err = r.APIReader.Get(ctx, client.ObjectKeyFromObject(desired), live)
	}
	switch {
	case apierrors.IsNotFound(err):
		return r.Create(ctx, desired)
	case err != nil:
		return err
	case live.Labels[names.LabelClusterUID] != string(vc.UID) && live.Labels[names.LabelRetained] == "true":
		return &blockedError{"NamespaceRetained", fmt.Sprintf("namespace %s holds volumes of a deleted virtual cluster; delete it or choose another name", live.Name)}
	case live.Labels[names.LabelClusterUID] != string(vc.UID):
		return &blockedError{"NamespaceConflict", fmt.Sprintf("namespace %s exists and does not belong to this virtual cluster", live.Name)}
	case !live.DeletionTimestamp.IsZero():
		return fmt.Errorf("namespace %s is being deleted", live.Name)
	}
	return r.apply(ctx, desired)
}

func (r *Reconciler) readQuota(ctx context.Context, vc *v1alpha1.VirtualCluster) error {
	quota := &corev1.ResourceQuota{}
	key := client.ObjectKeyFromObject(controlplane.Quota(vc))
	if err := r.Get(ctx, key, quota); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	applied := equality.Semantic.DeepEqual(quota.Status.Hard, controlplane.Quota(vc).Spec.Hard)
	reason := "Pending"
	if applied {
		reason = "Applied"
		used := quota.Status.Used
		vc.Status.Used = corev1.ResourceList{
			corev1.ResourceCPU:              used[corev1.ResourceLimitsCPU],
			corev1.ResourceMemory:           used[corev1.ResourceLimitsMemory],
			corev1.ResourceEphemeralStorage: used[corev1.ResourceLimitsEphemeralStorage],
			corev1.ResourceStorage:          used[corev1.ResourceRequestsStorage],
			corev1.ResourcePods:             used[corev1.ResourcePods],
		}
	}
	setCondition(vc, v1alpha1.ConditionQuotaApplied, applied, reason, "")
	return nil
}

// serviceCIDRs reads the host service range, because virtual Services get their addresses from the host.
func (r *Reconciler) serviceCIDRs(ctx context.Context) ([]string, error) {
	cidr := &networkingv1.ServiceCIDR{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: "kubernetes"}, cidr); err != nil {
		return nil, fmt.Errorf("host service CIDR: %w", err)
	}
	return cidr.Spec.CIDRs, nil
}

type certificates struct {
	root                                                      map[string][]byte
	apiServerHash, controllerManagerHash, syncerHash, dnsHash string
	renewAt                                                   time.Time
}

func (r *Reconciler) syncSecrets(ctx context.Context, vc *v1alpha1.VirtualCluster, cidrs []string, addresses controlplane.Addresses, now time.Time) (*certificates, error) {
	root, err := r.liveSecret(ctx, vc, names.PKISecret)
	if err != nil {
		return nil, err
	}
	if root == nil {
		if root, err = controlplane.NewPKI(now); err != nil {
			return nil, err
		}
		// Create, never update: replacing the CA keys would break the whole cluster.
		if err := r.Create(ctx, controlplane.Secret(vc, names.PKISecret, root)); err != nil {
			return nil, err
		}
	} else if !controlplane.CompletePKI(root) {
		return nil, fmt.Errorf("secret %s/%s is incomplete", names.SystemNamespace(vc.Name), names.PKISecret)
	}

	issue := func(name string, build func(current map[string][]byte) (map[string][]byte, error)) (*corev1.Secret, error) {
		current, err := r.liveSecret(ctx, vc, name)
		if err != nil {
			return nil, err
		}
		data, err := build(current)
		if err != nil {
			return nil, fmt.Errorf("secret %s: %w", name, err)
		}
		secret := controlplane.Secret(vc, name, data)
		return secret, r.apply(ctx, secret)
	}
	apiServerName, managerName := controlplane.SecretNames()
	apiServer, err := issue(apiServerName, func(current map[string][]byte) (map[string][]byte, error) {
		return controlplane.APIServerSecret(vc, cidrs, addresses, root, current, now)
	})
	if err != nil {
		return nil, err
	}
	manager, err := issue(managerName, func(current map[string][]byte) (map[string][]byte, error) {
		return controlplane.ControllerManagerSecret(vc, root, current, now)
	})
	if err != nil {
		return nil, err
	}
	developer, err := issue(names.KubeconfigSecret, func(current map[string][]byte) (map[string][]byte, error) {
		return controlplane.DeveloperSecret(vc, root, current, now)
	})
	if err != nil {
		return nil, err
	}
	syncer, err := issue(names.ComponentSyncer, func(current map[string][]byte) (map[string][]byte, error) {
		return controlplane.SyncerSecret(vc, addresses, root, current, now)
	})
	if err != nil {
		return nil, err
	}
	dns, err := issue(names.ComponentDNS, func(current map[string][]byte) (map[string][]byte, error) {
		return controlplane.DNSSecret(vc, cidrs, addresses, root, current, now)
	})
	if err != nil {
		return nil, err
	}
	return &certificates{
		syncerHash:            controlplane.HashData(syncer),
		dnsHash:               controlplane.HashData(dns),
		root:                  root,
		apiServerHash:         controlplane.HashData(apiServer),
		controllerManagerHash: controlplane.HashData(manager),
		renewAt:               controlplane.NextRenewal(apiServer.Data, manager.Data, developer.Data, syncer.Data, dns.Data),
	}, nil
}

// liveSecret returns nil data when the Secret does not exist. A stale cache would reissue certificates.
func (r *Reconciler) liveSecret(ctx context.Context, vc *v1alpha1.VirtualCluster, name string) (map[string][]byte, error) {
	secret := &corev1.Secret{}
	err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: names.SystemNamespace(vc.Name), Name: name}, secret)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if secret.Labels[names.LabelClusterUID] != string(vc.UID) {
		return nil, fmt.Errorf("secret %s/%s belongs to another owner", secret.Namespace, name)
	}
	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	return secret.Data, nil
}

func (r *Reconciler) controlPlaneReady(ctx context.Context, vc *v1alpha1.VirtualCluster) (bool, string, error) {
	ns := names.SystemNamespace(vc.Name)
	api := &appsv1.StatefulSet{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: names.ComponentAPIServer}, api); err != nil {
		return false, "waiting for the API server", client.IgnoreNotFound(err)
	}
	if api.Status.ObservedGeneration < api.Generation || api.Status.ReadyReplicas < 1 || api.Status.UpdatedReplicas < 1 {
		return false, "waiting for the API server", nil
	}
	ready, err := r.deploymentReady(ctx, vc, names.ComponentControllerManager)
	return ready, "waiting for the controller manager", err
}

func (r *Reconciler) deploymentReady(ctx context.Context, vc *v1alpha1.VirtualCluster, name string) (bool, error) {
	d := &appsv1.Deployment{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: names.SystemNamespace(vc.Name), Name: name}, d); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return d.Status.ObservedGeneration >= d.Generation && d.Status.ReadyReplicas > 0 && d.Status.UpdatedReplicas > 0, nil
}

// bindOperator gives the operator its rights in these namespaces of the cluster and waits until the API server knows them.
func (r *Reconciler) bindOperator(ctx context.Context, vc *v1alpha1.VirtualCluster, namespaces ...string) error {
	subject := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: r.Namespace, Name: r.ServiceAccount}
	for _, b := range controlplane.OperatorBindings(vc, subject) {
		if !slices.Contains(namespaces, b.Namespace) {
			continue
		}
		if err := r.apply(ctx, b); err != nil {
			return err
		}
		err := wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, 5*time.Second, true, func(ctx context.Context) (bool, error) {
			err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: b.Namespace, Name: names.PKISecret}, &corev1.Secret{})
			if apierrors.IsForbidden(err) {
				return false, nil
			}
			return true, client.IgnoreNotFound(err)
		})
		if err != nil {
			return fmt.Errorf("rights in namespace %s: %w", b.Namespace, err)
		}
	}
	return nil
}

// applyServices creates the Services of the control plane and returns their addresses, which almost everything else
// contains.
func (r *Reconciler) applyServices(ctx context.Context, vc *v1alpha1.VirtualCluster) (controlplane.Addresses, error) {
	var addresses controlplane.Addresses
	for _, item := range []struct {
		service *corev1.Service
		address *string
	}{
		{controlplane.APIService(vc), &addresses.API},
		{controlplane.DNSService(vc), &addresses.DNS},
		{controlplane.SyncerService(vc), &addresses.Syncer},
	} {
		if err := r.apply(ctx, item.service); err != nil {
			return addresses, err
		}
		live := &corev1.Service{}
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(item.service), live); err != nil {
			return addresses, err
		}
		*item.address = live.Spec.ClusterIP
	}
	return addresses, nil
}

func (r *Reconciler) applySyncer(ctx context.Context, vc *v1alpha1.VirtualCluster, addresses controlplane.Addresses, pkiHash string) error {
	objects := []client.Object{
		controlplane.SyncerServiceAccount(vc), controlplane.SyncerLease(vc), controlplane.SyncerState(vc), controlplane.SyncerClusterBinding(vc),
	}
	for _, b := range controlplane.SyncerBindings(vc) {
		objects = append(objects, b)
	}
	objects = append(objects, controlplane.Syncer(vc, r.Images, addresses, pkiHash))
	for _, obj := range objects {
		if err := r.apply(ctx, obj); err != nil {
			return err
		}
	}
	return nil
}

// bootstrap makes the group of administrators and the syncer cluster-admin inside the virtual cluster and lets the DNS server read.
func (r *Reconciler) bootstrap(ctx context.Context, vc *v1alpha1.VirtualCluster, root map[string][]byte) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	virtual, err := r.VirtualClient(vc, root)
	if err != nil {
		return err
	}
	if err := applyRole(ctx, virtual, dnsRole, controlplane.DNSRules); err != nil {
		return err
	}
	for _, b := range []struct{ name, role, kind, subject string }{
		{adminBinding, "cluster-admin", rbacv1.GroupKind, controlplane.AdminGroup},
		{syncerBinding, "cluster-admin", rbacv1.UserKind, controlplane.SyncerUser},
		{dnsRole, dnsRole, rbacv1.UserKind, controlplane.DNSUser},
	} {
		if err := bindRole(ctx, virtual, b.name, b.role, b.kind, b.subject); err != nil {
			return err
		}
	}
	return nil
}

// stateKeys are the keys that the operator reads from the record of the syncer. Each check returns a safe form of the
// value, or nothing. Any other key is ignored.
var stateKeys = map[string]func(string) string{
	names.StatePaused: func(v string) string { return printable(v, 500) },
	names.StateAcceptToken: func(v string) string {
		if acceptTokenForm.MatchString(v) {
			return v
		}
		return ""
	},
	names.StateHeldCount: func(v string) string {
		if count, err := strconv.ParseUint(v, 10, 31); err == nil && count > 0 {
			return strconv.FormatUint(count, 10)
		}
		return ""
	},
	names.StateHeld: func(v string) string { return printable(strings.ReplaceAll(v, "\n", ", "), 2000) },
}

func knownState(data map[string]string) map[string]string {
	out := map[string]string{}
	for key, check := range stateKeys {
		out[key] = check(data[key])
	}
	return out
}

// readSyncerState copies the record of the syncer into conditions. The syncer talks to an API that a developer controls,
// so its record is not trusted: only known keys, only the expected form, and never more than fits into a condition.
func (r *Reconciler) readSyncerState(ctx context.Context, vc *v1alpha1.VirtualCluster) error {
	state := &corev1.ConfigMap{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(controlplane.SyncerState(vc)), state); err != nil {
		return err
	}
	known := knownState(state.Data)
	paused, reason, message := known[names.StatePaused] != "", "DatabaseKnown", ""
	if paused {
		reason, message = "DatabaseUnknown", known[names.StatePaused]
		if token := known[names.StateAcceptToken]; token != "" {
			message += "; accept token " + token
		}
	}
	setCondition(vc, v1alpha1.ConditionDeletionPaused, paused, reason, message)

	held := known[names.StateHeldCount] != ""
	reason, message = "None", ""
	if held {
		reason = "VirtualObjectMissing"
		message = fmt.Sprintf("%s host objects have no virtual object: %s", known[names.StateHeldCount], known[names.StateHeld])
	}
	setCondition(vc, v1alpha1.ConditionHostObjectsHeld, held, reason, message)
	return nil
}

var acceptTokenForm = regexp.MustCompile(`^[0-9a-f]{64}$`)

func printable(s string, limit int) string {
	if len(s) > limit {
		s = s[:limit] + "..."
	}
	return strings.Map(func(c rune) rune {
		if c < ' ' || c > '~' {
			return '?'
		}
		return c
	}, s)
}

func applyRole(ctx context.Context, virtual kubernetes.Interface, name string, rules []rbacv1.PolicyRule) error {
	roles := virtual.RbacV1().ClusterRoles()
	live, err := roles.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = roles.Create(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: rules}, metav1.CreateOptions{})
		return err
	}
	if err != nil || equality.Semantic.DeepEqual(live.Rules, rules) {
		return err
	}
	live.Rules = rules
	_, err = roles.Update(ctx, live, metav1.UpdateOptions{})
	return err
}

func bindRole(ctx context.Context, virtual kubernetes.Interface, name, role, kind, subject string) error {
	desired := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: kind, Name: subject}},
	}
	bindings := virtual.RbacV1().ClusterRoleBindings()
	live, err := bindings.Get(ctx, name, metav1.GetOptions{})
	if err == nil && live.RoleRef != desired.RoleRef {
		// roleRef is immutable.
		if err := bindings.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &live.UID}}); err != nil {
			return err
		}
		err = apierrors.NewNotFound(rbacv1.Resource("clusterrolebindings"), name)
	}
	if apierrors.IsNotFound(err) {
		_, err = bindings.Create(ctx, desired, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	if equality.Semantic.DeepEqual(live.Subjects, desired.Subjects) {
		return nil
	}
	live.Subjects = desired.Subjects
	_, err = bindings.Update(ctx, live, metav1.UpdateOptions{})
	return err
}

// ConnectVirtual connects through the in-cluster Service with a certificate that is valid for minutes.
func ConnectVirtual(vc *v1alpha1.VirtualCluster, root map[string][]byte) (kubernetes.Interface, error) {
	cert, err := controlplane.OperatorCert(root, time.Now())
	if err != nil {
		return nil, err
	}
	return virtualapi.NewClient(&rest.Config{
		Host:            "https://" + names.APIHost(vc.Name),
		TLSClientConfig: rest.TLSClientConfig{CAData: root["serving-ca.crt"], CertData: cert.Cert, KeyData: cert.Key},
		Timeout:         5 * time.Second,
	}, maxVirtualAnswer)
}

// announce records an event when the cluster becomes ready, stops being ready or gets another reason for that.
func (r *Reconciler) announce(before, vc *v1alpha1.VirtualCluster) {
	was := meta.FindStatusCondition(before.Status.Conditions, v1alpha1.ConditionReady)
	is := meta.FindStatusCondition(vc.Status.Conditions, v1alpha1.ConditionReady)
	if is == nil || was != nil && was.Status == is.Status && was.Reason == is.Reason {
		return
	}
	kind, note := corev1.EventTypeNormal, is.Message
	switch {
	case is.Status == metav1.ConditionTrue:
		note = "the virtual cluster is ready"
	case was != nil:
		kind = corev1.EventTypeWarning
	}
	if len(note) > 1000 {
		note = strings.ToValidUTF8(note[:1000], "")
	}
	r.Events.Eventf(vc, nil, kind, is.Reason, "Reconcile", "%s", note)
}

func (r *Reconciler) writeStatus(ctx context.Context, before, vc *v1alpha1.VirtualCluster) error {
	if equality.Semantic.DeepEqual(before.Status, vc.Status) {
		return nil
	}
	return client.IgnoreNotFound(r.Status().Patch(ctx, vc, client.MergeFrom(before)))
}

func expiry(vc *v1alpha1.VirtualCluster) (*metav1.Time, error) {
	ttl := vc.Spec.TTL
	if ttl == "" {
		return nil, nil
	}
	count, err := strconv.Atoi(ttl[:len(ttl)-1])
	if err != nil {
		return nil, fmt.Errorf("spec.ttl: %w", err)
	}
	unit := time.Hour
	if ttl[len(ttl)-1] == 'd' {
		unit = 24 * time.Hour
	}
	return new(metav1.NewTime(vc.CreationTimestamp.Add(time.Duration(count) * unit))), nil
}

func setExpiring(vc *v1alpha1.VirtualCluster, now time.Time) {
	if vc.Status.ExpiresAt == nil || vc.Status.ExpiresAt.Sub(now) > expiryWarning {
		meta.RemoveStatusCondition(&vc.Status.Conditions, v1alpha1.ConditionExpiring)
		return
	}
	setCondition(vc, v1alpha1.ConditionExpiring, true, "TTL", "the virtual cluster will be deleted at "+vc.Status.ExpiresAt.UTC().Format(time.RFC3339))
}

func setCondition(vc *v1alpha1.VirtualCluster, kind string, ok bool, reason, message string) {
	status := metav1.ConditionFalse
	if ok {
		status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&vc.Status.Conditions, metav1.Condition{
		Type: kind, Status: status, Reason: reason, Message: message, ObservedGeneration: vc.Generation,
	})
}
