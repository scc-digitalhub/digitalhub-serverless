// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package obs

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func passAll(g *Gates) {
	g.Set(GatePrepared, GateSkipped, "")
	g.Set(GateStarted, GatePassed, "")
	g.Set(GateInitialized, GatePassed, "")
	g.Set(GateWarm, GateSkipped, "")
	g.Set(GateListening, GatePassed, "")
}

func TestGatesBecomeReadyWhenAllPass(t *testing.T) {
	var log bytes.Buffer
	gates := NewGates(NewLogger(&log, "info"))
	if gates.Ready() || gates.Started() || !gates.Live() {
		t.Fatal("New gates must be live, not ready, not started")
	}
	gates.Set(GatePrepared, GateSkipped, "")
	gates.Set(GateStarted, GatePassed, "")
	gates.Set(GateInitialized, GatePending, "init_context running in 1 of 2 workers")
	gates.Set(GateWarm, GateSkipped, "")
	gates.Set(GateListening, GateWaiting, "")
	status := gates.Status()
	if status.Ready || status.Phase != "starting" || status.Gates[2].Detail == "" || status.Gates[2].For == "" {
		t.Errorf("Unexpected status while initializing: %+v", status)
	}
	gates.Set(GateInitialized, GatePassed, "")
	gates.Set(GateListening, GatePassed, "")
	if !gates.Ready() || !gates.Started() || gates.Status().Phase != "ready" {
		t.Errorf("Expected ready: %+v", gates.Status())
	}
	if !strings.Contains(log.String(), `"gate":"workload.initialized","state":"passed"`) {
		t.Errorf("Expected a log line for the gate change, got:\n%s", log.String())
	}
}

func TestGatesKeepStartedWhenReadinessIsLost(t *testing.T) {
	gates := NewGates(nil)
	passAll(gates)
	gates.Set(GateInitialized, GateFailed, "no worker is ready")
	if gates.Ready() || !gates.Started() || gates.Status().Phase != "not ready" {
		t.Errorf("Unexpected status: %+v", gates.Status())
	}
	gates.Set(GateInitialized, GatePassed, "")
	gates.Drain()
	if gates.Ready() || gates.Status().Phase != "draining" {
		t.Errorf("Expected not ready while draining: %+v", gates.Status())
	}
	gates.Kill("restart budget exceeded")
	if gates.Live() {
		t.Error("Expected not live")
	}
}

func TestHealthEndpoints(t *testing.T) {
	gates := NewGates(nil)
	server := NewHealthServer(gates)
	if err := server.Start("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer server.Stop()

	get := func(path string) (int, Status) {
		response, err := http.Get("http://" + server.Address + path)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var status Status
		if err := json.NewDecoder(response.Body).Decode(&status); err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, status
	}
	if code, status := get("/ready"); code != http.StatusServiceUnavailable || status.Ready || len(status.Gates) != 5 {
		t.Errorf("/ready before the gates pass: %d %+v", code, status)
	}
	if code, _ := get("/startup"); code != http.StatusServiceUnavailable {
		t.Errorf("/startup before the gates pass: %d", code)
	}
	if code, _ := get("/live"); code != http.StatusOK {
		t.Errorf("/live: %d", code)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := Check(ctx, server.Address, "/ready"); err == nil {
		t.Error("Expected the health check to fail before the gates pass")
	}
	passAll(gates)
	if code, status := get("/ready"); code != http.StatusOK || !status.Ready {
		t.Errorf("/ready after the gates pass: %d %+v", code, status)
	}
	if err := Check(ctx, server.Address, "/ready"); err != nil {
		t.Errorf("Expected the health check to pass: %v", err)
	}
	gates.Set(GateInitialized, GateFailed, "")
	if code, _ := get("/ready"); code != http.StatusServiceUnavailable {
		t.Errorf("/ready after a gate failed: %d", code)
	}
	if code, _ := get("/startup"); code != http.StatusOK {
		t.Errorf("/startup stays passed: %d", code)
	}
}

func TestTheLifeOfTheWorkloadIsMeasured(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	gates := NewGates(nil)
	now := time.Now()
	gates.now = func() time.Time { return now }
	metrics, err := NewWorkloadMetrics("python", gates, sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	if err != nil {
		t.Fatal(err)
	}
	read := func() map[string]float64 {
		var collected metricdata.ResourceMetrics
		if err := reader.Collect(context.Background(), &collected); err != nil {
			t.Fatal(err)
		}
		values := map[string]float64{}
		for _, scope := range collected.ScopeMetrics {
			for _, m := range scope.Metrics {
				switch data := m.Data.(type) {
				case metricdata.Gauge[int64]:
					values[m.Name] = float64(data.DataPoints[0].Value)
				case metricdata.Sum[int64]:
					values[m.Name] = float64(data.DataPoints[0].Value)
				case metricdata.Histogram[float64]:
					for _, point := range data.DataPoints {
						gate, _ := point.Attributes.Value("dh.gate")
						values[m.Name+" "+gate.AsString()] = point.Sum
						if point.Count != 1 {
							t.Errorf("%s: %d values", gate.AsString(), point.Count)
						}
					}
				}
			}
		}
		return values
	}
	if values := read(); values["dh.workload.ready"] != 0 {
		t.Errorf("Ready before any gate passed: %v", values)
	}
	gates.Set(GateInitialized, GatePending, "")
	now = now.Add(3 * time.Second)
	passAll(gates)
	metrics.Restarted()
	metrics.Abandoned()
	// lost and back again: that is no start
	gates.Set(GateInitialized, GatePending, "")
	now = now.Add(time.Second)
	gates.Set(GateInitialized, GatePassed, "")
	values := read()
	if values["dh.workload.ready"] != 1 || values["dh.workload.restarts"] != 1 || values["dh.workload.abandoned"] != 1 ||
		values["dh.workload.startup.duration "+GateInitialized] != 3 {
		t.Errorf("Unexpected metrics: %v", values)
	}
	if _, skipped := values["dh.workload.startup.duration "+GateWarm]; skipped {
		t.Error("A gate that was skipped took no time")
	}
	gates.Drain()
	if values := read(); values["dh.workload.ready"] != 0 {
		t.Errorf("Ready while draining: %v", values)
	}
}
