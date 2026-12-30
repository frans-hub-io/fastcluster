// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"regexp"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/frans-hub-io/fastcluster/internal/translate"
)

// EventReconciler shows what the host reports about the Pods and volumes of this cluster.
type EventReconciler struct {
	Cluster       Cluster
	Host, Virtual Side
	Guard         *Guard
}

// Reconcile implements reconcile.Reconciler. The request names a host Event.
func (r *EventReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if !r.Guard.Writable() {
		return ctrl.Result{RequeueAfter: pausedRetry}, nil
	}
	event := &corev1.Event{}
	if err := r.Host.Get(ctx, req.NamespacedName, event); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	var host, virtual client.Object
	switch event.InvolvedObject.Kind {
	case "Pod":
		host, virtual = &corev1.Pod{}, &corev1.Pod{}
	case "PersistentVolumeClaim":
		host, virtual = &corev1.PersistentVolumeClaim{}, &corev1.PersistentVolumeClaim{}
	default:
		return ctrl.Result{}, nil
	}
	if err := r.Host.Get(ctx, client.ObjectKey{Namespace: r.Cluster.workload(), Name: event.InvolvedObject.Name}, host); apierrors.IsNotFound(err) {
		// The Event can arrive before the object. An object that is gone needs no more Events.
		if age := time.Since(event.CreationTimestamp.Time); age < time.Minute {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		return ctrl.Result{}, nil
	} else if err != nil {
		return ctrl.Result{}, err
	}
	if host.GetUID() != event.InvolvedObject.UID || !r.Cluster.owns(host) {
		return ctrl.Result{}, nil
	}
	origin := host.GetAnnotations()
	key := client.ObjectKey{Namespace: origin[translate.AnnotationNamespace], Name: origin[translate.AnnotationName]}
	if err := r.Virtual.Get(ctx, key, virtual); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !r.Cluster.matches(host, virtual) {
		return ctrl.Result{}, nil
	}

	desired := translateEvent(event, virtual, r.names(host, virtual))
	current := &corev1.Event{}
	found, err := live(ctx, r.Virtual.Live, desired.Namespace, desired.Name, current)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !found {
		err := r.Virtual.Create(ctx, desired)
		if apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause) || apierrors.IsAlreadyExists(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	updated := current.DeepCopy()
	updated.Message, updated.Count, updated.LastTimestamp = desired.Message, desired.Count, desired.LastTimestamp
	if equality.Semantic.DeepEqual(current, updated) {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{}, client.IgnoreNotFound(r.Virtual.Patch(ctx, updated, client.MergeFrom(current)))
}

// names replaces the host names of an object and of everything that it refers to.
func (r *EventReconciler) names(host, virtual client.Object) *strings.Replacer {
	pairs := []string{host.GetName(), virtual.GetName(), host.GetNamespace(), virtual.GetNamespace()}
	if pod, ok := virtual.(*corev1.Pod); ok {
		if translated, _, problems := translate.TranslateRunning(pod, r.Cluster.options()); len(problems) == 0 {
			pairs = append([]string{translate.TokenSecretName(host.GetName()), "the token of the Pod"}, pairs...)
			for _, list := range [][]string{translated.Secrets, translated.ConfigMaps, translated.Claims} {
				for _, name := range list {
					pairs = append(pairs, translate.HostName(pod.Namespace, name), name)
				}
			}
		}
	}
	return strings.NewReplacer(pairs...)
}

// volumeMessages are the messages about volumes that speak of the developer's own objects. Every other failure can hold
// what a storage driver says about the host.
var volumeMessages = regexp.MustCompile(`^MountVolume\.SetUp failed for volume "[^"]*" : ((secret|configmap) "[^"]*" not found|(configmap )?references non-existent (secret|config) key: \S+)$` +
	`|^Unable to attach or mount volumes: unmounted volumes=\[[^\]]*\][^:]*: timed out waiting for the condition$`)

// openReasons are the reasons whose messages are about the developer's own Pod or claim. The status of the Pod says the
// same for most of them. Any program on the host can write Events, so the text of every other one stays there.
var openReasons = map[string]bool{
	"Scheduled": true, "FailedScheduling": true,
	"Pulling": true, "Pulled": true, "Created": true, "Started": true, "Killing": true, "BackOff": true, "Failed": true,
	"Unhealthy": true, "InspectFailed": true, "ErrImageNeverPull": true, "DNSConfigForming": true,
	"FailedPostStartHook": true, "FailedPreStopHook": true, "ExceededGracePeriod": true,
	"SuccessfulAttachVolume": true, "WaitForFirstConsumer": true, "WaitForPodScheduled": true, "ProvisioningSucceeded": true,
}

func translateEvent(event *corev1.Event, virtual client.Object, text *strings.Replacer) *corev1.Event {
	message := translate.WithoutBraces(text.Replace(event.Message))
	source := event.Source
	if source.Component == "" {
		source.Component = event.ReportingController
	}
	switch {
	case openReasons[event.Reason] || event.Reason == "FailedMount" && volumeMessages.MatchString(message):
	case event.Type != corev1.EventTypeNormal && volumeReason(event.Reason):
		message, source = "the host cannot provide a volume; an administrator can see the reason", corev1.EventSource{Component: "host"}
	default:
		message, source = "an administrator can see the details on the host", corev1.EventSource{Component: "host"}
	}
	first, last, count := event.FirstTimestamp, event.LastTimestamp, max(1, event.Count)
	if first.IsZero() {
		first = metav1.NewTime(event.EventTime.Time)
	}
	if event.Series != nil {
		last, count = metav1.NewTime(event.Series.LastObservedTime.Time), event.Series.Count
	}
	if last.IsZero() {
		last = first
	}
	kind := "Pod"
	if _, ok := virtual.(*corev1.PersistentVolumeClaim); ok {
		kind = "PersistentVolumeClaim"
	}
	return &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{Namespace: virtual.GetNamespace(), Name: translate.HostName(virtual.GetNamespace(), virtual.GetName()+"."+string(event.UID))},
		InvolvedObject: corev1.ObjectReference{
			Kind: kind, APIVersion: "v1", Namespace: virtual.GetNamespace(), Name: virtual.GetName(), UID: virtual.GetUID(),
			ResourceVersion: virtual.GetResourceVersion(), FieldPath: event.InvolvedObject.FieldPath,
		},
		Type: event.Type, Reason: event.Reason, Message: shorten(message, 1000), Source: source,
		FirstTimestamp: first, LastTimestamp: last, Count: count,
	}
}

func volumeReason(reason string) bool {
	return strings.Contains(reason, "Volume") || strings.Contains(reason, "Mount") || strings.Contains(reason, "Provision") || strings.Contains(reason, "Resize")
}
