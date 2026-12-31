// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"regexp"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// No label has a name from the virtual cluster as its value: the developer could create any number of them.
var (
	pausedMetric = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "fastcluster_syncer_paused", Help: "1 while host writes are stopped because the virtual database is not the known one.",
	})
	epochMetric = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "fastcluster_syncer_epoch", Help: "The counter that identifies the state of the virtual database.",
	})
	epochTimeMetric = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "fastcluster_syncer_epoch_timestamp_seconds", Help: "When the virtual database was last found to be the known one.",
	})
	heldMetric = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "fastcluster_syncer_held_objects", Help: "Host objects without a virtual one. The syncer never deletes them on its own.",
	}, []string{"kind"})
	rejectedMetric = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "fastcluster_syncer_pod_refusals_total", Help: "Refused attempts to run a virtual Pod on the host, one for each refused field.",
	}, []string{"reason", "field"})
	delayedMetric = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "fastcluster_syncer_copy_delays_total", Help: "Times that a write to the host had to wait because of the limit for this cluster.",
	}, []string{"kind"})
	writeMetric = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "fastcluster_syncer_host_write_bytes", Help: "Size of the objects that the syncer writes to the host. The host stores the whole object each time.",
		Buckets: prometheus.ExponentialBuckets(4<<10, 4, 5),
	}, []string{"kind"})
	webhookMetric = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "fastcluster_syncer_webhook_duration_seconds", Help: "Time to answer an admission request for a Service.",
		Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10},
	}, []string{"allowed"})

	unsyncedDesc = prometheus.NewDesc("fastcluster_syncer_unsynced_objects", "Virtual objects that are not on the host as they should be.", []string{"kind"}, nil)
	ageDesc      = prometheus.NewDesc("fastcluster_syncer_unsynced_age_seconds", "How long the oldest of them has been in this state.", []string{"kind"}, nil)
	tokenDesc    = prometheus.NewDesc("fastcluster_syncer_token_remaining_seconds", "Remaining life of the ServiceAccount token that ends first.", nil, nil)

	syncState = &state{unsynced: map[string]map[types.NamespacedName]time.Time{}}
)

func init() {
	metrics.Registry.MustRegister(pausedMetric, epochMetric, epochTimeMetric, heldMetric, rejectedMetric, delayedMetric, writeMetric, webhookMetric, syncState)
}

var brackets = regexp.MustCompile(`\[[^\]]*\]`)

// countRefusal counts each field once, without indexes and map keys.
func countRefusal(reason string, problems []*field.Error) {
	fields := map[string]bool{}
	for _, p := range problems {
		fields[brackets.ReplaceAllString(p.Field, "")] = true
	}
	if len(fields) == 0 {
		fields[""] = true
	}
	for name := range fields {
		rejectedMetric.WithLabelValues(reason, name).Inc()
	}
}

// state is what the metrics are computed from when somebody reads them.
type state struct {
	mu       sync.Mutex
	unsynced map[string]map[types.NamespacedName]time.Time
	tokens   *sync.Map
}

// Describe implements prometheus.Collector.
func (s *state) Describe(out chan<- *prometheus.Desc) {
	out <- unsyncedDesc
	out <- ageDesc
	out <- tokenDesc
}

// Collect implements prometheus.Collector.
func (s *state) Collect(out chan<- prometheus.Metric) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for kind, objects := range s.unsynced {
		var age time.Duration
		for _, since := range objects {
			age = max(age, now.Sub(since))
		}
		out <- prometheus.MustNewConstMetric(unsyncedDesc, prometheus.GaugeValue, float64(len(objects)), kind)
		out <- prometheus.MustNewConstMetric(ageDesc, prometheus.GaugeValue, age.Seconds(), kind)
	}
	if s.tokens == nil {
		return
	}
	var first time.Time
	s.tokens.Range(func(_, value any) bool {
		if t := value.(tokenTimes).expires; first.IsZero() || t.Before(first) {
			first = t
		}
		return true
	})
	if !first.IsZero() {
		out <- prometheus.MustNewConstMetric(tokenDesc, prometheus.GaugeValue, first.Sub(now).Seconds())
	}
}

func (s *state) watchTokens(tokens *sync.Map) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens = tokens
}

type unsyncedKey struct{}

// markUnsynced tells tracked that the object is not on the host although Reconcile returns no error.
func markUnsynced(ctx context.Context) {
	if mark, ok := ctx.Value(unsyncedKey{}).(*bool); ok {
		*mark = true
	}
}

// tracked records which objects of a kind are not in step with the host.
func tracked(kind string, inner reconcile.Reconciler) reconcile.Reconciler {
	inner = paced(inner)
	syncState.mu.Lock()
	syncState.unsynced[kind] = map[types.NamespacedName]time.Time{}
	syncState.mu.Unlock()
	return reconcile.Func(func(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
		mark := false
		result, err := inner.Reconcile(context.WithValue(ctx, unsyncedKey{}, &mark), req)
		syncState.mu.Lock()
		defer syncState.mu.Unlock()
		objects := syncState.unsynced[kind]
		if _, known := objects[req.NamespacedName]; err == nil && !mark {
			delete(objects, req.NamespacedName)
		} else if !known {
			objects[req.NamespacedName] = time.Now()
		}
		return result, err
	})
}
