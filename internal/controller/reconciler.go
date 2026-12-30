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
	"sync"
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
	"k8s.io/client-go/dynamic"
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
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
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
	resyncPeriod = 2 * time.Minute
	retryPeriod  = 5 * time.Second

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
	Settings  controlplane.Settings
	// ServiceAccount of the operator, in Settings.OperatorNamespace.
	ServiceAccount string
	// VirtualClient connects to a virtual API server as administrator.
	VirtualClient func(vc *v1alpha1.VirtualCluster, pki map[string][]byte) (kubernetes.Interface, error)
	// VirtualDynamic is VirtualClient for kinds that Kubernetes does not have itself.
	VirtualDynamic func(vc *v1alpha1.VirtualCluster, pki map[string][]byte) (dynamic.Interface, error)
	// ConsoleLease in the namespace of the operator shows that the console is alive. Empty means no console.
	ConsoleLease string
	// ServerNow returns the time of the API server. No notice period starts and no cluster is deleted at its end
	// while Now is far from it.
	ServerNow func(context.Context) (time.Time, error)
	// MaxConcurrentUpdates limits how many clusters are in an update at one time, stalled ones included.
	MaxConcurrentUpdates int
	Events               events.EventRecorder
	Now                  func() time.Time
	Concurrency          int

	updates     updates
	badActivity sync.Map // UID to the last annotation that was reported
	narrowed    sync.Map // UID to narrowedPolicies
}

// CacheOptions limits the cache to what the operator needs of virtual clusters. A syncer writes Services, claims and
// NetworkPolicies too, and all clusters share the memory of the operator. Only the operator marks objects as a component.
func CacheOptions() (cache.Options, error) {
	owned, err := labels.NewRequirement(names.LabelClusterUID, selection.Exists, nil)
	if err != nil {
		return cache.Options{}, err
	}
	component, err := labels.NewRequirement(names.LabelComponent, selection.Exists, nil)
	if err != nil {
		return cache.Options{}, err
	}
	byObject := map[client.Object]cache.ByObject{&networkingv1.NetworkPolicy{}: {Label: labels.NewSelector().Add(*owned), Transform: policyMark}}
	for _, obj := range children() {
		byObject[obj] = cache.ByObject{Label: labels.NewSelector().Add(*owned)}
		switch obj.(type) {
		case *corev1.Service, *corev1.PersistentVolumeClaim:
			byObject[obj] = cache.ByObject{Label: labels.NewSelector().Add(*owned, *component)}
		}
	}
	return cache.Options{ByObject: byObject}, nil
}

// policyMark keeps what narrowPolicies and the watch read of a NetworkPolicy.
func policyMark(obj any) (any, error) {
	p, ok := obj.(*metav1.PartialObjectMetadata)
	if !ok {
		return nil, fmt.Errorf("the cache takes only the metadata of NetworkPolicies, got %T", obj)
	}
	kept := &metav1.PartialObjectMetadata{TypeMeta: p.TypeMeta, ObjectMeta: metav1.ObjectMeta{
		Namespace: p.Namespace, Name: p.Name, UID: p.UID, ResourceVersion: p.ResourceVersion,
		Labels: map[string]string{names.LabelCluster: p.Labels[names.LabelCluster], names.LabelClusterUID: p.Labels[names.LabelClusterUID]},
	}}
	if translated(p) {
		kept.Annotations = map[string]string{translate.AnnotationUID: ""}
	}
	return kept, nil
}

// children are the kinds in the cache, except NetworkPolicies.
func children() []client.Object {
	return []client.Object{
		&corev1.Namespace{}, &corev1.Service{}, &corev1.ServiceAccount{},
		&corev1.PersistentVolumeClaim{}, &corev1.ResourceQuota{}, &corev1.LimitRange{},
		&appsv1.StatefulSet{}, &appsv1.Deployment{},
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
		WithOptions(controller.Options{MaxConcurrentReconciles: r.Concurrency}).
		WatchesMetadata(&networkingv1.NetworkPolicy{}, toCluster)
	for _, obj := range children() {
		b = b.Watches(obj, toCluster)
	}
	if err := errors.Join(mgr.Add(manager.RunnableFunc(r.keepCredentialKey)), metrics.Registry.Register(updateMetrics{r})); err != nil {
		return err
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
	if controllerutil.AddFinalizer(vc, names.Finalizer) {
		if err := r.Patch(ctx, vc, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, err
		}
		before = vc.DeepCopy()
	}

	stop, untilEnd, err := r.lifetime(ctx, vc, now)
	if err != nil {
		return ctrl.Result{}, err
	}
	if stop {
		return ctrl.Result{RequeueAfter: untilEnd}, nil
	}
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
	if syncErr == nil {
		vc.Status.ObservedGeneration = vc.Generation
	}
	if untilEnd > 0 {
		result.RequeueAfter = min(result.RequeueAfter, untilEnd)
	}
	if syncErr != nil {
		result = ctrl.Result{}
	}
	return result, errors.Join(syncErr, r.writeStatus(ctx, before, vc))
}

// sync creates and corrects everything on the host. It returns when to look again.
func (r *Reconciler) sync(ctx context.Context, vc *v1alpha1.VirtualCluster, now time.Time) (time.Duration, error) {
	// Isolation comes before anything that can run.
	cidrs, err := r.isolate(ctx, vc)
	if err != nil {
		return 0, err
	}
	meta.RemoveStatusCondition(&vc.Status.Conditions, v1alpha1.ConditionNamespaceRetained)

	if err := r.unbindConsole(ctx, vc); err != nil {
		return 0, err
	}
	for _, obj := range []client.Object{controlplane.Quota(vc), controlplane.Limits(vc), controlplane.WorkloadServiceAccount(vc)} {
		if err := r.apply(ctx, obj); err != nil {
			return 0, err
		}
	}
	if err := r.readQuota(ctx, vc); err != nil {
		return 0, err
	}

	addresses, err := r.applyServices(ctx, vc)
	if err != nil {
		return 0, err
	}
	certs, err := r.credentials(ctx, vc, cidrs, addresses, now)
	if err != nil {
		return 0, err
	}

	settings, err := r.routing(ctx, vc)
	if err != nil {
		return 0, err
	}

	if err := r.apply(ctx, controlplane.StateVolume(vc)); err != nil {
		return 0, err
	}
	if err := r.applySyncerRights(ctx, vc); err != nil {
		return 0, err
	}
	next, err := r.rollout(ctx, vc, addresses, []client.Object{
		controlplane.APIServer(vc, r.Images, cidrs, certs.apiServerHash),
		controlplane.ControllerManager(vc, r.Images, certs.controllerManagerHash),
		controlplane.DNS(vc, r.Images, certs.dnsHash),
		controlplane.Syncer(vc, r.Images, settings, addresses, certs.syncerHash),
	})
	if err != nil {
		return 0, err
	}

	state, err := r.readSyncerState(ctx, vc)
	if err != nil {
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
		if controlplane.Routed(vc, settings) {
			r.installRoutes(ctx, vc, certs.root, state[names.StateRoutes] == "")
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
		return min(next, max(certs.renewAt.Sub(now), retryPeriod)), nil
	}
	if vc.Status.Phase != v1alpha1.PhaseReady {
		vc.Status.Phase = v1alpha1.PhaseProvisioning
	}
	setCondition(vc, v1alpha1.ConditionControlPlaneReady, false, "NotReady", reason)
	setCondition(vc, v1alpha1.ConditionReady, false, "ControlPlaneNotReady", reason)
	return min(next, retryPeriod*6), nil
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
	subject := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: r.Settings.OperatorNamespace, Name: r.ServiceAccount}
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

// unbindConsole takes away the right to read the kubeconfig that earlier versions gave to the console.
func (r *Reconciler) unbindConsole(ctx context.Context, vc *v1alpha1.VirtualCluster) error {
	key := client.ObjectKey{Namespace: names.SystemNamespace(vc.Name), Name: "console"}
	old := &rbacv1.RoleBinding{}
	if err := r.Get(ctx, key, old); err != nil || old.Labels[names.LabelClusterUID] != string(vc.UID) {
		return client.IgnoreNotFound(err)
	}
	return r.DeleteAllOf(ctx, old, client.InNamespace(key.Namespace), client.MatchingFields{"metadata.name": key.Name})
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

// applySyncerRights creates what the syncer needs before it starts.
func (r *Reconciler) applySyncerRights(ctx context.Context, vc *v1alpha1.VirtualCluster) error {
	objects := []client.Object{
		controlplane.SyncerServiceAccount(vc), controlplane.SyncerLease(vc), controlplane.SyncerState(vc), controlplane.SyncerClusterBinding(vc),
	}
	for _, b := range controlplane.SyncerBindings(vc) {
		objects = append(objects, b)
	}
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
	names.StateHeld:    func(v string) string { return printable(strings.ReplaceAll(v, "\n", ", "), 2000) },
	names.StateRefused: refusedRecord,
	names.StateRoutes: func(v string) string {
		if v == names.RoutesUnreadable {
			return v
		}
		return ""
	},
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
func (r *Reconciler) readSyncerState(ctx context.Context, vc *v1alpha1.VirtualCluster) (map[string]string, error) {
	state := &corev1.ConfigMap{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(controlplane.SyncerState(vc)), state); err != nil {
		return nil, err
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
	refusals(vc, known)
	return known, nil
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
	config, err := virtualConfig(vc, root)
	if err != nil {
		return nil, err
	}
	return virtualapi.NewClient(config, maxVirtualAnswer)
}

func virtualConfig(vc *v1alpha1.VirtualCluster, root map[string][]byte) (*rest.Config, error) {
	cert, err := controlplane.OperatorCert(root, time.Now())
	if err != nil {
		return nil, err
	}
	return &rest.Config{
		Host:            "https://" + names.APIHost(vc.Name),
		TLSClientConfig: rest.TLSClientConfig{CAData: root["serving-ca.crt"], CertData: cert.Cert, KeyData: cert.Key},
		Timeout:         5 * time.Second,
	}, nil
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

func setCondition(vc *v1alpha1.VirtualCluster, kind string, ok bool, reason, message string) {
	status := metav1.ConditionFalse
	if ok {
		status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&vc.Status.Conditions, metav1.Condition{
		Type: kind, Status: status, Reason: reason, Message: message, ObservedGeneration: vc.Generation,
	})
}
