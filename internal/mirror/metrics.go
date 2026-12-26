package mirror

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

type metrics struct {
	reg        *prometheus.Registry
	pushes     *prometheus.CounterVec
	hooks      *prometheus.CounterVec
	seeds      *prometheus.CounterVec
	cloneBytes prometheus.Gauge
	overBudget prometheus.Gauge
}

func newMetrics(e *Engine) *metrics {
	m := &metrics{
		reg:        prometheus.NewRegistry(),
		pushes:     prometheus.NewCounterVec(prometheus.CounterOpts{Name: "ward_mirror_pushes_total", Help: "Ref actions by mirror and result."}, []string{"mirror", "result"}),
		hooks:      prometheus.NewCounterVec(prometheus.CounterOpts{Name: "ward_hook_events_total", Help: "Delivered events by result."}, []string{"result"}),
		seeds:      prometheus.NewCounterVec(prometheus.CounterOpts{Name: "ward_mirror_seeds_total", Help: "Seeds by mirror and result."}, []string{"mirror", "result"}),
		cloneBytes: prometheus.NewGauge(prometheus.GaugeOpts{Name: "ward_mirror_clone_bytes", Help: "Bytes of the clone cache."}),
		overBudget: prometheus.NewGauge(prometheus.GaugeOpts{Name: "ward_mirror_disk_over_budget", Help: "1 while the clone cache is over its budget."}),
	}
	m.reg.MustRegister(m.pushes, m.hooks, m.seeds, m.cloneBytes, m.overBudget, &statsCollector{e})
	return m
}

// statsCollector reads the state store at each scrape, so no timer keeps the gauges current.
type statsCollector struct{ e *Engine }

var (
	dirtyDesc   = prometheus.NewDesc("ward_mirror_dirty_refs", "Dirty refs by mirror.", []string{"mirror"}, nil)
	failingDesc = prometheus.NewDesc("ward_mirror_failing_refs", "Failing refs by mirror and class.", []string{"mirror", "class"}, nil)
	lagDesc     = prometheus.NewDesc("ward_mirror_lag_seconds", "Age of the oldest dirty ref by mirror.", []string{"mirror"}, nil)
	readAgeDesc = prometheus.NewDesc("ward_mirror_read_age_seconds", "Time since ward last read the events of a mirrored repository up to the newest event, for the repository where that is longest ago. It counts from the start of the process when no read got there.", nil, nil)
	changeAge   = prometheus.NewDesc("ward_mirror_change_age_seconds", "Age of the oldest known change that is not on its remote, over all mirrors. A reconcile that has not finished counts from its request.", nil, nil)
)

func (*statsCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- dirtyDesc
	ch <- failingDesc
	ch <- lagDesc
	ch <- readAgeDesc
	ch <- changeAge
}

func (c *statsCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	now := c.e.clock.Now()
	age := func(d *prometheus.Desc, since time.Time) {
		v := 0.0
		if !since.IsZero() {
			v = max(now.Sub(since).Seconds(), 0)
		}
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v)
	}
	if c.e.Polls() {
		age(readAgeDesc, c.e.reads.oldest(c.e.repos()))
	}
	// It counts the configured mirrors only, because nothing finishes the work of a mirror that is gone.
	if since, err := c.e.store.OldestChange(ctx, c.e.mirrorNames()); err == nil {
		age(changeAge, since)
	}
	stats, err := c.e.store.Stats(ctx)
	if err != nil {
		return
	}
	for _, s := range stats {
		ch <- prometheus.MustNewConstMetric(dirtyDesc, prometheus.GaugeValue, float64(s.Dirty), s.Mirror)
		for class, n := range s.Failing {
			ch <- prometheus.MustNewConstMetric(failingDesc, prometheus.GaugeValue, float64(n), s.Mirror, string(class))
		}
		lag := 0.0
		if !s.OldestDirty.IsZero() {
			lag = now.Sub(s.OldestDirty).Seconds()
		}
		ch <- prometheus.MustNewConstMetric(lagDesc, prometheus.GaugeValue, lag, s.Mirror)
	}
}
