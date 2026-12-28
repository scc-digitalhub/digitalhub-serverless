// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Workload kinds.
const (
	KindPython  = "python"
	KindWorker  = "worker"
	KindServer  = "server"
	KindCommand = "command"
	KindTVM     = "tvm"
)

// Interface kinds.
const (
	InterfaceJob           = "job"
	InterfaceHTTP          = "http"
	InterfaceOpenAI        = "openai"
	InterfaceOpenInference = "openinference"
	InterfaceExtProc       = "extproc"
	InterfaceWebSocket     = "websocket"
	InterfaceRTSP          = "rtsp"
	InterfaceMJPEG         = "mjpeg"
)

// Config is the content of dh-gateway.yaml, version 1, with defaults applied.
type Config struct {
	Version      int         `json:"version"`
	Name         string      `json:"name"`
	Workload     Workload    `json:"workload"`
	Interfaces   []Interface `json:"interfaces"`
	Health       Health      `json:"health"`
	Metrics      Metrics     `json:"metrics"`
	Log          Log         `json:"log"`
	DrainTimeout *Duration   `json:"drainTimeout"`
}

// Workload describes what holds the user logic and how to reach it.
type Workload struct {
	Kind string `json:"kind"`

	// python
	Handler     string `json:"handler"`
	Workers     int    `json:"workers"`
	Concurrency int    `json:"concurrency"`
	Preload     bool   `json:"preload"`

	// worker, server, command
	Command []string `json:"command"`
	Address string   `json:"address"`
	HTTP    string   `json:"http"`
	GRPC    string   `json:"grpc"`

	// tvm
	ModelDir   string `json:"modelDir"`
	NumThreads int    `json:"numThreads"`

	MaxInFlight  *int      `json:"maxInFlight"`
	QueueTimeout *Duration `json:"queueTimeout"`
	Timeout      *Duration `json:"timeout"`
	InitTimeout  *Duration `json:"initTimeout"`
	StallTimeout *Duration `json:"stallTimeout"`
	// AbandonTimeout: zero or absent for never
	AbandonTimeout *Duration  `json:"abandonTimeout"`
	Readiness      *Readiness `json:"readiness"`
	Prepare        *Prepare   `json:"prepare"`
	Restart        string     `json:"restart"`
	AllowRemote    bool       `json:"allowRemote"`
}

// Prepare is the command run once before a managed workload starts.
type Prepare struct {
	Command []string  `json:"command"`
	Timeout *Duration `json:"timeout"`
}

// Readiness holds the checks of the workload gates.
type Readiness struct {
	HTTPGet          string    `json:"httpGet"`
	GRPC             bool      `json:"grpc"`
	TCP              bool      `json:"tcp"`
	Models           []string  `json:"models"`
	Warmup           *Warmup   `json:"warmup"`
	Period           *Duration `json:"period"`
	Timeout          *Duration `json:"timeout"`
	FailureThreshold int       `json:"failureThreshold"`
}

// Warmup is the request sent once per workload start.
type Warmup struct {
	Path        string    `json:"path"`
	Method      string    `json:"method"`
	ContentType string    `json:"contentType"`
	Body        any       `json:"body"`
	Timeout     *Duration `json:"timeout"`
}

// Health configures the health endpoint.
type Health struct {
	Address string `json:"address"`
}

// Metrics configures the optional scrape endpoint.
type Metrics struct {
	Prometheus bool `json:"prometheus"`
}

// Log configures logging.
type Log struct {
	Level     string `json:"level"`
	AccessLog bool   `json:"accessLog"`
}

// Interface is one entry of interfaces: its kind, its name and the
// attributes of its kind, which Decode turns into a typed value.
type Interface struct {
	Kind       string
	Name       string
	attributes json.RawMessage
}

// UnmarshalJSON keeps the whole object for Decode.
func (i *Interface) UnmarshalJSON(data []byte) error {
	var common struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(data, &common); err != nil {
		return err
	}
	i.Kind, i.Name = common.Kind, common.Name
	i.attributes = append(json.RawMessage(nil), data...)
	return nil
}

// Decode fills target, a pointer to the attributes struct of the kind.
func (i Interface) Decode(target any) error {
	return json.Unmarshal(i.attributes, target)
}

// HTTPInterface holds the attributes of an http interface.
type HTTPInterface struct {
	Port        int      `json:"port"`
	MaxBodySize *Size    `json:"maxBodySize"`
	Routes      []string `json:"routes"`
}

// OpenAIInterface holds the attributes of an openai interface.
type OpenAIInterface struct {
	Port        int    `json:"port"`
	Observe     string `json:"observe"`
	Provider    string `json:"provider"`
	MaxBodySize *Size  `json:"maxBodySize"`
}

// JobInterface holds the attributes of a job interface.
type JobInterface struct {
	Timeout   *Duration       `json:"timeout"`
	Input     json.RawMessage `json:"input"`
	InputFile string          `json:"inputFile"`
}

// Duration is a duration written as "500ms", "10s", "1m30s", or "0".
type Duration time.Duration

// UnmarshalJSON parses the string form.
func (d *Duration) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return fmt.Errorf("a duration must be a string such as \"10s\": %s", data)
	}
	if text == "0" {
		*d = 0
		return nil
	}
	parsed, err := time.ParseDuration(text)
	if err != nil || parsed < 0 {
		return fmt.Errorf("invalid duration %q", text)
	}
	*d = Duration(parsed)
	return nil
}

// Or returns the duration, or fallback when d is nil.
func (d *Duration) Or(fallback time.Duration) time.Duration {
	if d == nil {
		return fallback
	}
	return time.Duration(*d)
}

// Size is a number of bytes written as a number or with a suffix: 4Mi, 500k.
type Size int64

var sizeSuffixes = []struct {
	suffix string
	factor int64
}{
	{"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30},
	{"k", 1000}, {"M", 1000 * 1000}, {"G", 1000 * 1000 * 1000},
}

// UnmarshalJSON parses a number or the string form.
func (s *Size) UnmarshalJSON(data []byte) error {
	var number int64
	if err := json.Unmarshal(data, &number); err == nil {
		*s = Size(number)
		return nil
	}
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return fmt.Errorf("invalid size %s", data)
	}
	factor := int64(1)
	for _, candidate := range sizeSuffixes {
		if rest, found := strings.CutSuffix(text, candidate.suffix); found {
			text, factor = rest, candidate.factor
			break
		}
	}
	number, err := strconv.ParseInt(text, 10, 64)
	if err != nil || number < 0 {
		return fmt.Errorf("invalid size %s", data)
	}
	*s = Size(number * factor)
	return nil
}
