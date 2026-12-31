// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/frans-hub-io/fastcluster/api/v1beta1"
)

var (
	updatingDesc = prometheus.NewDesc("fastcluster_updates_running", "Virtual clusters whose control plane is in an update.", nil, nil)
	stalledDesc  = prometheus.NewDesc("fastcluster_updates_stalled", "Virtual clusters that hold a place because they are not ready after an update.", nil, nil)
	waitingDesc  = prometheus.NewDesc("fastcluster_updates_waiting", "Virtual clusters that wait for a place to be updated.", nil, nil)
	stoppedDesc  = prometheus.NewDesc("fastcluster_updates_stopped", "1 while stalled clusters hold every place, so that no update starts.", nil, nil)
	hourDesc     = prometheus.NewDesc("fastcluster_lifetime_hour_seconds", "How long an hour of a lifetime lasts. Below 3600 a rehearsal deletes clusters early.", nil, nil)
)

// updateMetrics computes the metrics about updates when somebody reads them.
type updateMetrics struct{ *Reconciler }

// hourMetric tells whether the end of clusters is rehearsed.
type hourMetric struct{ *Reconciler }

// Describe implements prometheus.Collector.
func (m hourMetric) Describe(out chan<- *prometheus.Desc) { out <- hourDesc }

// Collect implements prometheus.Collector.
func (m hourMetric) Collect(out chan<- prometheus.Metric) {
	out <- prometheus.MustNewConstMetric(hourDesc, prometheus.GaugeValue, m.hour().Seconds())
}

// Describe implements prometheus.Collector.
func (m updateMetrics) Describe(out chan<- *prometheus.Desc) {
	for _, desc := range []*prometheus.Desc{updatingDesc, stalledDesc, waitingDesc, stoppedDesc} {
		out <- desc
	}
}

// Collect implements prometheus.Collector.
func (m updateMetrics) Collect(out chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	all := &v1beta1.VirtualClusterList{}
	if m.List(ctx, all) != nil {
		return
	}
	m.updates.mu.Lock()
	p := m.count(all.Items, nil)
	m.updates.mu.Unlock()
	stopped := 0
	if p.stopped(m.MaxConcurrentUpdates) {
		stopped = 1
	}
	for desc, value := range map[*prometheus.Desc]int{updatingDesc: p.updating, stalledDesc: p.stalled, waitingDesc: p.waiting, stoppedDesc: stopped} {
		out <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, float64(value))
	}
}
