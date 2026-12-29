// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	pausedMetric = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "fastcluster_syncer_paused", Help: "1 while host writes are stopped because the virtual database is not the known one.",
	})
	heldMetric = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "fastcluster_syncer_held_objects", Help: "Host objects without a virtual one. The syncer never deletes them on its own.",
	}, []string{"kind"})
	rejectedMetric = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "fastcluster_syncer_pod_refusals_total", Help: "Refused attempts to run a virtual Pod on the host.",
	}, []string{"reason"})
)

func init() { metrics.Registry.MustRegister(pausedMetric, heldMetric, rejectedMetric) }
