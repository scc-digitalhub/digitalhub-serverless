// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package behaviour checks the Python handler API as user functions see it:
// what an event looks like, how return values become responses, how failures
// are reported. The expected results are golden files recorded from today's
// processor (-target=processor -update); the gateway must reproduce
// them, apart from the differences listed in README.md.
package behaviour

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/scc-digitalhub/digitalhub-serverless/test/harness"
)

var (
	targetFlag = flag.String("target", string(harness.TargetProcessor), "implementation under test: processor or gateway")
	updateFlag = flag.Bool("update", false, "record the golden files from the target (processor only)")
)

var (
	binary string
	python string
	// goldenMu guards a golden map shared by parallel subtests.
	goldenMu sync.Mutex
)

func TestMain(m *testing.M) {
	flag.Parse()
	if *updateFlag && harness.Target(*targetFlag) != harness.TargetProcessor {
		fmt.Fprintln(os.Stderr, "-update records the reference behaviour: it needs -target=processor")
		os.Exit(2)
	}
	buildDir, err := os.MkdirTemp("", "behaviour-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := 1
	if binary, err = harness.BuildBinary(harness.Target(*targetFlag), buildDir, false); err != nil {
		fmt.Fprintln(os.Stderr, err)
	} else if python, err = harness.ResolvePython(); err != nil {
		fmt.Fprintln(os.Stderr, err)
	} else {
		code = m.Run()
	}
	os.RemoveAll(buildDir)
	os.Exit(code)
}

// start runs a function for one test and stops it when the test ends.
func start(t *testing.T, fn harness.Function) *harness.Instance {
	t.Helper()
	functionsDir, err := filepath.Abs("functions")
	if err != nil {
		t.Fatal(err)
	}
	instance, err := harness.Start(harness.Options{
		Target:       harness.Target(*targetFlag),
		Binary:       binary,
		Python:       python,
		FunctionsDir: functionsDir,
		WorkDir:      t.TempDir(),
		LogLevel:     "debug",
	}, fn)
	if err != nil {
		t.Fatalf("Failed to start the function: %v", err)
	}
	t.Cleanup(func() {
		instance.Stop()
		if t.Failed() {
			t.Logf("Target log (last lines):\n%s", instance.LogTail(40))
		}
	})
	return instance
}

// httpCase is one request and how strictly its response is compared.
type httpCase struct {
	Name        string
	Method      string
	Path        string
	ContentType string
	Headers     map[string]string
	Body        string
	// StatusOnly compares the status code only: the body is an error text
	// that implementations are free to word differently.
	StatusOnly bool
}

// httpRecord is what a client observed.
type httpRecord struct {
	Status      int               `json:"status"`
	ContentType string            `json:"content_type"`
	Headers     map[string]string `json:"headers,omitempty"` // X-Test-* only
	Body        string            `json:"body"`
	BodyBase64  bool              `json:"body_base64,omitempty"`
}

var httpCases = []httpCase{
	// return values
	{Name: "return-str", Path: "/return/str"},
	{Name: "return-empty-str", Path: "/return/empty-str"},
	{Name: "return-bytes", Path: "/return/bytes"},
	{Name: "return-dict", Path: "/return/dict"},
	{Name: "return-list", Path: "/return/list"},
	{Name: "return-tuple", Path: "/return/tuple"},
	{Name: "return-tuple-dict", Path: "/return/tuple-dict"},
	{Name: "return-none", Path: "/return/none"},
	{Name: "return-int", Path: "/return/int"},
	{Name: "return-response", Path: "/return/response"},
	{Name: "return-response-dict", Path: "/return/response-dict"},
	{Name: "return-response-bytes", Path: "/return/response-bytes"},
	{Name: "return-response-defaults", Path: "/return/response-defaults"},
	{Name: "unknown-path", Path: "/nowhere"},
	// failures
	{Name: "raise", Path: "/raise", StatusOnly: true},
	// what the handler sees
	{Name: "context", Path: "/context"},
	{Name: "event-get", Path: "/event?a=1&b=two", Headers: map[string]string{"X-Test-One": "1", "x-test-two": "Two"}},
	{Name: "event-post-text", Method: http.MethodPost, Path: "/event", ContentType: "text/plain", Body: "plain text"},
	{Name: "event-post-no-content-type", Method: http.MethodPost, Path: "/event", Body: `{"a": 1}`},
	{Name: "event-post-json-object", Method: http.MethodPost, Path: "/event", ContentType: "application/json", Body: `{"a": 1, "b": [true, null]}`},
	{Name: "event-post-json-array", Method: http.MethodPost, Path: "/event", ContentType: "application/json", Body: `[1, 2, 3]`},
	{Name: "event-post-json-scalar", Method: http.MethodPost, Path: "/event", ContentType: "application/json", Body: `"text"`},
	{Name: "event-post-json-charset", Method: http.MethodPost, Path: "/event", ContentType: "application/json; charset=utf-8", Body: `{"a": 1}`},
	{Name: "event-post-json-invalid", Method: http.MethodPost, Path: "/event", ContentType: "application/json", Body: `{not json`},
	{Name: "event-post-json-empty", Method: http.MethodPost, Path: "/event", ContentType: "application/json"},
	{Name: "event-post-binary", Method: http.MethodPost, Path: "/event", ContentType: "application/octet-stream", Body: "\x00\x01\xff"},
	{Name: "event-put", Method: http.MethodPut, Path: "/event", ContentType: "text/plain", Body: "put"},
	{Name: "event-delete", Method: http.MethodDelete, Path: "/event"},
}

func TestHTTP(t *testing.T) {
	instance := start(t, harness.Function{Handler: "behaviour:handler", Kind: harness.KindHTTP})
	if err := instance.WaitReady(30 * time.Second); err != nil {
		t.Fatal(err)
	}
	golden := loadGolden[httpRecord](t, "http.json")
	for _, tc := range httpCases {
		t.Run(tc.Name, func(t *testing.T) {
			actual := send(t, instance.URL, tc)
			checkHTTP(t, golden, tc.Name, actual, tc.StatusOnly)
		})
	}
	saveGolden(t, "http.json", golden)
}

func TestHTTPAsyncHandler(t *testing.T) {
	instance := start(t, harness.Function{Handler: "behaviour_async:handler", Kind: harness.KindHTTP})
	if err := instance.WaitReady(30 * time.Second); err != nil {
		t.Fatal(err)
	}
	golden := loadGolden[httpRecord](t, "http_async.json")
	actual := send(t, instance.URL, httpCase{Path: "/async"})
	checkHTTP(t, golden, "async-handler", actual, false)
	saveGolden(t, "http_async.json", golden)
}

// TestHTTPBusy sends a request while the only worker is busy and the wait for
// a worker is shorter than the handler.
func TestHTTPBusy(t *testing.T) {
	instance := start(t, harness.Function{
		Handler:      "behaviour:handler",
		Kind:         harness.KindHTTP,
		Workers:      1,
		QueueTimeout: 200 * time.Millisecond,
	})
	if err := instance.WaitReady(30 * time.Second); err != nil {
		t.Fatal(err)
	}
	slow := make(chan httpRecord, 1)
	go func() {
		slow <- send(t, instance.URL, httpCase{Path: "/slow?ms=2000"})
	}()
	time.Sleep(500 * time.Millisecond)
	rejected := send(t, instance.URL, httpCase{Path: "/return/str"})
	accepted := <-slow

	golden := loadGolden[httpRecord](t, "http_busy.json")
	checkHTTP(t, golden, "rejected-while-busy", rejected, true)
	checkHTTP(t, golden, "slow-request", accepted, false)
	saveGolden(t, "http_busy.json", golden)
}

func send(t *testing.T, baseURL string, tc httpCase) httpRecord {
	t.Helper()
	method := tc.Method
	if method == "" {
		method = http.MethodGet
	}
	request, err := http.NewRequest(method, baseURL+tc.Path, strings.NewReader(tc.Body))
	if err != nil {
		t.Fatal(err)
	}
	if tc.ContentType != "" {
		request.Header.Set("Content-Type", tc.ContentType)
	}
	for name, value := range tc.Headers {
		request.Header[name] = []string{value} // keep the case as written
	}
	client := &http.Client{Timeout: 15 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		t.Errorf("Request failed: %v", err)
		return httpRecord{}
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Errorf("Reading the response failed: %v", err)
	}
	record := httpRecord{
		Status:      response.StatusCode,
		ContentType: response.Header.Get("Content-Type"),
	}
	for name, values := range response.Header {
		if strings.HasPrefix(strings.ToLower(name), "x-test") {
			if record.Headers == nil {
				record.Headers = map[string]string{}
			}
			record.Headers[name] = strings.Join(values, ",")
		}
	}
	if utf8.Valid(body) {
		record.Body = string(body)
	} else {
		record.Body = base64.StdEncoding.EncodeToString(body)
		record.BodyBase64 = true
	}
	return record
}

// gatewayHTTPDifferences are the responses the gateway deliberately does not
// take from today's processor. Each one is explained in README.md.
var gatewayHTTPDifferences = map[string]httpRecord{
	"return-list": {Status: 200, ContentType: "application/json", Body: `[1, "two", {"three": 3}]`},
}

// gatewayJobSucceeds are the jobs that fail under today's processor and
// succeed under the gateway. Each one is explained in README.md.
var gatewayJobSucceeds = map[string]bool{
	"status-201": true,
}

func isGateway() bool {
	return harness.Target(*targetFlag) == harness.TargetGateway
}

func checkHTTP(t *testing.T, golden map[string]httpRecord, name string, actual httpRecord, statusOnly bool) {
	t.Helper()
	if *updateFlag {
		if statusOnly {
			// an error text: keep its first line, the rest names local paths
			actual.Body, _, _ = strings.Cut(actual.Body, "\n")
		}
		golden[name] = actual
		return
	}
	expected, ok := golden[name]
	if !ok {
		t.Fatalf("No golden record for %q: record it with -update", name)
	}
	if difference, differs := gatewayHTTPDifferences[name]; differs && isGateway() {
		expected = difference
	}
	if statusOnly {
		if actual.Status != expected.Status {
			t.Errorf("Status: expected %d, got %d (body %q)", expected.Status, actual.Status, actual.Body)
		}
		return
	}
	if !sameHTTP(expected, actual) {
		t.Errorf("Response mismatch.\nExpected: %+v\nActual:   %+v", expected, actual)
	}
}

// sameHTTP compares two records; JSON bodies are compared as values, so key
// order and spacing do not matter.
func sameHTTP(expected, actual httpRecord) bool {
	if expected.Status != actual.Status || expected.ContentType != actual.ContentType ||
		expected.BodyBase64 != actual.BodyBase64 || !reflect.DeepEqual(expected.Headers, actual.Headers) {
		return false
	}
	if expected.Body == actual.Body {
		return true
	}
	var expectedJSON, actualJSON any
	if json.Unmarshal([]byte(expected.Body), &expectedJSON) != nil || json.Unmarshal([]byte(actual.Body), &actualJSON) != nil {
		return false
	}
	return reflect.DeepEqual(expectedJSON, actualJSON)
}

// jobRecord is the outcome of a job.
type jobRecord struct {
	// ExitCode is recorded for information: only "zero or not" is compared,
	// because the gateway defines its own non-zero codes.
	ExitCode int `json:"exit_code"`
	// Output is what the handler wrote, empty when it did not run.
	Output string `json:"output"`
}

var jobCases = []struct {
	Name    string
	Handler string
}{
	{"ok", "behaviour_job:ok"},
	{"returns-none", "behaviour_job:returns_none"},
	{"raises", "behaviour_job:raises"},
	{"status-500", "behaviour_job:status_500"},
	{"status-201", "behaviour_job:status_201"},
	{"init-fails", "behaviour_job_initfail:handler"},
}

func TestJob(t *testing.T) {
	golden := loadGolden[jobRecord](t, "job.json")
	for _, tc := range jobCases {
		t.Run(tc.Name, func(t *testing.T) {
			t.Parallel()
			outputPath := filepath.Join(t.TempDir(), "job_output.json")
			instance := start(t, harness.Function{
				Handler:  tc.Handler,
				Kind:     harness.KindJob,
				JobInput: `{"text": "job input"}`,
				Env:      []string{"JOB_OUTPUT_FILE=" + outputPath},
			})
			exitCode, err := instance.Wait(90 * time.Second)
			if err != nil {
				t.Fatal(err)
			}
			output, _ := os.ReadFile(outputPath) // missing when the handler did not run
			actual := jobRecord{ExitCode: exitCode, Output: string(output)}

			goldenMu.Lock()
			defer goldenMu.Unlock()
			if *updateFlag {
				golden[tc.Name] = actual
				return
			}
			expected, ok := golden[tc.Name]
			if !ok {
				t.Fatalf("No golden record for %q: record it with -update", tc.Name)
			}
			if gatewayJobSucceeds[tc.Name] && isGateway() {
				expected.ExitCode = 0
			}
			if (expected.ExitCode == 0) != (actual.ExitCode == 0) {
				t.Errorf("Exit code: expected %d, got %d", expected.ExitCode, actual.ExitCode)
			}
			if expected.Output != actual.Output {
				t.Errorf("Handler output mismatch.\nExpected: %s\nActual:   %s", expected.Output, actual.Output)
			}
		})
	}
	// subtests are parallel: save when they are all done
	t.Cleanup(func() { saveGolden(t, "job.json", golden) })
}

func loadGolden[T any](t *testing.T, name string) map[string]T {
	t.Helper()
	records := map[string]T{}
	data, err := os.ReadFile(filepath.Join("testdata", "golden", name))
	if err != nil {
		if *updateFlag && os.IsNotExist(err) {
			return records
		}
		t.Fatalf("Failed to read golden file: %v (record it with -update)", err)
	}
	if err := json.Unmarshal(data, &records); err != nil {
		t.Fatalf("Failed to parse golden file %s: %v", name, err)
	}
	return records
}

func saveGolden[T any](t *testing.T, name string, records map[string]T) {
	t.Helper()
	if !*updateFlag || t.Failed() {
		return
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(records); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("testdata", "golden", name), buffer.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}
