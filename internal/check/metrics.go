package check

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

var waitingDesc = prometheus.NewDesc("ward_checks_waiting", "Open check requests of the repositories with a runner entry that no runner holds a live lease on.", nil, nil)

type waitingCollector struct{ m *Manager }

// Collector returns the gauge ward_checks_waiting, which reads the state store at each scrape.
func (m *Manager) Collector() prometheus.Collector { return waitingCollector{m} }

func (waitingCollector) Describe(ch chan<- *prometheus.Desc) { ch <- waitingDesc }

// Collect sends no sample when the read fails or ends after its time, because a 0 would say that no request waits.
func (c waitingCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	n, err := c.m.store.Waiting(ctx, slices.Collect(maps.Keys(c.m.runners)), c.m.clock.Now())
	if err != nil || ctx.Err() != nil {
		return
	}
	ch <- prometheus.MustNewConstMetric(waitingDesc, prometheus.GaugeValue, float64(n))
}
