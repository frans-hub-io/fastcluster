// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/frans-hub-io/fastcluster/internal/names"
	"github.com/frans-hub-io/fastcluster/internal/translate"
)

const (
	maxWarnings      = 8
	maxWarningLength = 120
	// maxReviews is how many objects are looked at in parallel. One of them can have several megabytes.
	maxReviews = 8
)

// review is what the translators say about one object of the virtual cluster.
type review struct {
	object runtime.Object
	// refused and ignored are paths of the object as the translator wrote them. They can contain text of the developer.
	refused, ignored []string
	effect           string // What a refusal means for the object.
}

// inspect asks the translator that builds the host object later. It reads nothing but the object.
func (c Cluster) inspect(object runtime.Object) review {
	r := review{object: object}
	switch o := object.(type) {
	case *corev1.Pod:
		c.inspectPod(&r, "spec", o.Namespace, o.Spec)
	case *corev1.PodTemplate:
		c.inspectPod(&r, "template.spec", o.Namespace, o.Template.Spec)
	case *corev1.ReplicationController:
		if o.Spec.Template != nil {
			c.inspectPod(&r, "spec.template.spec", o.Namespace, o.Spec.Template.Spec)
		}
	case *appsv1.Deployment:
		c.inspectPod(&r, "spec.template.spec", o.Namespace, o.Spec.Template.Spec)
	case *appsv1.ReplicaSet:
		c.inspectPod(&r, "spec.template.spec", o.Namespace, o.Spec.Template.Spec)
	case *appsv1.StatefulSet:
		c.inspectPod(&r, "spec.template.spec", o.Namespace, o.Spec.Template.Spec)
	case *appsv1.DaemonSet:
		c.inspectPod(&r, "spec.template.spec", o.Namespace, o.Spec.Template.Spec)
	case *batchv1.Job:
		c.inspectPod(&r, "spec.template.spec", o.Namespace, o.Spec.Template.Spec)
	case *batchv1.CronJob:
		c.inspectPod(&r, "spec.jobTemplate.spec.template.spec", o.Namespace, o.Spec.JobTemplate.Spec.Template.Spec)
	case *corev1.PersistentVolumeClaim:
		_, problems := c.hostClaim(o)
		r.refuse("spec", problems, "the volume will not be created")
	case *networkingv1.NetworkPolicy:
		_, problems := translate.NetworkPolicy(o, nil, c.options())
		r.refuse("spec", problems, "the Pods stay closed for this peer")
	case *unstructured.Unstructured:
		if c.AppGateway != nil && o.GroupVersionKind() == routeKind {
			r.object = &gatewayv1.HTTPRoute{}
			_, _, problems := translate.HTTPRoute(o, c.options())
			r.refuse("spec", problems, "the route gets no address")
		}
	case *corev1.Service:
		if translate.NeedsHostService(o) {
			_, r.ignored = translate.Service(o, c.options())
		}
	}
	return r
}

func (c Cluster) inspectPod(r *review, path, namespace string, spec corev1.PodSpec) {
	// The syncer translates a Pod after its last gate is gone, and debug containers on their own.
	spec.SchedulingGates, spec.EphemeralContainers = nil, nil
	if prebound(spec) {
		r.refuse(path, field.ErrorList{field.Forbidden(field.NewPath("spec", "nodeName"), "")}, "")
	}
	pod, problems := translate.TranslatePod(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace}, Spec: spec}, c.options())
	r.refuse(path, problems, "the Pod will not start")
	if pod != nil {
		for _, ignored := range pod.Ignored {
			r.ignored = append(r.ignored, path+strings.TrimPrefix(ignored, "spec"))
		}
	}
}

// refuse adds problems whose paths start with spec. path is where that spec is in the object.
func (r *review) refuse(path string, problems field.ErrorList, effect string) {
	r.effect = effect
	for _, p := range problems {
		r.refused = append(r.refused, path+strings.TrimPrefix(p.Field, "spec"))
	}
}

// warnings returns field names and fixed texts, and nothing that the object contains.
func (r *review) warnings() []string {
	var out []string
	add := func(paths []string, text string) {
		for _, path := range paths {
			w := translate.FieldPath(r.object, path) + ": " + text
			for len(w) > maxWarningLength {
				_, rest, _ := strings.Cut(strings.TrimPrefix(w, "..."), ".")
				w = "..." + rest
			}
			if !slices.Contains(out, w) {
				out = append(out, w)
			}
		}
	}
	add(r.refused, "not available here; "+r.effect)
	add(r.ignored, "has no effect here")
	if more := len(out) - maxWarnings; more > 0 {
		out = append(out[:maxWarnings], fmt.Sprintf("and %d more fields", more))
	}
	return out
}

// Warnings answers admission requests with what the host will refuse. It never denies one: for whatever it cannot read it
// returns an HTTP error, which the API server ignores.
type Warnings struct {
	Cluster Cluster
	slots   chan struct{}
}

// NewWarnings returns the handler.
func NewWarnings(c Cluster) *Warnings {
	return &Warnings{Cluster: c, slots: make(chan struct{}, maxReviews)}
}

// ServeHTTP implements http.Handler.
func (h *Warnings) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	in := admissionv1.AdmissionReview{}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxReviewBytes)).Decode(&in); err != nil || in.Request == nil {
		http.Error(w, "not an AdmissionReview", http.StatusBadRequest)
		return
	}
	object, err := decode(in.Request.Object.Raw)
	if err != nil {
		http.Error(w, "unknown object", http.StatusBadRequest)
		return
	}
	out := admissionv1.AdmissionReview{TypeMeta: metav1.TypeMeta{APIVersion: admissionv1.SchemeGroupVersion.String(), Kind: "AdmissionReview"}, Response: &admissionv1.AdmissionResponse{UID: in.Request.UID, Allowed: true}}
	out.Response.Warnings = h.warnings(object, in.Request.Namespace)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// decode reads every kind of Kubernetes with its type, and an HTTPRoute without one, as the syncer does.
func decode(raw []byte) (runtime.Object, error) {
	object, kind, err := clientgoscheme.Codecs.UniversalDeserializer().Decode(raw, nil, nil)
	if kind == nil || *kind != routeKind {
		return object, err
	}
	route := &unstructured.Unstructured{}
	return route, route.UnmarshalJSON(raw)
}

func (h *Warnings) warnings(object runtime.Object, namespace string) []string {
	if _, ok := object.(*networkingv1.Ingress); ok {
		if h.Cluster.AppGateway != nil {
			return []string{"spec: an Ingress has no effect here; use an HTTPRoute"}
		}
		return []string{"spec: an Ingress has no effect here"}
	}
	if o, err := meta.Accessor(object); err == nil {
		o.SetNamespace(namespace)
	}
	if accepted(object) {
		return nil
	}
	r := h.Cluster.inspect(object)
	return r.warnings()
}

// accepted reports whether a Pod or a claim has passed the translator already. The syncer adds its finalizer after that
// and before it writes to the host, and never translates the object from the beginning again.
func accepted(object runtime.Object) bool {
	switch o := object.(type) {
	case *corev1.Pod:
		return slices.Contains(o.Finalizers, Finalizer) || terminal(o)
	case *corev1.PersistentVolumeClaim:
		return slices.Contains(o.Finalizers, Finalizer)
	}
	return false
}

// waiting reports whether the syncer refuses an object as long as it stays as it is.
func waiting(object runtime.Object) bool {
	if o, err := meta.Accessor(object); err != nil || !o.GetDeletionTimestamp().IsZero() || accepted(object) {
		return false
	}
	pod, ok := object.(*corev1.Pod)
	return !ok || !prebound(pod.Spec) && len(pod.Spec.SchedulingGates) == 0
}

// refusedFields lists the fields that are refused now, one in a line, with their kind and the number of objects.
func (g *Guard) refusedFields(ctx context.Context) (string, error) {
	type entry struct{ kind, path string }
	counts := map[entry]int{}
	lists := map[string]client.ObjectList{
		"Pod": &corev1.PodList{}, "PersistentVolumeClaim": &corev1.PersistentVolumeClaimList{}, "NetworkPolicy": &networkingv1.NetworkPolicyList{},
	}
	for _, list := range lists {
		if err := g.Virtual.List(ctx, list); err != nil {
			return "", err
		}
	}
	if g.Cluster.AppGateway != nil {
		// The cache has only the metadata of routes. The kind may not be there yet.
		routes := &unstructured.UnstructuredList{}
		routes.SetGroupVersionKind(routeKind.GroupVersion().WithKind("HTTPRouteList"))
		if err := g.Virtual.Live.List(ctx, routes); ignoreMissingKind(err) != nil {
			return "", err
		}
		lists[routeKind.Kind] = routes
	}
	for kind, list := range lists {
		if err := meta.EachListItem(list, func(object runtime.Object) error {
			if !waiting(object) {
				return nil
			}
			seen := map[entry]bool{}
			result := g.Cluster.inspect(object)
			for _, path := range result.refused {
				if e := (entry{kind, translate.AnyIndex(translate.FieldPath(result.object, path))}); !seen[e] {
					seen[e] = true
					counts[e]++
				}
			}
			return nil
		}); err != nil {
			return "", err
		}
	}
	entries := make([]entry, 0, len(counts))
	for e := range counts {
		entries = append(entries, e)
	}
	slices.SortFunc(entries, func(a, b entry) int {
		return cmp.Or(cmp.Compare(counts[b], counts[a]), cmp.Compare(a.kind, b.kind), cmp.Compare(a.path, b.path))
	})
	var lines []string
	for _, e := range entries[:min(len(entries), names.MaxRefused)] {
		lines = append(lines, fmt.Sprintf("%s %d %s", e.kind, counts[e], e.path))
	}
	return strings.Join(lines, "\n"), nil
}
