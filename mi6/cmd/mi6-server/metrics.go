package main

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type relayMetrics struct {
	connections, rejected, handshakeFailures prometheus.Counter
	inFrames, inBytes, outFrames, outBytes   prometheus.Counter
	droppedForwards                          prometheus.Counter
	gzipCompressed, gzipRaw, gzipFailed      prometheus.Counter
	gzipSeconds, gzipSavedBytes              prometheus.Counter
}

func newMetricsServer(connections chan struct{}) (*relayMetrics, *http.Server) {
	registry := prometheus.NewRegistry()
	factory := promauto.With(registry)
	registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	counter := func(name, help string) prometheus.Counter {
		return factory.NewCounter(prometheus.CounterOpts{Namespace: "mi6", Name: name, Help: help})
	}
	factory.NewGaugeFunc(prometheus.GaugeOpts{
		Namespace: "mi6", Name: "active_connections", Help: "Admitted connections currently occupying a relay connection slot, including handshakes.",
	}, func() float64 { return float64(len(connections)) })
	gzipAttempts := factory.NewCounterVec(prometheus.CounterOpts{
		Namespace: "mi6", Name: "gzip_attempts_total", Help: "Outgoing gzip attempts by outcome. Small frames and peers without gzip are excluded.",
	}, []string{"outcome"})
	metrics := &relayMetrics{
		connections:       counter("connections_total", "TCP connections accepted, including those rejected at capacity."),
		rejected:          counter("connections_rejected_total", "Accepted connections rejected at capacity."),
		handshakeFailures: counter("handshake_failures_total", "Failed relay handshakes."),
		inFrames:          counter("received_frames_total", "Data frames received for relay forwarding."),
		inBytes:           counter("received_payload_bytes_total", "Uncompressed payload bytes received for relay forwarding."),
		outFrames:         counter("forwarded_frames_total", "Data frames successfully sent to recipients."),
		outBytes:          counter("forwarded_payload_bytes_total", "Uncompressed payload bytes successfully sent to recipients."),
		droppedForwards:   counter("dropped_forwards_total", "Recipient forwards skipped because the recipient write queue was full."),
		gzipCompressed:    gzipAttempts.WithLabelValues("compressed"),
		gzipRaw:           gzipAttempts.WithLabelValues("raw"),
		gzipFailed:        gzipAttempts.WithLabelValues("error"),
		gzipSeconds:       counter("gzip_duration_seconds_total", "Cumulative elapsed time spent in outgoing gzip attempts."),
		gzipSavedBytes:    counter("gzip_saved_bytes_total", "Bytes saved by outgoing gzip attempts compared with raw framing."),
	}
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{
		MaxRequestsInFlight: 2,
	}))
	return metrics, &http.Server{
		Handler: mux, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second,
		IdleTimeout: 15 * time.Second, MaxHeaderBytes: 16 << 10,
	}
}

func (m *relayMetrics) observeGzip(elapsed time.Duration, saved int, failed bool) {
	m.gzipSeconds.Add(elapsed.Seconds())
	switch {
	case failed:
		m.gzipFailed.Inc()
	case saved > 0:
		m.gzipCompressed.Inc()
		m.gzipSavedBytes.Add(float64(saved))
	default:
		m.gzipRaw.Inc()
	}
}
