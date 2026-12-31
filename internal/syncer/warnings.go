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
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
	maxWarningLength = 200
	// maxReviews is how many objects are looked at in parallel. A larger one than maxWarningBytes gets no warning.
	maxReviews      = 8
	maxWarningBytes = 256 << 10
)

// review is what the translators say about one object of the virtual cluster.
type review struct {
	object runtime.Object
	// refused are fields of the object, and claims are fields of claims that it will lead to.
	refused, claims []finding
	ignored         []string
}

// finding is a path as the translator wrote it, which can contain text of the developer, and a text that is constant.
type finding struct{ path, text string }

const noVolume = "the volume will not be created"

// inspect asks the translator that builds the host object later. It reads nothing but the object.
func (c Cluster) inspect(object runtime.Object) review {
	r := review{object: object}
	switch o := object.(type) {
	case *corev1.Pod:
		c.inspectPod(&r, "spec", o.Namespace, o.ObjectMeta, o.Spec)
	case *corev1.PodTemplate:
		c.inspectPod(&r, "template.spec", o.Namespace, o.Template.ObjectMeta, o.Template.Spec)
	case *corev1.ReplicationController:
		if o.Spec.Template != nil {
			c.inspectPod(&r, "spec.template.spec", o.Namespace, o.Spec.Template.ObjectMeta, o.Spec.Template.Spec)
		}
	case *appsv1.Deployment:
		c.inspectPod(&r, "spec.template.spec", o.Namespace, o.Spec.Template.ObjectMeta, o.Spec.Template.Spec)
	case *appsv1.ReplicaSet:
		c.inspectPod(&r, "spec.template.spec", o.Namespace, o.Spec.Template.ObjectMeta, o.Spec.Template.Spec)
	case *appsv1.StatefulSet:
		c.inspectPod(&r, "spec.template.spec", o.Namespace, o.Spec.Template.ObjectMeta, o.Spec.Template.Spec)
		for i := range o.Spec.VolumeClaimTemplates {
			_, problems := c.hostClaim(&o.Spec.VolumeClaimTemplates[i])
			r.claims = append(r.claims, findings(fmt.Sprintf("spec.volumeClaimTemplates[%d].spec", i), problems, noVolume)...)
		}
	case *appsv1.DaemonSet:
		c.inspectPod(&r, "spec.template.spec", o.Namespace, o.Spec.Template.ObjectMeta, o.Spec.Template.Spec)
	case *batchv1.Job:
		c.inspectPod(&r, "spec.template.spec", o.Namespace, o.Spec.Template.ObjectMeta, o.Spec.Template.Spec)
	case *batchv1.CronJob:
		c.inspectPod(&r, "spec.jobTemplate.spec.template.spec", o.Namespace, o.Spec.JobTemplate.Spec.Template.ObjectMeta, o.Spec.JobTemplate.Spec.Template.Spec)
	case *corev1.PersistentVolumeClaim:
		_, problems := c.hostClaim(o)
		r.refused = findings("spec", problems, noVolume)
	case *networkingv1.NetworkPolicy:
		_, problems := translate.NetworkPolicy(o, nil, c.options())
		r.refused = findings("spec", problems, "the Pods stay closed for it")
	case *unstructured.Unstructured:
		if c.AppGateway != nil && o.GroupVersionKind() == routeKind {
			r.object = &gatewayv1.HTTPRoute{}
			_, _, problems := translate.HTTPRoute(o, c.options())
			r.refused = findings("spec", problems, "the route gets no address")
		}
	case *corev1.Service:
		if translate.NeedsHostService(o) {
			_, r.ignored = translate.Service(o, c.options())
		}
	}
	return r
}

func (c Cluster) inspectPod(r *review, path, namespace string, from metav1.ObjectMeta, spec corev1.PodSpec) {
	// The syncer translates a Pod after its last gate is gone, and debug containers on their own.
	spec.SchedulingGates, spec.EphemeralContainers = nil, nil
	if prebound(spec) {
		r.refused = append(r.refused, finding{path + ".nodeName", "only the scheduler sets it; the Pod will not start"})
	}
	pod, problems := translate.TranslatePod(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Labels: from.Labels, Annotations: from.Annotations}, Spec: spec}, c.options())
	r.refused = append(r.refused, findings(path, problems, "the Pod will not start")...)
	for i, v := range spec.Volumes {
		if v.Ephemeral != nil && v.Ephemeral.VolumeClaimTemplate != nil {
			_, problems := c.hostClaim(&corev1.PersistentVolumeClaim{Spec: v.Ephemeral.VolumeClaimTemplate.Spec})
			r.claims = append(r.claims, findings(fmt.Sprintf("%s.volumes[%d].ephemeral.volumeClaimTemplate.spec", path, i), problems, noVolume)...)
		}
	}
	if pod != nil {
		if problem := pod.TooLarge(); problem != nil {
			at := strings.TrimSuffix(path, "spec") + problem.Field
			r.refused = append(r.refused, finding{at, problem.Detail + "; the Pod will not start"})
		}
		for _, ignored := range pod.Ignored {
			r.ignored = append(r.ignored, path+strings.TrimPrefix(ignored, "spec"))
		}
	}
}

// findings converts problems whose paths start with spec. path is where that spec is in the object.
func findings(path string, problems field.ErrorList, effect string) (out []finding) {
	for _, p := range problems {
		out = append(out, finding{path + strings.TrimPrefix(p.Field, "spec"), p.Detail + "; " + effect})
	}
	return out
}

// warnings returns field names and fixed texts, and nothing that the object contains. Fields of the whole Pod come first,
// and list indexes are left out when there would be too many lines.
func (r *review) warnings() []string {
	all := slices.Concat(r.refused, r.claims)
	for _, path := range r.ignored {
		all = append(all, finding{path, "has no effect here"})
	}
	slices.SortStableFunc(all, func(a, b finding) int { return cmp.Compare(inContainer(a.path), inContainer(b.path)) })
	lines := func(rename func(string) string) (out []string) {
		for _, f := range all {
			w := shortPath(rename(translate.FieldPath(r.object, f.path)), maxWarningLength-len(f.text)-2) + ": " + f.text
			if !slices.Contains(out, w) {
				out = append(out, w)
			}
		}
		return out
	}
	out := lines(func(path string) string { return path })
	if len(out) > maxWarnings {
		out = lines(translate.AnyIndex)
	}
	if more := len(out) - maxWarnings; more > 0 {
		out = append(out[:maxWarnings], fmt.Sprintf("and %d more fields", more))
	}
	return out
}

func inContainer(path string) int {
	if strings.Contains(path, "ontainers[") {
		return 1
	}
	return 0
}

// shortPath removes names at the front until the path fits.
func shortPath(path string, limit int) string {
	short := path
	for len(short) > limit {
		_, rest, found := strings.Cut(strings.TrimPrefix(short, "..."), ".")
		if !found {
			break
		}
		short = "..." + rest
	}
	return short
}

// Warnings answers admission requests with what the host will refuse. It never denies one: for whatever it cannot read it
// returns an HTTP error, which the API server ignores.
type Warnings struct {
	Cluster Cluster
	// Host has the allowance for egress. Without it the one of Cluster holds.
	Host  client.Reader
	slots chan struct{}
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
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxWarningBytes)).Decode(&in); err != nil || in.Request == nil {
		http.Error(w, "not an AdmissionReview", http.StatusBadRequest)
		return
	}
	object, err := decode(in.Request.Object.Raw)
	if err != nil {
		http.Error(w, "unknown object", http.StatusBadRequest)
		return
	}
	if r.Context().Err() != nil {
		http.Error(w, "nobody waits for the answer", http.StatusServiceUnavailable)
		return
	}
	out := admissionv1.AdmissionReview{TypeMeta: metav1.TypeMeta{APIVersion: admissionv1.SchemeGroupVersion.String(), Kind: "AdmissionReview"}, Response: &admissionv1.AdmissionResponse{UID: in.Request.UID, Allowed: true}}
	out.Response.Warnings = h.warnings(r.Context(), object, in.Request.Namespace)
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

func (h *Warnings) warnings(ctx context.Context, object runtime.Object, namespace string) []string {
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
	cluster := h.Cluster
	if _, ok := object.(*networkingv1.NetworkPolicy); ok && h.Host != nil {
		var err error
		if cluster, err = cluster.withEgress(ctx, h.Host); err != nil {
			return nil
		}
	}
	r := cluster.inspect(object)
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

// refusedFields lists the fields that are refused now, one in a line, with their kind and the number of objects. It also
// reports whether the cluster has routes that the syncer cannot read.
func (g *Guard) refusedFields(ctx context.Context) (refused string, unreadable bool, err error) {
	type entry struct{ kind, path string }
	counts := map[entry]int{}
	cluster, err := g.Cluster.withEgress(ctx, g.Host)
	if err != nil {
		return "", false, err
	}
	lists := map[string]client.ObjectList{
		"Pod": &corev1.PodList{}, "PersistentVolumeClaim": &corev1.PersistentVolumeClaimList{}, "NetworkPolicy": &networkingv1.NetworkPolicyList{},
	}
	for _, list := range lists {
		if err := g.Virtual.List(ctx, list); err != nil {
			return "", false, err
		}
	}
	if g.Cluster.AppGateway != nil {
		// The cache has only the metadata of routes. The kind may be missing or broken, and the other kinds still count.
		routes := &unstructured.UnstructuredList{}
		routes.SetGroupVersionKind(routeKind.GroupVersion().WithKind("HTTPRouteList"))
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		err := g.Virtual.Live.List(ctx, routes)
		if err == nil {
			lists[routeKind.Kind] = routes
		}
		// The operator itself reports a kind that is missing.
		unreadable = g.routesBlocked.Load() || err != nil && !meta.IsNoMatchError(err) && !apierrors.IsNotFound(err)
	}
	for kind, list := range lists {
		if err := meta.EachListItem(list, func(object runtime.Object) error {
			if !waiting(object) {
				return nil
			}
			seen := map[entry]bool{}
			result := cluster.inspect(object)
			for _, f := range result.refused {
				if e := (entry{kind, translate.AnyIndex(translate.FieldPath(result.object, f.path))}); !seen[e] {
					seen[e] = true
					counts[e]++
				}
			}
			return nil
		}); err != nil {
			return "", false, err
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
	return strings.Join(lines, "\n"), unreadable, nil
}
