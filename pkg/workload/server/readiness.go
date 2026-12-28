// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"google.golang.org/grpc/connectivity"

	pb "github.com/scc-digitalhub/digitalhub-serverless/pkg/proto/inference/v2"
)

// WarmupHeader marks the warm-up request, so that a workload, or what reads
// its logs, can tell it from the request of a user.
const WarmupHeader = "X-DH-Warmup"

// check is one condition of readiness. It returns why the server is not
// ready, or nil.
type check struct {
	name string
	run  func(ctx context.Context) error
}

// dialled is the endpoint whose connection says the server is there: the
// HTTP one, or the gRPC one of a server without HTTP.
func (s *Server) dialled() endpoint {
	if s.http != nil {
		return *s.http
	}
	return *s.grpc
}

// connect opens and closes a connection to the server.
func (s *Server) connect(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, s.opts.Readiness.Timeout)
	defer cancel()
	target := s.dialled()
	conn, err := (&net.Dialer{}).DialContext(ctx, target.network, target.address)
	if err != nil {
		var opErr *net.OpError
		if errors.As(err, &opErr) && opErr.Err != nil {
			return opErr.Err // "connection refused", without the address twice
		}
		return err
	}
	return conn.Close()
}

// newChecks decides what the server must pass: what the configuration asks
// and, for what it leaves out, what the protocol of the interface defines.
func (s *Server) newChecks() ([]check, error) {
	readiness := s.opts.Readiness
	overGRPC := readiness.GRPC || s.http == nil
	if readiness.GRPC && s.grpc == nil {
		return nil, errors.New("readiness.grpc asks the server over gRPC: it needs workload.grpc")
	}
	if readiness.HTTPGet != "" && s.http == nil {
		return nil, errors.New("readiness.httpGet asks the server over HTTP: it needs workload.http")
	}
	var checks []check
	connection := check{name: "connection", run: s.connect}
	if readiness.HTTPGet != "" {
		checks = append(checks, s.httpGet(readiness.HTTPGet))
	}

	switch s.opts.Protocol {
	case ProtocolOpenInference:
		// the protocol has a readiness of its own, for the server and for
		// each model
		switch {
		case readiness.TCP:
			checks = append(checks, connection)
		case overGRPC:
			checks = append(checks, check{name: "ServerReady", run: s.serverReady})
		case readiness.HTTPGet == "":
			checks = append(checks, s.httpGet("/v2/health/ready"))
		}
		for _, model := range readiness.Models {
			if overGRPC {
				checks = append(checks, check{name: "ModelReady " + model, run: func(ctx context.Context) error { return s.modelReady(ctx, model) }})
			} else {
				checks = append(checks, s.httpGet("/v2/models/"+url.PathEscape(model)+"/ready"))
			}
		}

	case ProtocolOpenAI:
		if readiness.GRPC {
			return nil, errors.New("readiness.grpc has no meaning with an openai interface, whose APIs are HTTP: use readiness.httpGet or readiness.models")
		}
		if len(readiness.Models) > 0 {
			if s.http == nil {
				return nil, errors.New("readiness.models asks GET /v1/models: it needs workload.http")
			}
		}
		// The protocol has one route that says the server is there, which
		// lists its models. A server without it is held to a path of its
		// own, or to a connection.
		if len(readiness.Models) > 0 || (s.http != nil && readiness.HTTPGet == "" && !readiness.TCP) {
			checks = append(checks, check{name: "GET /v1/models", run: s.modelsListed})
		}
		if len(checks) == 0 || readiness.TCP {
			checks = append(checks, connection)
		}

	default:
		if len(readiness.Models) > 0 {
			return nil, errors.New("readiness.models needs an openai or an openinference interface, which define how a server lists its models")
		}
		// the port of a processor may be open before its gRPC server serves
		processor := s.opts.Protocol == ProtocolExtProc && s.grpc != nil && readiness.HTTPGet == "" && !readiness.TCP
		if readiness.GRPC || processor {
			checks = append(checks, check{name: "gRPC connection", run: s.grpcConnected})
		}
		if len(checks) == 0 || readiness.TCP {
			checks = append(checks, connection)
		}
	}
	return checks, nil
}

// check runs the checks and returns why the server is not ready, or "".
func (s *Server) check(ctx context.Context) string {
	for _, current := range s.checks {
		checkCtx, cancel := context.WithTimeout(ctx, s.opts.Readiness.Timeout)
		err := current.run(checkCtx)
		cancel()
		if err != nil {
			return current.name + ": " + brief(err)
		}
	}
	return ""
}

// brief is an error without the URL that the name of the check already says.
func brief(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Err != nil {
		err = opErr.Err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "no answer in time"
	}
	return err.Error()
}

func (s *Server) get(ctx context.Context, path string) (*http.Response, error) {
	// the path as it is written, with a query when it has one
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(s.http.base.String(), "/")+path, nil)
	if err != nil {
		return nil, err
	}
	return s.client.Do(request)
}

// httpGet is the check that a path answers 2xx.
func (s *Server) httpGet(path string) check {
	return check{name: "GET " + path, run: func(ctx context.Context) error {
		response, err := s.get(ctx, path)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10)) // nolint: errcheck
		if response.StatusCode < 200 || response.StatusCode > 299 {
			return fmt.Errorf("answered %d", response.StatusCode)
		}
		return nil
	}}
}

// modelsListed is the check of an OpenAI server: GET /v1/models answers 200
// and lists every model of the configuration. When that names none, an answer
// that asks for credentials passes too: the gateway has none to send, and a
// server that protects its API is up.
func (s *Server) modelsListed(ctx context.Context) error {
	response, err := s.get(ctx, "/v1/models")
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10)) // nolint: errcheck
		if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
			if len(s.opts.Readiness.Models) == 0 {
				return nil
			}
			return fmt.Errorf("answered %d: the server wants credentials to list its models, and the gateway has none", response.StatusCode)
		}
		return fmt.Errorf("answered %d", response.StatusCode)
	}
	if len(s.opts.Readiness.Models) == 0 {
		io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10)) // nolint: errcheck
		return nil
	}
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&list); err != nil {
		return errors.New("the answer is not a list of models")
	}
	listed := make(map[string]bool, len(list.Data))
	names := make([]string, 0, len(list.Data))
	for _, model := range list.Data {
		listed[model.ID] = true
		names = append(names, model.ID)
	}
	var missing []string
	for _, model := range s.opts.Readiness.Models {
		if !listed[model] {
			missing = append(missing, model)
		}
	}
	if len(missing) > 0 {
		if len(names) > 8 {
			names = append(names[:8], "...")
		}
		return fmt.Errorf("not listed: %s (listed: %s)", strings.Join(missing, ", "), strings.Join(names, ", "))
	}
	return nil
}

// serverReady is the readiness of the Open Inference protocol over gRPC.
func (s *Server) serverReady(ctx context.Context) error {
	response, err := pb.NewGRPCInferenceServiceClient(s.conn).ServerReady(ctx, &pb.ServerReadyRequest{})
	if err != nil {
		return err
	}
	if !response.GetReady() {
		return errors.New("the server answers that it is not ready")
	}
	return nil
}

func (s *Server) modelReady(ctx context.Context, model string) error {
	response, err := pb.NewGRPCInferenceServiceClient(s.conn).ModelReady(ctx, &pb.ModelReadyRequest{Name: model})
	if err != nil {
		return err
	}
	if !response.GetReady() {
		return errors.New("the server answers that the model is not ready")
	}
	return nil
}

// grpcConnected is the check that the gRPC connection is established.
func (s *Server) grpcConnected(ctx context.Context) error {
	s.conn.Connect()
	for {
		state := s.conn.GetState()
		if state == connectivity.Ready {
			return nil
		}
		if !s.conn.WaitForStateChange(ctx, state) {
			return fmt.Errorf("the connection is %s", strings.ToLower(state.String()))
		}
	}
}

// warmup sends the warm-up request. It returns why the server is not warm,
// or "".
func (s *Server) warmup(ctx context.Context) string {
	warmup := s.opts.Readiness.Warmup
	timeout := warmup.Timeout
	if timeout <= 0 {
		timeout = DefaultWarmupTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	method := warmup.Method
	if method == "" {
		method = http.MethodPost
	}
	name := method + " " + warmup.Path
	// the path may carry a query: it is not escaped again
	target := strings.TrimSuffix(s.http.base.String(), "/") + warmup.Path
	request, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(warmup.Body))
	if err != nil {
		return name + ": " + err.Error()
	}
	if len(warmup.Body) > 0 {
		contentType := warmup.ContentType
		if contentType == "" {
			contentType = "application/json"
		}
		request.Header.Set("Content-Type", contentType)
	}
	request.Header.Set(WarmupHeader, "1")
	response, err := s.client.Do(request)
	if err != nil {
		return name + ": " + brief(err)
	}
	defer response.Body.Close()
	// the whole answer is read: a model that streams is not done at the
	// first byte
	io.Copy(io.Discard, response.Body) // nolint: errcheck
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return fmt.Sprintf("%s: answered %d", name, response.StatusCode)
	}
	return ""
}
