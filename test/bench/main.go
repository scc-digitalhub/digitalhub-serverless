// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Command bench measures a serverless implementation with the scenarios of
// docs/design/serverless-gateway.md, section 8, that run on one machine
// without a cluster. See README.md.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/scc-digitalhub/digitalhub-serverless/test/harness"
)

// Report is the result file.
type Report struct {
	Target    string           `json:"target"`
	Label     string           `json:"label"`
	Started   time.Time        `json:"started"`
	Machine   Machine          `json:"machine"`
	Settings  Settings         `json:"settings"`
	Scenarios []ScenarioResult `json:"scenarios"`
}

// Machine describes where the measurements were taken: results from different
// machines are not comparable.
type Machine struct {
	OS     string `json:"os"`
	Arch   string `json:"arch"`
	CPUs   int    `json:"cpus"`
	Go     string `json:"go"`
	Python string `json:"python,omitempty"`
}

// Settings are the parameters shared by the scenarios.
type Settings struct {
	Duration string `json:"duration"`
	Warmup   string `json:"warmup"`
	LogLevel string `json:"log_level"`
	ModelMB  int    `json:"model_mb"`
	JobRuns  int    `json:"job_runs"`
}

// ScenarioResult holds the measures of one scenario; fields that do not apply
// are omitted.
type ScenarioResult struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Error       string `json:"error,omitempty"`

	Workers     int `json:"workers,omitempty"`
	Concurrency int `json:"concurrency,omitempty"`
	BodyBytes   int `json:"body_bytes,omitempty"`

	Requests       int     `json:"requests,omitempty"`
	Errors         int     `json:"errors,omitempty"`
	RequestsPerSec float64 `json:"requests_per_sec,omitempty"`
	P50Ms          float64 `json:"p50_ms,omitempty"`
	P90Ms          float64 `json:"p90_ms,omitempty"`
	P99Ms          float64 `json:"p99_ms,omitempty"`
	MaxMs          float64 `json:"max_ms,omitempty"`
	// CPUMsPerRequest is the CPU time of the target and its workers, not of
	// the load generator, divided by the number of requests.
	CPUMsPerRequest float64 `json:"cpu_ms_per_request,omitempty"`

	// Streamed responses: time to the first chunk and time between chunks.
	TTFBP50Ms float64 `json:"ttfb_p50_ms,omitempty"`
	TTFBP99Ms float64 `json:"ttfb_p99_ms,omitempty"`
	// First event transit: the time to the first chunk without the time the
	// server held it, which is what the request takes to reach the server
	// and the first chunk to come back.
	FirstEventTransitP50Ms float64 `json:"first_event_transit_p50_ms,omitempty"`
	FirstEventTransitP99Ms float64 `json:"first_event_transit_p99_ms,omitempty"`
	ChunkIntervalMs        float64 `json:"chunk_interval_ms,omitempty"` // what the server emits
	ChunkGapP50Ms          float64 `json:"chunk_gap_p50_ms,omitempty"`  // what the client sees
	ChunkGapP99Ms          float64 `json:"chunk_gap_p99_ms,omitempty"`

	// Media: items the source offered and items that came out processed.
	OfferedPerSec   float64 `json:"offered_per_sec,omitempty"`
	ProcessedPerSec float64 `json:"processed_per_sec,omitempty"`
	// SourceSkipped counts the frames the source could not send in time
	// because the reader was not keeping up.
	SourceSkipped int `json:"source_skipped,omitempty"`
	// Lag is the age of a video frame when its result reaches the sink.
	LagP50Ms float64 `json:"lag_p50_ms,omitempty"`
	LagP99Ms float64 `json:"lag_p99_ms,omitempty"`

	WallSeconds    []float64 `json:"wall_seconds,omitempty"`
	MedianWallSecs float64   `json:"median_wall_seconds,omitempty"`

	RSSMB float64 `json:"rss_mb,omitempty"`
	// PSSMB is the memory with shared pages counted once (Linux).
	PSSMB     float64 `json:"pss_mb,omitempty"`
	Processes int     `json:"processes,omitempty"`

	SizeMB           float64 `json:"size_mb,omitempty"`
	CompressedSizeMB float64 `json:"compressed_size_mb,omitempty"`
	Layers           int     `json:"layers,omitempty"`
}

type runner struct {
	target   harness.Target
	binary   string
	python   string
	workRoot string
	duration time.Duration
	warmup   time.Duration
	logLevel string
	modelMB  int
	jobRuns  int
	images   map[string]string // name -> image reference, for image sizes
	video    string            // H.264 file of the rtsp-video scenario

	h264Binary   string // target built with the H.264 decoder, see videoBinary
	h264BuildErr error
}

// loadScenario is a closed-loop HTTP load against one function.
type loadScenario struct {
	name, description string
	handler           string
	workers           int
	concurrency       int // connections of the client
	perWorker         int // calls a worker handles at the same time; 0 for the default
	contentType       string
	body              []byte
}

func main() {
	target := flag.String("target", string(harness.TargetGateway), "what to measure: gateway; or for the pass-through references direct, or proxy for a plain reverse proxy")
	only := flag.String("scenario", "", "comma-separated scenario names; all when empty")
	duration := flag.Duration("duration", 10*time.Second, "measured time of each load scenario")
	warmup := flag.Duration("warmup", 2*time.Second, "load applied before measuring")
	logLevel := flag.String("log-level", "info", "log level of the target")
	modelMB := flag.Int("model-mb", 500, "memory held by each worker in the idle-rss scenario")
	jobRuns := flag.Int("job-runs", 3, "runs of the job-noop scenario")
	layerImage := flag.String("layer-image", "", "local image reference of the layer image; adds the image-size-layer scenario")
	handlerImage := flag.String("handler-image", "", "local image reference of the full handler image; adds the image-size-handler scenario")
	video := flag.String("video", filepath.Join(harness.RepoRoot(), "test", "bench", "media", "synthetic-720p30.h264"), "H.264 file played by rtsp-video; make it with go run ./test/bench/genvideo")
	label := flag.String("label", "", "name of the result; default <target>-<os>-<arch>")
	out := flag.String("out", "", "result file; default results/<label>.json next to this command")
	flag.Parse()

	if *label == "" {
		*label = fmt.Sprintf("%s-%s-%s", *target, runtime.GOOS, runtime.GOARCH)
	}
	if *out == "" {
		*out = filepath.Join(harness.RepoRoot(), "test", "bench", "results", *label+".json")
	}
	workRoot, err := os.MkdirTemp("", "bench-")
	if err != nil {
		fatal(err)
	}
	defer os.RemoveAll(workRoot)

	// only the gateway runs functions; TargetDirect has nothing to build
	python := ""
	if harness.Target(*target) == harness.TargetGateway {
		if python, err = harness.ResolvePython(); err != nil {
			fatal(err)
		}
	}
	binary, err := harness.BuildBinary(harness.Target(*target), workRoot, true)
	if err != nil {
		fatal(err)
	}
	r := &runner{
		target: harness.Target(*target), binary: binary, python: python, workRoot: workRoot,
		duration: *duration, warmup: *warmup, logLevel: *logLevel, modelMB: *modelMB, jobRuns: *jobRuns,
		images: map[string]string{"layer": *layerImage, "handler": *handlerImage},
		video:  *video,
	}

	report := Report{
		Target:  *target,
		Label:   *label,
		Started: time.Now().UTC().Truncate(time.Second),
		Machine: Machine{OS: runtime.GOOS, Arch: runtime.GOARCH, CPUs: runtime.NumCPU(), Go: runtime.Version(), Python: pythonVersion(python)},
		Settings: Settings{
			Duration: duration.String(), Warmup: warmup.String(), LogLevel: *logLevel, ModelMB: *modelMB, JobRuns: *jobRuns,
		},
	}

	jsonBody, _ := json.Marshal(map[string]any{"id": 1, "text": strings.Repeat("x", 980)})
	// function scenarios run a Python function under the target; pass-through
	// scenarios put the target in front of a mock server of this command, and
	// those over plain HTTP also run behind the plain proxy
	function := []harness.Target{harness.TargetGateway}
	passthrough := []harness.Target{harness.TargetDirect, harness.TargetGateway}
	passthroughHTTP := []harness.Target{harness.TargetDirect, harness.TargetProxy, harness.TargetGateway}
	scenarios := []struct {
		name    string
		targets []harness.Target
		run     func() ScenarioResult
	}{
		{"http-echo-1k", function, func() ScenarioResult {
			return r.load(loadScenario{
				name: "http-echo-1k", description: "POST 1 KB, handler returns the body as bytes",
				handler: "bench:echo", workers: 2, concurrency: 8,
				contentType: "application/octet-stream", body: bytes.Repeat([]byte{'a'}, 1024),
			})
		}},
		{"http-echo-1m", function, func() ScenarioResult {
			return r.load(loadScenario{
				name: "http-echo-1m", description: "POST 1 MB, handler returns the body as bytes",
				handler: "bench:echo", workers: 2, concurrency: 8,
				contentType: "application/octet-stream", body: bytes.Repeat([]byte{'a'}, 1024*1024),
			})
		}},
		{"http-json-1k", function, func() ScenarioResult {
			return r.load(loadScenario{
				name: "http-json-1k", description: "POST 1 KB of JSON, decoded for the handler, returned in a JSON object",
				handler: "bench:json_echo", workers: 2, concurrency: 8,
				contentType: "application/json", body: jsonBody,
			})
		}},
		{"http-async-io", function, func() ScenarioResult {
			return r.load(loadScenario{
				name: "http-async-io", description: "async handler awaiting 100 ms of simulated I/O",
				handler: "bench_async:handler", workers: 2, concurrency: 64,
			})
		}},
		{"http-async-io-c32", function, func() ScenarioResult {
			return r.load(loadScenario{
				name: "http-async-io-c32", description: "async handler awaiting 100 ms of simulated I/O, each worker handling 32 calls at the same time",
				handler: "bench_async:handler", workers: 2, concurrency: 64, perWorker: 32,
			})
		}},
		{"openinference-rest", function, func() ScenarioResult { return r.openInference(false) }},
		{"openinference-grpc", function, func() ScenarioResult { return r.openInference(true) }},
		{"mjpeg-720p30", function, r.mjpeg},
		{"rtsp-audio", function, r.rtspAudio},
		{"rtsp-video", function, r.rtspVideo},
		{"job-noop", function, r.jobNoop},
		{"idle-rss", function, func() ScenarioResult { return r.idleRSS(false) }},
		{"idle-rss-preload", function, func() ScenarioResult { return r.idleRSS(true) }},
		{"binary-size", function, r.binarySize},
		{"image-size-layer", function, func() ScenarioResult { return r.imageSize("layer") }},
		{"image-size-handler", function, func() ScenarioResult { return r.imageSize("handler") }},

		{"pt-http-echo-1k", passthroughHTTP, func() ScenarioResult { return r.passthroughEcho("pt-http-echo-1k", 1024) }},
		{"pt-http-echo-1m", passthroughHTTP, func() ScenarioResult { return r.passthroughEcho("pt-http-echo-1m", 1024*1024) }},
		{"pt-http-stream", passthroughHTTP, r.passthroughHTTPStream},
		{"openai-chat-stream-1", passthroughHTTP, func() ScenarioResult { return r.openAIStream(1) }},
		{"openai-chat-stream-200", passthroughHTTP, func() ScenarioResult { return r.openAIStream(200) }},
		{"openai-chat-image-5m", passthroughHTTP, func() ScenarioResult { return r.openAIImage(true) }},
		// only the gateway reads bodies: without it this is the scenario above
		{"openai-chat-image-5m-route", function, func() ScenarioResult { return r.openAIImage(false) }},
		{"pt-openinference-rest", passthrough, func() ScenarioResult { return r.passthroughInference(false) }},
		{"pt-openinference-grpc", passthrough, func() ScenarioResult { return r.passthroughInference(true) }},
		{"extproc-phases", passthrough, r.extProc},
		{"pt-websocket-echo", passthrough, r.webSocketEcho},
	}

	selected := map[string]bool{}
	for _, name := range strings.Split(*only, ",") {
		if name = strings.TrimSpace(name); name != "" {
			selected[name] = true
		}
	}
	for _, scenario := range scenarios {
		if len(selected) > 0 && !selected[scenario.name] {
			continue
		}
		if !slices.Contains(scenario.targets, r.target) {
			if selected[scenario.name] {
				fmt.Fprintf(os.Stderr, "skipping %s: it does not apply to target %s\n", scenario.name, r.target)
			}
			continue
		}
		if image, isImage := strings.CutPrefix(scenario.name, "image-size-"); isImage && r.images[image] == "" {
			continue // no image given
		}
		fmt.Fprintf(os.Stderr, "running %s...\n", scenario.name)
		result := scenario.run()
		if result.Error != "" {
			fmt.Fprintf(os.Stderr, "  failed: %s\n", result.Error)
		}
		report.Scenarios = append(report.Scenarios, result)
	}

	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		fatal(err)
	}
	if err := os.WriteFile(*out, append(data, '\n'), 0o644); err != nil {
		fatal(err)
	}
	printTable(report)
	fmt.Fprintf(os.Stderr, "written %s\n", *out)
	for _, result := range report.Scenarios {
		if result.Error != "" {
			os.Exit(1)
		}
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}

func pythonVersion(python string) string {
	if python == "" {
		return ""
	}
	out, err := exec.Command(python, "--version").CombinedOutput()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(strings.TrimPrefix(string(out), "Python "))
}

func (r *runner) start(name string, fn harness.Function) (*harness.Instance, error) {
	return r.startWith(r.binary, name, fn)
}

func (r *runner) startWith(binary, name string, fn harness.Function) (*harness.Instance, error) {
	workDir := filepath.Join(r.workRoot, name)
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return nil, err
	}
	return harness.Start(harness.Options{
		Target:       r.target,
		Binary:       binary,
		Python:       r.python,
		FunctionsDir: filepath.Join(harness.RepoRoot(), "test", "bench", "functions"),
		WorkDir:      workDir,
		LogLevel:     r.logLevel,
	}, fn)
}

// load runs a closed loop of `concurrency` clients, each sending the next
// request as soon as the previous one is answered.
func (r *runner) load(s loadScenario) ScenarioResult {
	result := ScenarioResult{
		Name: s.name, Description: s.description,
		Workers: s.workers, Concurrency: s.concurrency, BodyBytes: len(s.body),
	}
	instance, err := r.start(s.name, harness.Function{Handler: s.handler, Kind: harness.KindHTTP, Workers: s.workers, Concurrency: s.perWorker})
	if err != nil {
		result.Error = err.Error()
		return result
	}
	defer instance.Stop()
	if err := instance.WaitReady(60 * time.Second); err != nil {
		result.Error = err.Error() + "\n" + instance.LogTail(20)
		return result
	}

	client := newClient(s.concurrency)
	method := http.MethodGet
	if len(s.body) > 0 {
		method = http.MethodPost
	}
	r.closedLoop(&result, s.concurrency, instance.ProcessGroup(), true, func() bool {
		return sendOne(client, method, instance.URL, s.contentType, s.body)
	})
	if result.Error != "" {
		result.Error += "\n" + instance.LogTail(20)
	}
	return result
}

func newClient(connections int) *http.Client {
	return &http.Client{
		Timeout:   120 * time.Second,
		Transport: &http.Transport{MaxIdleConns: connections, MaxIdleConnsPerHost: connections},
	}
}

// closedLoop runs `concurrency` clients, each calling request again as soon
// as the previous call returns, and fills the load measures of result with
// the calls answered inside the measured window. request reports success.
// pgid is the process group whose CPU time is charged to the calls, when
// hasGroup is true.
//
// It returns the measured window.
func (r *runner) closedLoop(result *ScenarioResult, concurrency int, pgid int, hasGroup bool, request func() bool) (measureFrom, stopAt time.Time) {
	measureFrom = time.Now().Add(r.warmup)
	stopAt = measureFrom.Add(r.duration)

	var (
		mu        sync.Mutex
		latencies []time.Duration
		failures  int
		wg        sync.WaitGroup
	)
	for range concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var local []time.Duration
			localFailures := 0
			for {
				begin := time.Now()
				if !begin.Before(stopAt) {
					break
				}
				ok := request()
				end := time.Now()
				// count the calls answered inside the measured window
				if end.Before(measureFrom) || end.After(stopAt) {
					continue
				}
				if ok {
					local = append(local, end.Sub(begin))
				} else {
					localFailures++
				}
			}
			mu.Lock()
			latencies = append(latencies, local...)
			failures += localFailures
			mu.Unlock()
		}()
	}

	var before, after procStats
	var errBefore, errAfter error
	time.Sleep(time.Until(measureFrom))
	if hasGroup {
		before, errBefore = groupStats(pgid)
	}
	time.Sleep(time.Until(stopAt))
	if hasGroup {
		after, errAfter = groupStats(pgid)
	}
	wg.Wait()

	result.Requests = len(latencies)
	result.Errors = failures
	if len(latencies) == 0 {
		result.Error = "no successful request"
		return measureFrom, stopAt
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	result.RequestsPerSec = round(float64(len(latencies))/r.duration.Seconds(), 1)
	result.P50Ms = percentileMs(latencies, 0.50)
	result.P90Ms = percentileMs(latencies, 0.90)
	result.P99Ms = percentileMs(latencies, 0.99)
	result.MaxMs = round(float64(latencies[len(latencies)-1])/float64(time.Millisecond), 3)
	if hasGroup && errBefore == nil && errAfter == nil {
		result.CPUMsPerRequest = round((after.cpuSeconds-before.cpuSeconds)*1000/float64(len(latencies)+failures), 3)
	}
	return measureFrom, stopAt
}

func sendOne(client *http.Client, method, url, contentType string, body []byte) bool {
	request, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		return false
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	response, err := client.Do(request)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		return false
	}
	return response.StatusCode == http.StatusOK
}

// jobNoop measures the time from starting the target to its exit, for a job
// whose handler does nothing.
func (r *runner) jobNoop() ScenarioResult {
	result := ScenarioResult{Name: "job-noop", Description: "wall time from start to exit of a job whose handler does nothing"}
	for run := range r.jobRuns {
		begin := time.Now()
		instance, err := r.start(fmt.Sprintf("job-noop-%d", run), harness.Function{Handler: "bench:noop", Kind: harness.KindJob})
		if err != nil {
			result.Error = err.Error()
			return result
		}
		exitCode, err := instance.Wait(120 * time.Second)
		elapsed := time.Since(begin)
		instance.Stop()
		if err != nil || exitCode != 0 {
			result.Error = fmt.Sprintf("job exit code %d, error %v\n%s", exitCode, err, instance.LogTail(20))
			return result
		}
		result.WallSeconds = append(result.WallSeconds, round(elapsed.Seconds(), 3))
	}
	sorted := append([]float64(nil), result.WallSeconds...)
	sort.Float64s(sorted)
	result.MedianWallSecs = sorted[len(sorted)/2]
	return result
}

// idleRSS measures the memory of an idle service whose workers each hold a
// model allocated in init_context.
func (r *runner) idleRSS(preload bool) ScenarioResult {
	result := ScenarioResult{
		Name:        "idle-rss",
		Description: fmt.Sprintf("resident memory of an idle service, each worker holding %d MB allocated in init_context", r.modelMB),
		Workers:     2,
	}
	if preload {
		result.Name = "idle-rss-preload"
		result.Description = fmt.Sprintf("the same with preload: %d MB allocated once, in the process the workers are forked from", r.modelMB)
	}
	instance, err := r.start(result.Name, harness.Function{
		Handler: "bench_model:handler", Kind: harness.KindHTTP, Workers: 2, Preload: preload,
		Env: []string{fmt.Sprintf("BENCH_MODEL_MB=%d", r.modelMB)},
	})
	if err != nil {
		result.Error = err.Error()
		return result
	}
	defer instance.Stop()
	if err := instance.WaitReady(120 * time.Second); err != nil {
		result.Error = err.Error() + "\n" + instance.LogTail(20)
		return result
	}
	time.Sleep(3 * time.Second)
	stats, err := groupStats(instance.ProcessGroup())
	if err != nil {
		result.Error = err.Error()
		return result
	}
	result.RSSMB = round(float64(stats.rssBytes)/(1024*1024), 1)
	result.PSSMB = round(float64(stats.pssBytes)/(1024*1024), 1)
	result.Processes = stats.processes
	return result
}

func (r *runner) binarySize() ScenarioResult {
	result := ScenarioResult{Name: "binary-size", Description: "size of the executable, built without cgo, symbols stripped"}
	info, err := os.Stat(r.binary)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	result.SizeMB = round(float64(info.Size())/(1024*1024), 1)
	return result
}

func percentileMs(sorted []time.Duration, p float64) float64 {
	index := int(p*float64(len(sorted))+0.5) - 1
	if index < 0 {
		index = 0
	}
	if index >= len(sorted) {
		index = len(sorted) - 1
	}
	return round(float64(sorted[index])/float64(time.Millisecond), 3)
}

func round(value float64, digits int) float64 {
	scale := 1.0
	for range digits {
		scale *= 10
	}
	return float64(int64(value*scale+0.5)) / scale
}

func printTable(report Report) {
	fmt.Printf("\n%s on %s/%s, %d CPUs", report.Label, report.Machine.OS, report.Machine.Arch, report.Machine.CPUs)
	if report.Machine.Python != "" {
		fmt.Printf(", Python %s", report.Machine.Python)
	}
	fmt.Print("\n\n")
	fmt.Println("| Scenario | Result |")
	fmt.Println("|---|---|")
	for _, s := range report.Scenarios {
		var cell string
		switch {
		case s.Error != "":
			cell = "failed: " + strings.SplitN(s.Error, "\n", 2)[0]
		case s.ChunkIntervalMs > 0:
			cell = fmt.Sprintf("%.1f streams/s, first chunk p50 %.2f ms, p99 %.2f ms, in transit p50 %.2f ms, p99 %.2f ms; chunk gap p50 %.2f ms, p99 %.2f ms (sent every %.0f ms); %d errors",
				s.RequestsPerSec, s.TTFBP50Ms, s.TTFBP99Ms, s.FirstEventTransitP50Ms, s.FirstEventTransitP99Ms, s.ChunkGapP50Ms, s.ChunkGapP99Ms, s.ChunkIntervalMs, s.Errors)
		case s.OfferedPerSec > 0:
			cell = fmt.Sprintf("%.1f/s processed of %.1f/s offered, %d skipped at the source, %.3f CPU ms each",
				s.ProcessedPerSec, s.OfferedPerSec, s.SourceSkipped, s.CPUMsPerRequest)
			if s.LagP50Ms > 0 {
				cell += fmt.Sprintf(", frame age p50 %.0f ms, p99 %.0f ms", s.LagP50Ms, s.LagP99Ms)
			}
		case s.Requests > 0:
			cell = fmt.Sprintf("%.1f req/s, p50 %.2f ms, p99 %.2f ms, %d errors", s.RequestsPerSec, s.P50Ms, s.P99Ms, s.Errors)
			if s.CPUMsPerRequest > 0 {
				cell += fmt.Sprintf(", %.3f CPU ms/req", s.CPUMsPerRequest)
			}
		case len(s.WallSeconds) > 0:
			cell = fmt.Sprintf("median %.2f s over %d runs", s.MedianWallSecs, len(s.WallSeconds))
		case s.RSSMB > 0:
			cell = fmt.Sprintf("%.0f MB in %d processes", s.RSSMB, s.Processes)
			if s.PSSMB > 0 {
				cell += fmt.Sprintf(" (%.0f MB with shared pages counted once)", s.PSSMB)
			}
		case s.CompressedSizeMB > 0:
			cell = fmt.Sprintf("%.1f MB, %.1f MB compressed, %d layers", s.SizeMB, s.CompressedSizeMB, s.Layers)
		case s.SizeMB > 0:
			cell = fmt.Sprintf("%.1f MB", s.SizeMB)
		}
		fmt.Printf("| %s | %s |\n", s.Name, cell)
	}
}
