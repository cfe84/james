package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMetricsEndpoint(t *testing.T) {
	connections := make(chan struct{}, 2)
	metrics, server := newMetricsServer(connections)
	connections <- struct{}{}
	metrics.connections.Inc()
	metrics.inBytes.Add(1024)
	metrics.droppedForwards.Inc()
	metrics.observeGzip(250*time.Millisecond, 512, false)
	metrics.observeGzip(250*time.Millisecond, 0, false)
	metrics.observeGzip(500*time.Millisecond, 0, true)
	reply := httptest.NewRecorder()
	server.Handler.ServeHTTP(reply, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if reply.Code != http.StatusOK {
		t.Fatalf("scrape status = %d", reply.Code)
	}
	for _, metric := range []string{
		"mi6_connections_total 1", "mi6_active_connections 1",
		"mi6_received_payload_bytes_total 1024", "mi6_dropped_forwards_total 1",
		`mi6_gzip_attempts_total{outcome="compressed"} 1`,
		`mi6_gzip_attempts_total{outcome="raw"} 1`,
		`mi6_gzip_attempts_total{outcome="error"} 1`,
		"mi6_gzip_duration_seconds_total 1", "mi6_gzip_saved_bytes_total 512",
		"go_goroutines ", "go_memstats_alloc_bytes_total ",
	} {
		if !strings.Contains(reply.Body.String(), metric) {
			t.Errorf("scrape missing %q", metric)
		}
	}
	reply = httptest.NewRecorder()
	server.Handler.ServeHTTP(reply, httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil))
	if reply.Code != http.StatusNotFound {
		t.Fatalf("unexpected debug endpoint status = %d", reply.Code)
	}
}
