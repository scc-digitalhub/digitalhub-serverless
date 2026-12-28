// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package serving

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

func TestTheMostSpecificTemplateNamesARequest(t *testing.T) {
	routes, err := NewRoutes([]string{"/items/{id}", "/items/last", "/files/{path...}", "/static/", "/{$}"})
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"/items/7": "/items/{id}", "/items/7?q=1": "/items/{id}", "/items/last": "/items/last", "/items/a%2Fb": "/items/{id}",
		"/files/a/b/c": "/files/{path...}", "/static/x/y": "/static/", "/": "/",
		"/items": "", "/items/7/parts": "",
		// not below the template, and not redirected there
		"/static": "", "//static": "", "/static/": "/static/", "/static//x": "/static/", "/other": "",
		// a path that is not in its clean form is named after the one it is
		"//items/7": "/items/{id}", "/items/../items/7": "/items/{id}",
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost, "BREW"} {
			if got := routes.Match(httptest.NewRequest(method, "http://host"+path, nil)); got != want {
				t.Errorf("%s %s is %q, expected %q", method, path, got, want)
			}
		}
	}
	// a template of the path with its final slash alone
	exact, err := NewRoutes([]string{"/static/{$}", "/a/{x}/{$}", "/{$}"})
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"/static": "", "//static": "", "/static/": "/static/", "/static/x": "",
		"/a/b": "", "/a/b/": "/a/{x}/", "/a/b%2F": "", "/": "/",
	} {
		if got := exact.Match(httptest.NewRequest("GET", "http://host"+path, nil)); got != want {
			t.Errorf("%s is %q, expected %q", path, got, want)
		}
	}
	none, err := NewRoutes(nil)
	if err != nil || none.Match(httptest.NewRequest("GET", "/", nil)) != "" {
		t.Errorf("Without templates nothing matches: %v", err)
	}
	for _, template := range []string{"items", "GET /items", "/items/{id", "/{a}{b}", "/{x...}/y"} {
		if _, err := NewRoutes([]string{"/fine", template}); err == nil || err.(*RouteError).Index != 1 {
			t.Errorf("%q: %v", template, err)
		}
	}
	if Operation("GET", "") != "GET" || Operation("GET", "/items/{id}") != "GET /items/{id}" {
		t.Error("A request is named by its method, with its route when it has one")
	}
}

// points returns the attributes of the points of each histogram, and the
// value of the gauge of active requests.
func collect(t *testing.T, reader *sdkmetric.ManualReader) (map[string][]string, int64) {
	t.Helper()
	var collected metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &collected); err != nil {
		t.Fatal(err)
	}
	points, active := map[string][]string{}, int64(0)
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			switch data := m.Data.(type) {
			case metricdata.Histogram[float64]:
				for _, point := range data.DataPoints {
					var parts []string
					for _, kv := range point.Attributes.ToSlice() {
						parts = append(parts, string(kv.Key)+"="+kv.Value.Emit())
					}
					points[m.Name+" "+m.Unit] = append(points[m.Name+" "+m.Unit], strings.Join(parts, " "))
				}
			case metricdata.Histogram[int64]:
				for _, point := range data.DataPoints {
					points[m.Name] = append(points[m.Name], time.Duration(point.Sum).String())
				}
			case metricdata.Sum[int64]:
				for _, point := range data.DataPoints {
					active += point.Value
				}
			}
		}
	}
	return points, active
}

func TestAHandlerIsMeasured(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	metrics, err := NewHTTPMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	if err != nil {
		t.Fatal(err)
	}
	handler := metrics.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // nolint: errcheck
		if r.URL.Path == "/cut" {
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(http.StatusTeapot)
		io.WriteString(w, "abc") // nolint: errcheck
	}), func(*http.Request) string { return "/x/{y}" })
	server := httptest.NewServer(handler)
	defer server.Close()
	response, err := http.Post(server.URL+"/x/1", "text/plain", strings.NewReader("12345"))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	server.Close() // waits for the handler to return
	points, active := collect(t, reader)
	if got := strings.Join(points["http.server.request.duration s"], "|"); got != "http.request.method=POST http.response.status_code=418 http.route=/x/{y}" {
		t.Errorf("The duration: %q", got)
	}
	if strings.Join(points["http.server.request.body.size"], "") != "5ns" || strings.Join(points["http.server.response.body.size"], "") != "3ns" {
		t.Errorf("The sizes: %v", points)
	}
	if active != 0 {
		t.Errorf("%d requests are active", active)
	}
	// an answer that is cut is over too
	func() {
		defer func() { recover() }() // nolint: errcheck
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/cut", nil))
	}()
	if _, active := collect(t, reader); active != 0 {
		t.Errorf("%d requests are active after one was cut", active)
	}
}

func TestGRPCCallsAreMeasured(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	options, err := GRPCMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(options...)
	healthpb.RegisterHealthServer(server, health.NewServer())
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go server.Serve(listener) // nolint: errcheck
	defer server.Stop()
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := healthpb.NewHealthClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := client.Check(ctx, &healthpb.HealthCheckRequest{}); err != nil {
		t.Fatal(err)
	}
	client.Check(ctx, &healthpb.HealthCheckRequest{Service: "unknown"}) // nolint: errcheck
	watching, stop := context.WithCancel(ctx)
	watch, err := client.Watch(watching, &healthpb.HealthCheckRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := watch.Recv(); err != nil {
		t.Fatal(err)
	}
	stop()
	// what the server does not have: gRPC alone would tell no interceptor
	for _, method := range []string{"/grpc.health.v1.Health/Invented", "/invented.Service/Method"} {
		err := conn.Invoke(ctx, method, &healthpb.HealthCheckRequest{}, &healthpb.HealthCheckResponse{})
		if status.Code(err) != codes.Unimplemented {
			t.Errorf("%s: %v", method, err)
		}
	}
	server.GracefulStop()
	points, _ := collect(t, reader)
	if count := len(points["rpc.server.duration ms"]); count != 4 {
		t.Errorf("%d time series: %v", count, points)
	}
	got := strings.Join(points["rpc.server.duration ms"], "|")
	for _, want := range []string{
		"rpc.grpc.status_code=0 rpc.method=Check rpc.service=grpc.health.v1.Health rpc.system=grpc",
		"rpc.grpc.status_code=5 rpc.method=Check",
		"rpc.grpc.status_code=1 rpc.method=Watch",
		"rpc.grpc.status_code=12 rpc.method=_OTHER rpc.service=_OTHER",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("No %q in %q", want, got)
		}
	}
}
