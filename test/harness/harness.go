// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Package harness starts a Python function under the serverless gateway, for
// the behaviour tests and the benchmarks. It does not depend on the testing
// package: the benchmark command uses it too.
package harness

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"sigs.k8s.io/yaml"
)

// Target is the implementation a function runs under.
type Target string

const (
	// TargetGateway is the serverless gateway (cmd/dhgateway).
	TargetGateway Target = "gateway"
	// TargetDirect is no implementation at all: the client talks straight to
	// the workload. It is the reference for the overhead of pass-through.
	TargetDirect Target = "direct"
	// TargetProxy is a plain reverse proxy (test/bench/plainproxy), the
	// control the benchmarks compare the gateway with. It passes HTTP only.
	TargetProxy Target = "proxy"
)

// Kind is how the function is invoked.
type Kind string

const (
	KindHTTP          Kind = "http"
	KindJob           Kind = "job"
	KindOpenInference Kind = "openinference"
	KindMJPEG         Kind = "mjpeg"
	KindRTSP          Kind = "rtsp"
)

// Function describes the function under test, independently of the target.
type Function struct {
	// Handler is "module:function"; the module is looked up in FunctionsDir.
	Handler string
	Kind    Kind
	// Workers is the number of Python processes. Default 1.
	Workers int
	// Concurrency is the number of calls a process handles at the same time.
	// Default 1.
	Concurrency int
	// Preload loads the function once and forks the workers from the process
	// that holds it.
	Preload bool
	// QueueTimeout is how long a request waits for a free worker before it is
	// rejected. Zero keeps the target's default (10 s).
	QueueTimeout time.Duration
	// JobInput is the body of the job event.
	JobInput string
	// Attributes are the attributes of the interface, for the kinds that have
	// some (openinference, mjpeg, rtsp), with the names of README.md. A sink
	// is written as {"kind": ..., "attributes": {...}}, or with its attributes
	// next to its kind as the configuration has them.
	Attributes map[string]any
	// Env is added to the environment of the function, as "NAME=value".
	Env []string
}

// Options locate what the harness needs. Zero values are resolved by Resolve.
type Options struct {
	Target Target
	// Binary is the target's executable. Build one with BuildBinary.
	Binary string
	// Python is the interpreter that runs the function.
	Python string
	// FunctionsDir holds the function modules.
	FunctionsDir string
	// WorkDir receives the generated configuration and the log. It must exist.
	WorkDir string
	// LogLevel is the target's log level. Default "info".
	LogLevel string
}

// Instance is a running function.
type Instance struct {
	// URL is the base URL of the HTTP interface, empty for a job.
	URL string
	// Done receives the exit error of the target, nil for exit status 0.
	Done <-chan error
	// LogPath is the file that receives the target's output.
	LogPath string

	cmd *exec.Cmd
}

// RepoRoot returns the root of this repository, found from the location of
// this source file.
func RepoRoot() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Dir(filepath.Dir(filepath.Dir(file)))
}

// ResolvePython returns the interpreter to run functions with: DH_TEST_PYTHON,
// else a virtual environment of the repository, else python3 from PATH. The
// gateway needs nothing installed in it; a function needs what it imports.
func ResolvePython() (string, error) {
	if value := os.Getenv("DH_TEST_PYTHON"); value != "" {
		return value, nil
	}
	root := RepoRoot()
	for _, candidate := range []string{
		filepath.Join(root, "venv", "bin", "python"),
		filepath.Join(root, ".venv", "bin", "python"),
	} {
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
	}
	return exec.LookPath("python3")
}

// BuildOptions select how the target's executable is built.
type BuildOptions struct {
	// Name of the executable in the build directory. Default: the target's.
	Name string
	// Strip removes symbols, as the released images do.
	Strip bool
	// CGO builds with cgo, and Tags adds build tags: the H.264 decoder of the
	// RTSP interface needs cgo and the openh264 tag.
	CGO  bool
	Tags []string
}

// BuildBinary builds the target's executable into dir, without cgo, and
// returns its path. DH_TEST_BINARY selects an existing executable instead.
func BuildBinary(target Target, dir string, strip bool) (string, error) {
	return BuildBinaryWith(target, dir, BuildOptions{Strip: strip})
}

// BuildBinaryWith builds the target's executable into dir and returns its
// path. DH_TEST_BINARY selects an existing executable instead, which must
// have been built with what the options ask for.
func BuildBinaryWith(target Target, dir string, opts BuildOptions) (string, error) {
	if existing := os.Getenv("DH_TEST_BINARY"); existing != "" {
		return existing, nil
	}
	var pkg, name string
	switch target {
	case TargetGateway:
		pkg, name = "./cmd/dhgateway", "dhgateway"
	case TargetDirect:
		return "", nil // nothing to build
	case TargetProxy:
		pkg, name = "./test/bench/plainproxy", "plainproxy"
	default:
		return "", fmt.Errorf("unknown target %q", target)
	}
	if opts.Name != "" {
		name = opts.Name
	}
	output := filepath.Join(dir, name)
	args := []string{"build", "-o", output}
	if opts.Strip {
		args = append(args, "-ldflags", "-s -w")
	}
	if len(opts.Tags) > 0 {
		args = append(args, "-tags", strings.Join(opts.Tags, ","))
	}
	args = append(args, pkg)
	build := exec.Command("go", args...)
	build.Dir = RepoRoot()
	cgo := "CGO_ENABLED=0"
	if opts.CGO {
		cgo = "CGO_ENABLED=1"
	}
	build.Env = append(os.Environ(), cgo)
	if out, err := build.CombinedOutput(); err != nil {
		return "", fmt.Errorf("building %s: %w\n%s", pkg, err, out)
	}
	return output, nil
}

// Start runs the function. The caller must call Stop.
func Start(opts Options, fn Function) (*Instance, error) {
	if opts.Binary == "" || opts.Python == "" || opts.FunctionsDir == "" || opts.WorkDir == "" {
		return nil, errors.New("harness: Binary, Python, FunctionsDir and WorkDir are required")
	}
	if fn.Workers <= 0 {
		fn.Workers = 1
	}
	if opts.LogLevel == "" {
		opts.LogLevel = "info"
	}
	switch opts.Target {
	case TargetGateway:
		return startGateway(opts, fn)
	default:
		return nil, fmt.Errorf("unknown target %q", opts.Target)
	}
}

// startGateway writes a dh-gateway.yaml for the function and runs dhgateway.
func startGateway(opts Options, fn Function) (*Instance, error) {
	healthPort, err := freePort()
	if err != nil {
		return nil, err
	}
	workload := map[string]any{"kind": "python", "handler": fn.Handler}
	iface := map[string]any{"kind": string(fn.Kind)}
	instance := &Instance{LogPath: filepath.Join(opts.WorkDir, "target.log")}
	switch fn.Kind {
	case KindHTTP:
		port, err := freePort()
		if err != nil {
			return nil, err
		}
		iface["port"] = port
		instance.URL = fmt.Sprintf("http://127.0.0.1:%d", port)
		workload["workers"] = fn.Workers
		if fn.Concurrency > 1 {
			workload["concurrency"] = fn.Concurrency
		}
		if fn.Preload {
			workload["preload"] = true
		}
		if fn.QueueTimeout > 0 {
			workload["queueTimeout"] = fn.QueueTimeout.String()
		}
	case KindJob:
		if fn.JobInput != "" {
			iface["input"] = fn.JobInput
		}
	case KindOpenInference:
		// the attributes sit next to the kind
		for name, value := range fn.Attributes {
			iface[name] = value
		}
		workload["workers"] = fn.Workers
		if fn.QueueTimeout > 0 {
			workload["queueTimeout"] = fn.QueueTimeout.String()
		}
	case KindMJPEG, KindRTSP:
		// the attributes sit next to the kind, and those of a sink next to
		// its kind
		for name, value := range fn.Attributes {
			iface[name] = value
		}
		if nested, isSink := fn.Attributes["sink"].(map[string]any); isSink {
			sink := map[string]any{"kind": nested["kind"]}
			if attributes, hasAttributes := nested["attributes"].(map[string]any); hasAttributes {
				for name, value := range attributes {
					sink[name] = value
				}
			}
			iface["sink"] = sink
		}
		workload["workers"] = fn.Workers
	default:
		return nil, fmt.Errorf("the gateway does not implement the %s interface yet", fn.Kind)
	}
	config := map[string]any{
		"version":    1,
		"workload":   workload,
		"interfaces": []any{iface},
		"health":     map[string]any{"address": fmt.Sprintf("127.0.0.1:%d", healthPort)},
		"log":        map[string]any{"level": opts.LogLevel},
	}
	configData, err := yaml.Marshal(config)
	if err != nil {
		return nil, err
	}
	configPath := filepath.Join(opts.WorkDir, "dh-gateway.yaml")
	if err := os.WriteFile(configPath, configData, 0o644); err != nil {
		return nil, err
	}
	env := os.Environ()
	env = append(env,
		// the function, and the worker package of this repository
		"PYTHONPATH="+opts.FunctionsDir+string(os.PathListSeparator)+filepath.Join(RepoRoot(), "py"),
		"DH_PYTHON="+opts.Python,
		"PATH="+filepath.Dir(opts.Python)+string(os.PathListSeparator)+os.Getenv("PATH"),
	)
	env = append(env, fn.Env...)
	cmd := exec.Command(opts.Binary, "run", "--config", configPath)
	return instance, instance.run(cmd, env)
}

// run starts cmd in its own process group, with its output in the log file.
func (i *Instance) run(cmd *exec.Cmd, env []string) error {
	logFile, err := os.Create(i.LogPath)
	if err != nil {
		return err
	}
	cmd.Env = env
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		logFile.Close()
		return err
	}
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
		logFile.Close()
	}()
	i.cmd = cmd
	i.Done = done
	return nil
}

// ProcessGroup is the id of the process group of the target and its workers.
func (i *Instance) ProcessGroup() int {
	return i.cmd.Process.Pid
}

// WaitReady waits until the HTTP interface answers a request. The request
// reaches the handler, with path "/".
func (i *Instance) WaitReady(timeout time.Duration) error {
	return i.WaitHTTP(i.URL, timeout)
}

// WaitHTTP waits until a GET of url is answered with a status below 500.
func (i *Instance) WaitHTTP(url string, timeout time.Duration) error {
	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case err := <-i.Done:
			return fmt.Errorf("target exited before becoming ready: %v", err)
		default:
		}
		if response, err := client.Get(url); err == nil {
			response.Body.Close()
			if response.StatusCode < http.StatusInternalServerError {
				return nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("target not ready after %s", timeout)
}

// Wait waits for the target to exit and returns its exit code.
func (i *Instance) Wait(timeout time.Duration) (int, error) {
	select {
	case err := <-i.Done:
		var exitErr *exec.ExitError
		switch {
		case err == nil:
			return 0, nil
		case errors.As(err, &exitErr):
			return exitErr.ExitCode(), nil
		default:
			return -1, err
		}
	case <-time.After(timeout):
		return -1, fmt.Errorf("target still running after %s", timeout)
	}
}

// Stop kills the target and its workers.
func (i *Instance) Stop() {
	if i.cmd != nil && i.cmd.Process != nil {
		syscall.Kill(-i.cmd.Process.Pid, syscall.SIGKILL) // nolint: errcheck
	}
}

// Passthrough describes a workload that already serves the protocol of an
// interface, and the interface to put in front of it.
type Passthrough struct {
	// Interface is "http", "openai", "openinference", "extproc" or "websocket".
	Interface string
	// UpstreamHTTP is the base URL of the workload, UpstreamGRPC its gRPC
	// address (host:port). One of them or both, depending on the interface.
	UpstreamHTTP string
	UpstreamGRPC string
	// Attributes are added to the interface, next to its kind.
	Attributes map[string]any
	// Readiness is workload.readiness of the configuration, when not nil.
	Readiness map[string]any
}

// Front is what a client connects to in order to reach a pass-through
// workload: the gateway or the plain proxy, or with TargetDirect the workload
// itself.
type Front struct {
	HTTP string
	GRPC string
	// Health is the base URL of the health endpoint of the gateway; empty
	// with the other targets.
	Health string

	instance *Instance
}

// StartPassthrough puts the target in front of the workload. The caller must
// call Stop.
func StartPassthrough(opts Options, p Passthrough) (*Front, error) {
	switch opts.Target {
	case TargetDirect:
		return &Front{HTTP: p.UpstreamHTTP, GRPC: p.UpstreamGRPC}, nil
	case TargetGateway:
		return startPassthroughGateway(opts, p)
	case TargetProxy:
		return startPassthroughProxy(opts, p)
	default:
		return nil, fmt.Errorf("unknown target %q", opts.Target)
	}
}

// startPassthroughProxy runs the plain reverse proxy in front of the HTTP side
// of the workload.
func startPassthroughProxy(opts Options, p Passthrough) (*Front, error) {
	if opts.Binary == "" || opts.WorkDir == "" {
		return nil, errors.New("harness: Binary and WorkDir are required")
	}
	if p.UpstreamHTTP == "" || p.UpstreamGRPC != "" {
		return nil, errors.New("harness: the plain proxy passes HTTP only")
	}
	port, err := freePort()
	if err != nil {
		return nil, err
	}
	address := fmt.Sprintf("127.0.0.1:%d", port)
	front := &Front{HTTP: "http://" + address, instance: &Instance{LogPath: filepath.Join(opts.WorkDir, "target.log")}}
	if err := front.instance.run(exec.Command(opts.Binary, "-listen", address, "-to", p.UpstreamHTTP), os.Environ()); err != nil {
		return nil, err
	}
	if err := front.instance.WaitHTTP(front.HTTP, 30*time.Second); err != nil {
		front.Stop()
		return nil, fmt.Errorf("%w\n%s", err, front.instance.LogTail(20))
	}
	return front, nil
}

// startPassthroughGateway writes a dh-gateway.yaml with the workload as an
// external server and runs dhgateway in front of it.
func startPassthroughGateway(opts Options, p Passthrough) (*Front, error) {
	if opts.Binary == "" || opts.WorkDir == "" {
		return nil, errors.New("harness: Binary and WorkDir are required")
	}
	if opts.LogLevel == "" {
		opts.LogLevel = "info"
	}
	healthPort, err := freePort()
	if err != nil {
		return nil, err
	}
	workload := map[string]any{"kind": "server"}
	if p.UpstreamHTTP != "" {
		workload["http"] = p.UpstreamHTTP
	}
	if p.UpstreamGRPC != "" {
		workload["grpc"] = p.UpstreamGRPC
	}
	if p.Readiness != nil {
		workload["readiness"] = p.Readiness
	}
	iface := map[string]any{"kind": p.Interface}
	for name, value := range p.Attributes {
		iface[name] = value
	}
	front := &Front{instance: &Instance{LogPath: filepath.Join(opts.WorkDir, "target.log")}}
	httpPort, err := freePort()
	if err != nil {
		return nil, err
	}
	grpcPort, err := freePort()
	if err != nil {
		return nil, err
	}
	switch p.Interface {
	case "http", "openai":
		iface["port"] = httpPort
		front.HTTP = fmt.Sprintf("http://127.0.0.1:%d", httpPort)
	case "openinference":
		iface["rest_port"], iface["grpc_port"] = httpPort, grpcPort
		iface["enable_rest"] = p.UpstreamHTTP != ""
		_, translated := p.Attributes["translate"]
		iface["enable_grpc"] = p.UpstreamGRPC != "" || translated
		if p.UpstreamHTTP != "" {
			front.HTTP = fmt.Sprintf("http://127.0.0.1:%d", httpPort)
		}
		if iface["enable_grpc"] == true {
			front.GRPC = fmt.Sprintf("127.0.0.1:%d", grpcPort)
		}
	case "extproc":
		iface["port"] = grpcPort
		front.GRPC = fmt.Sprintf("127.0.0.1:%d", grpcPort)
	case "websocket":
		iface["websocket_addr"] = fmt.Sprintf("127.0.0.1:%d", httpPort)
		front.HTTP = fmt.Sprintf("http://127.0.0.1:%d", httpPort)
	default:
		return nil, fmt.Errorf("the gateway has no pass-through for the %s interface", p.Interface)
	}
	config := map[string]any{
		"version":    1,
		"workload":   workload,
		"interfaces": []any{iface},
		"health":     map[string]any{"address": fmt.Sprintf("127.0.0.1:%d", healthPort)},
		"log":        map[string]any{"level": opts.LogLevel},
	}
	configData, err := yaml.Marshal(config)
	if err != nil {
		return nil, err
	}
	configPath := filepath.Join(opts.WorkDir, "dh-gateway.yaml")
	if err := os.WriteFile(configPath, configData, 0o644); err != nil {
		return nil, err
	}
	front.Health = fmt.Sprintf("http://127.0.0.1:%d", healthPort)
	if err := front.instance.run(exec.Command(opts.Binary, "run", "--config", configPath), os.Environ()); err != nil {
		return nil, err
	}
	// the interfaces open when the workload has passed its readiness gates
	if err := front.instance.WaitHTTP(front.Health+"/ready", 30*time.Second); err != nil {
		front.Stop()
		return nil, fmt.Errorf("%w\n%s", err, front.instance.LogTail(20))
	}
	return front, nil
}

// Log returns the last lines of the output of the target; empty with
// TargetDirect.
func (f *Front) Log(lines int) string {
	if f.instance == nil {
		return ""
	}
	return f.instance.LogTail(lines)
}

// ProcessGroup is the process group of the target; ok is false with
// TargetDirect, where there is no process between client and workload.
func (f *Front) ProcessGroup() (pgid int, ok bool) {
	if f.instance == nil {
		return 0, false
	}
	return f.instance.ProcessGroup(), true
}

// Stop stops the target, if there is one.
func (f *Front) Stop() {
	if f.instance != nil {
		f.instance.Stop()
	}
}

// FreePort returns a TCP port that is free at the time of the call.
func FreePort() (int, error) {
	return freePort()
}

// LogTail returns the last lines of the target's output.
func (i *Instance) LogTail(lines int) string {
	data, err := os.ReadFile(i.LogPath)
	if err != nil {
		return err.Error()
	}
	all := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	return strings.Join(all, "\n")
}

func freePort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}
