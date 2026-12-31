// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"sync"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/frans-hub-io/fastcluster/internal/translate"
)

// copies remembers which version of a Secret or ConfigMap is on the host, so that a Pod event needs no request.
type copies struct{ sync.Map }

type copied struct {
	version string
	read    time.Time
}

// syncCopies brings the Secrets and ConfigMaps of a Pod to the host. A missing one is not an error: the kubelet waits
// for it or starts without it, as on any cluster. One that waits for its turn does not hold up the others, and the error
// names the first turn. For a new Pod, since is the time of its creation: a copy that was read after it is new enough to
// start with. Without that, a Pod could wait for ever for the last version of an object that changes all the time.
func (r *PodReconciler) syncCopies(ctx context.Context, namespace string, pod *translate.Pod, since *metav1.Time) error {
	var first *delayedError
	later := func(err error) error {
		var delayed *delayedError
		if !errors.As(err, &delayed) {
			return err
		}
		if first == nil || delayed.wait < first.wait {
			first = delayed
		}
		return nil
	}
	for _, name := range pod.Secrets {
		source := &corev1.Secret{}
		err := r.syncCopy(ctx, client.ObjectKey{Namespace: namespace, Name: name}, "Secret", source, since, func() client.Object {
			return translate.Secret(source, r.Cluster.options())
		})
		if err := later(err); err != nil {
			return err
		}
	}
	for _, name := range pod.ConfigMaps {
		source := &corev1.ConfigMap{}
		err := r.syncCopy(ctx, client.ObjectKey{Namespace: namespace, Name: name}, "ConfigMap", source, since, func() client.Object {
			return translate.ConfigMap(source, r.Cluster.options())
		})
		if err := later(err); err != nil {
			return err
		}
	}
	if first != nil {
		return first
	}
	return nil
}

// delayed reports a copy that waits for its turn and returns when to look again, or the error when it is another one.
func (r *PodReconciler) delayed(ctx context.Context, virtual *corev1.Pod, err error) (time.Duration, error) {
	var delayed *delayedError
	if !errors.As(err, &delayed) {
		return 0, err
	}
	markUnsynced(ctx)
	delayedMetric.WithLabelValues(delayed.kind).Inc()
	if r.late.first(virtual, reasonDelayed, r.Now()) {
		r.event(virtual, corev1.EventTypeWarning, reasonDelayed, fmt.Sprintf(
			"this cluster writes its Secrets and ConfigMaps faster than the host takes them (%d KiB per second); a %s of this Pod is copied later, now in about %s",
			copyRate>>10, delayed.kind, max(time.Second, delayed.wait.Round(time.Second))))
	}
	return delayed.wait, nil
}

func (r *PodReconciler) syncCopy(ctx context.Context, key client.ObjectKey, kind string, source client.Object, since *metav1.Time, build func() client.Object) error {
	known := metadata(kind)
	if err := r.Virtual.Get(ctx, key, known); client.IgnoreNotFound(err) != nil {
		return err
	}
	cacheKey := copyKey(kind, key)
	if v, ok := r.copies.Load(cacheKey); ok && known.ResourceVersion != "" {
		last := v.(copied)
		// The time of the creation has whole seconds.
		if last.version == known.ResourceVersion || since != nil && last.read.After(since.Add(time.Second)) {
			return nil
		}
	}
	if wait := r.budget.left(turnKey(kind, translate.HostName(key.Namespace, key.Name)), r.Now()); wait > 0 {
		return &delayedError{kind, wait} // Without reading it, however often it changes.
	}
	read := r.Now()
	if found, err := live(ctx, r.Virtual.Live, key.Namespace, key.Name, source); err != nil || !found {
		return err
	}
	if !validIdentity(source) {
		return fmt.Errorf("%s %.300q has an invalid identity", kind, key)
	}
	if err := r.applyData(ctx, build(), false); err != nil {
		return err
	}
	r.copies.Store(cacheKey, copied{source.GetResourceVersion(), read})
	return nil
}

func turnKey(kind, hostName string) string { return kind + "/" + hostName }

func copyKey(kind string, key client.ObjectKey) string { return kind + "/" + key.String() }

func metadata(kind string) *metav1.PartialObjectMetadata {
	m := &metav1.PartialObjectMetadata{}
	m.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind(kind))
	return m
}

// applyData creates or updates a host Secret or ConfigMap that is ours, or returns a delayedError. Only a write needs a
// turn, so a restart of the syncer, which compares every copy, costs nothing. An urgent write pays, but does not wait.
func (r *PodReconciler) applyData(ctx context.Context, desired client.Object, urgent bool) error {
	current := desired.DeepCopyObject().(client.Object)
	found, err := live(ctx, r.Host.Live, desired.GetNamespace(), desired.GetName(), current)
	if err != nil {
		return err
	}
	write := func(obj client.Object, do func() error) error {
		kind := "Secret"
		if _, ok := obj.(*corev1.ConfigMap); ok {
			kind = "ConfigMap"
		}
		key := turnKey(kind, obj.GetName())
		size, now := obj.(interface{ Size() int }).Size(), r.Now()
		if wait := r.budget.wait(key, size, now); wait > 0 && !urgent {
			return &delayedError{kind, wait}
		}
		err := do()
		if err != nil {
			r.budget.failed(key, size, now)
		}
		return err
	}
	if !found {
		return write(desired, func() error { return r.Host.Create(ctx, desired) })
	}
	if !r.Cluster.owns(current) {
		return fmt.Errorf("%s belongs to somebody else", desired.GetName())
	}
	before := current.DeepCopyObject().(client.Object)
	annotations := maps.Clone(current.GetAnnotations())
	maps.Copy(annotations, desired.GetAnnotations())
	current.SetAnnotations(annotations)
	switch d := desired.(type) {
	case *corev1.Secret:
		if d.Type != current.(*corev1.Secret).Type {
			// The type is immutable. Mounted volumes keep their files until the kubelet reads the new object.
			return write(desired, func() error {
				if err := r.Host.Delete(ctx, current, client.Preconditions{UID: new(current.GetUID())}); client.IgnoreNotFound(err) != nil {
					return err
				}
				return r.Host.Create(ctx, desired)
			})
		}
		current.(*corev1.Secret).Data = d.Data
		// A token Secret may still belong to the previous Pod of this name, and would be collected with it.
		current.SetOwnerReferences(d.OwnerReferences)
	case *corev1.ConfigMap:
		current.(*corev1.ConfigMap).Data, current.(*corev1.ConfigMap).BinaryData = d.Data, d.BinaryData
	}
	if equality.Semantic.DeepEqual(before, current) {
		return nil
	}
	return write(current, func() error { return r.Host.Patch(ctx, current, client.MergeFrom(before)) })
}

// tokenTimes says when the tokens of a Pod are renewed, and when the first of them ends.
type tokenTimes struct{ due, expires time.Time }

// writeTokens issues the ServiceAccount tokens of a Pod in the virtual cluster when they are missing or due, and returns
// the time until the next renewal. host is nil before the Pod exists.
func (r *PodReconciler) writeTokens(ctx context.Context, virtual *corev1.Pod, pod *translate.Pod, host *corev1.Pod) (time.Duration, error) {
	if len(pod.Tokens) == 0 {
		return 0, nil
	}
	now := r.Now()
	name := translate.TokenSecretName(pod.Host.Name)
	if known, ok := r.renew.Load(virtual.UID); ok && now.Before(known.(tokenTimes).due) {
		return known.(tokenTimes).due.Sub(now), nil
	}
	if host != nil {
		current := &corev1.Secret{}
		found, err := live(ctx, r.Host.Live, r.Cluster.workload(), name, current)
		if err != nil {
			return 0, err
		}
		due, err := time.Parse(time.RFC3339, current.Annotations[AnnotationRenewAt])
		if found && err == nil && r.Cluster.matches(current, virtual) && now.Before(due) {
			if len(current.OwnerReferences) == 0 {
				if err := r.ownTokens(ctx, pod, host); err != nil {
					return 0, err
				}
			}
			expires, err := time.Parse(time.RFC3339, current.Annotations[AnnotationExpiresAt])
			if err != nil {
				expires = due // Written by an earlier version.
			}
			r.renew.Store(virtual.UID, tokenTimes{due, expires})
			return due.Sub(now), nil
		}
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: r.Cluster.workload(), Name: name, Labels: r.Cluster.labels(), Annotations: translate.Identity(virtual)},
		Type:       corev1.SecretTypeOpaque,
		Data:       map[string][]byte{},
	}
	next := now.Add(24 * time.Hour)
	var expires time.Time
	for _, token := range pod.Tokens {
		request := &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{
			ExpirationSeconds: new(token.ExpirationSeconds),
			BoundObjectRef:    &authenticationv1.BoundObjectReference{Kind: "Pod", APIVersion: "v1", Name: virtual.Name, UID: virtual.UID},
		}}
		if token.Audience != "" {
			request.Spec.Audiences = []string{token.Audience}
		}
		account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: virtual.Namespace, Name: serviceAccount(virtual)}}
		err := r.Virtual.SubResource("token").Create(ctx, account, request)
		if host != nil && apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause) {
			return 0, nil // The Pod is about to be deleted with its namespace.
		}
		if err != nil {
			return 0, fmt.Errorf("token of ServiceAccount %s: %w", account.Name, virtualError{err})
		}
		secret.Data[token.Key] = []byte(request.Status.Token)
		end := request.Status.ExpirationTimestamp.Time
		if due := renewal(now, end); due.Before(next) {
			next = due
		}
		if expires.IsZero() || end.Before(expires) {
			expires = end
		}
	}
	secret.Annotations[AnnotationRenewAt] = next.UTC().Format(time.RFC3339)
	secret.Annotations[AnnotationExpiresAt] = expires.UTC().Format(time.RFC3339)
	if host != nil {
		secret.OwnerReferences = []metav1.OwnerReference{podOwner(host)}
	}
	// A running Pod cannot wait for its next token.
	if err := r.applyData(ctx, secret, host != nil); err != nil {
		return 0, err
	}
	r.renew.Store(virtual.UID, tokenTimes{next, expires})
	return next.Sub(now), nil
}

// virtualError keeps a refusal of the virtual API from looking like one of the host.
type virtualError struct{ err error }

func (e virtualError) Error() string { return shorten(e.err.Error(), 300) }

// renewal is the moment the kubelet would choose, with jitter so that Pods of one Deployment do not renew together.
func renewal(now, expires time.Time) time.Time {
	life := expires.Sub(now)
	share := 0.8
	if life < 30*time.Minute {
		share = 0.5
	}
	return now.Add(time.Duration(float64(life) * share * (0.95 + 0.05*rand.Float64())))
}

func serviceAccount(p *corev1.Pod) string {
	if p.Spec.ServiceAccountName == "" {
		return "default"
	}
	return p.Spec.ServiceAccountName
}

func podOwner(host *corev1.Pod) metav1.OwnerReference {
	return metav1.OwnerReference{APIVersion: "v1", Kind: "Pod", Name: host.Name, UID: host.UID}
}

// ownTokens lets the host garbage collector remove the token Secret with the Pod.
func (r *PodReconciler) ownTokens(ctx context.Context, pod *translate.Pod, host *corev1.Pod) error {
	if len(pod.Tokens) == 0 {
		return nil
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: r.Cluster.workload(), Name: translate.TokenSecretName(pod.Host.Name)}}
	owned := secret.DeepCopy()
	owned.OwnerReferences = []metav1.OwnerReference{podOwner(host)}
	return r.Host.Patch(ctx, owned, client.MergeFrom(secret))
}

// followWhilePaused copies the status and keeps the tokens of running Pods valid during a pause. The tokens are the only
// host write then.
func (r *PodReconciler) followWhilePaused(ctx context.Context, req ctrl.Request) error {
	virtual, host := &corev1.Pod{}, &corev1.Pod{}
	if found, err := live(ctx, r.Virtual.Live, req.Namespace, req.Name, virtual); err != nil || !found || !validIdentity(virtual) || !virtual.DeletionTimestamp.IsZero() {
		return err
	}
	if found, err := live(ctx, r.Host.Live, r.Cluster.workload(), translate.HostName(req.Namespace, req.Name), host); err != nil || !found {
		return err
	}
	if !r.Cluster.matches(host, virtual) {
		return nil
	}
	if virtual.Spec.NodeName != "" && virtual.Spec.NodeName == host.Spec.NodeName {
		if err := r.writeStatus(ctx, virtual, host); err != nil {
			return err
		}
	}
	if terminal(host) {
		return nil
	}
	pod, _, problems := translate.TranslateRunning(virtual, r.Cluster.options())
	if len(problems) > 0 {
		return nil
	}
	_, err := r.writeTokens(ctx, virtual, pod, host)
	return err
}

// references lists what a virtual Pod uses, for the index that finds Pods when a Secret or ConfigMap changes.
func (r *PodReconciler) references(obj client.Object, kind string) []string {
	pod, _, problems := translate.TranslateRunning(obj.(*corev1.Pod), r.Cluster.options())
	if len(problems) > 0 {
		return nil
	}
	if kind == "Secret" {
		return pod.Secrets
	}
	return pod.ConfigMaps
}
