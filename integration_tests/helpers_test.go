package integrationtests

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"sigs.k8s.io/yaml"
)

// processorBinary is built once for all tests, see TestMain.
var processorBinary string

// platformConfig disables the web admin (:8081) and health check (:8082) servers
// every processor starts by default, so tests bind no fixed port.
const platformConfig = `webAdmin:
  enabled: false
healthCheck:
  enabled: false
logger:
  sinks:
    stdout:
      kind: stdout
  system:
    - level: debug
      sink: stdout
  functions:
    - level: debug
      sink: stdout
`

// TestMain builds the processor once, without cgo: the TVM runtime it would
// otherwise include needs TVM's native libraries. INTEGRATION_PROCESSOR_BIN
// selects an existing binary instead.
func TestMain(m *testing.M) {
	processorBinary = os.Getenv("INTEGRATION_PROCESSOR_BIN")
	buildDir := ""
	if processorBinary == "" {
		var err error
		if buildDir, err = os.MkdirTemp("", "integration-processor-"); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to create build directory: %v\n", err)
			os.Exit(1)
		}
		processorBinary = filepath.Join(buildDir, "processor")
		build := exec.Command("go", "build", "-o", processorBinary, "../cmd/processor")
		build.Env = append(os.Environ(), "CGO_ENABLED=0")
		if output, err := build.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to build the processor: %v\n%s", err, output)
			os.RemoveAll(buildDir)
			os.Exit(1)
		}
	}
	code := m.Run()
	if buildDir != "" {
		os.RemoveAll(buildDir)
	}
	os.Exit(code)
}

// processor is a processor started for one test.
type processor struct {
	URL  string     // base URL of the HTTP trigger, if the function has one
	done chan error // receives the processor's exit status
	log  string
}

// startProcessor runs the processor for a function configuration in
// ./configurations, with every HTTP trigger listening on a free port. It is
// killed, with its children, when the test ends.
func startProcessor(t *testing.T, configFile string, extraEnv ...string) *processor {
	t.Helper()
	dir := t.TempDir()
	port := freePort(t)
	configPath := writeFunctionConfig(t, configFile, port, dir)
	platformPath := filepath.Join(dir, "platform.yaml")
	if err := os.WriteFile(platformPath, []byte(platformConfig), 0o644); err != nil {
		t.Fatalf("Failed to write platform config: %v", err)
	}

	p := &processor{
		URL:  fmt.Sprintf("http://127.0.0.1:%d", port),
		done: make(chan error, 1),
		log:  filepath.Join(dir, "processor.log"),
	}
	logFile, err := os.Create(p.log)
	if err != nil {
		t.Fatalf("Failed to create processor log: %v", err)
	}

	cmd := exec.Command(processorBinary, "--config="+configPath, "--platform-config="+platformPath)
	cmd.Env = append(processorEnv(t), extraEnv...)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Failed to start processor: %v", err)
	}
	go func() {
		p.done <- cmd.Wait()
		logFile.Close()
	}()

	t.Cleanup(func() {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // nolint: errcheck
		if t.Failed() {
			t.Logf("Processor log (last lines):\n%s", tail(p.log, 40))
		}
	})
	return p
}

// waitReady waits until the processor's HTTP trigger accepts requests.
func (p *processor) waitReady(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-p.done:
			t.Fatalf("Processor exited before becoming ready: %v", err)
		default:
		}
		if resp, err := http.Get(p.URL); err == nil {
			resp.Body.Close()
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("Processor did not start within timeout")
}

// writeFunctionConfig copies a function configuration, setting the listen
// address of its HTTP triggers to the given port.
func writeFunctionConfig(t *testing.T, configFile string, port int, dir string) string {
	t.Helper()
	source, err := os.ReadFile(filepath.Join("configurations", configFile))
	if err != nil {
		t.Fatalf("Failed to read %s: %v", configFile, err)
	}
	var config map[string]any
	if err := yaml.Unmarshal(source, &config); err != nil {
		t.Fatalf("Failed to parse %s: %v", configFile, err)
	}
	spec, _ := config["spec"].(map[string]any)
	triggers, _ := spec["triggers"].(map[string]any)
	for _, triggerConfig := range triggers {
		if trigger, ok := triggerConfig.(map[string]any); ok && trigger["kind"] == "http" {
			trigger["url"] = fmt.Sprintf(":%d", port)
		}
	}
	output, err := yaml.Marshal(config)
	if err != nil {
		t.Fatalf("Failed to write %s: %v", configFile, err)
	}
	path := filepath.Join(dir, configFile)
	if err := os.WriteFile(path, output, 0o644); err != nil {
		t.Fatalf("Failed to write %s: %v", configFile, err)
	}
	return path
}

// processorEnv runs the functions in ./functions with the Python interpreter
// given by INTEGRATION_PYTHON, by default ../venv3.10/bin/python3.10.
func processorEnv(t *testing.T) []string {
	t.Helper()
	currentDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("Failed to get current directory: %v", err)
	}
	projectDir := filepath.Dir(currentDir)
	python := os.Getenv("INTEGRATION_PYTHON")
	if python == "" {
		python = filepath.Join(projectDir, "venv3.10", "bin", "python3.10")
	}

	env := os.Environ()
	env = append(env, "PYTHONPATH="+filepath.Join(currentDir, "functions"))
	env = append(env, "NUCLIO_PYTHON_WRAPPER_PATH="+filepath.Join(projectDir, "test", "nuclio-wrapper", "_nuclio_wrapper.py"))
	env = append(env, "NUCLIO_PYTHON_EXE_PATH="+python)
	env = append(env, "PATH="+filepath.Dir(python)+string(os.PathListSeparator)+os.Getenv("PATH"))
	return env
}

// freePort returns a TCP port that is free at the time of the call.
func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Failed to find a free port: %v", err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

// post sends a request to the processor and returns the status and body.
func (p *processor) post(t *testing.T, contentType string, body io.Reader) (int, string) {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	request, err := http.NewRequest(http.MethodPost, p.URL, body)
	if err != nil {
		t.Fatalf("Failed to create request: %v", err)
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("Failed to send request: %v", err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("Failed to read response body: %v", err)
	}
	return response.StatusCode, string(data)
}

func tail(path string, lines int) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return err.Error()
	}
	all := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	return strings.Join(all, "\n")
}
