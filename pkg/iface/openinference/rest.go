/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0

OpenInference Protocol v2 REST API implementation based on:
https://github.com/kserve/open-inference-protocol/blob/main/specification/protocol/inference_rest.md
*/

package openinference

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"go.opentelemetry.io/otel/propagation"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
)

// REST API request/response structures

type RESTInferenceRequest struct {
	ID         string                  `json:"id,omitempty"`
	Parameters map[string]any          `json:"parameters,omitempty"`
	Inputs     []RESTInferInputTensor  `json:"inputs"`
	Outputs    []RESTInferOutputTensor `json:"outputs,omitempty"`
}

// Serialize renders a request as the function's JSON event body. BYTES data given
// as []byte (a scalar) or [][]byte becomes JSON strings: plain text when valid
// UTF-8, otherwise base64 with the "content_type": "base64" tensor parameter.
func Serialize(r *RESTInferenceRequest) ([]byte, error) {
	for i := range r.Inputs {
		input := &r.Inputs[i]
		// floats that came in a binary form are written as floats
		switch data := input.Data.(type) {
		case []float32:
			input.Data = floatElements{narrow: data}
		case []float64:
			input.Data = floatElements{wide: data}
		}
		if input.Datatype != "BYTES" {
			continue
		}
		var elements [][]byte
		scalar := false
		switch data := input.Data.(type) {
		case []byte:
			elements, scalar = [][]byte{data}, true
		case [][]byte:
			elements = data
		default:
			continue
		}
		strs, encoded := bytesToJSONStrings(elements)
		if scalar {
			input.Data = strs[0]
		} else {
			input.Data = strs
		}
		if encoded {
			if input.Parameters == nil {
				input.Parameters = map[string]any{}
			}
			input.Parameters[ContentTypeParameter] = ContentTypeBase64
		}
	}
	return json.Marshal(r)
}

type RESTInferenceResponse struct {
	ModelName    string                  `json:"model_name"`
	ModelVersion string                  `json:"model_version,omitempty"`
	ID           string                  `json:"id,omitempty"`
	Parameters   map[string]any          `json:"parameters,omitempty"`
	Outputs      []RESTInferOutputTensor `json:"outputs"`
}

func decodeJSON(data []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		if err != nil {
			return err
		}
		return fmt.Errorf("expected a single JSON value")
	}
	return nil
}

// Deserialize parses the function's JSON response. Numbers stay json.Number so
// 64-bit integers keep their precision; BYTES elements stay strings, and are
// decoded only when converted for gRPC (see checkOutputTensor).
//
// Python's json module writes non-finite floats as the bare words NaN,
// Infinity and -Infinity, which are not JSON. A response that does not parse
// is read again with those words as the strings that name the values.
func Deserialize(data []byte) (*RESTInferenceResponse, error) {
	var response RESTInferenceResponse
	err := decodeJSON(data, &response)
	if err == nil {
		return &response, nil
	}
	if quoted, found := quoteNonFinite(data); found {
		response = RESTInferenceResponse{}
		if decodeJSON(quoted, &response) == nil {
			return &response, nil
		}
	}
	return nil, err
}

// ErrorResponse is the protocol's REST error body.
type ErrorResponse struct {
	Error string `json:"error"`
}

type RESTInferInputTensor struct {
	Name       string         `json:"name"`
	Shape      []int64        `json:"shape"`
	Datatype   string         `json:"datatype"`
	Parameters map[string]any `json:"parameters,omitempty"`
	Data       any            `json:"data"`
}

// MarshalJSON writes a tensor whose data follow the JSON as bytes (the
// binary data extension) without a data field, as the extension has it.
// Every other tensor is written with its data, null included.
func (t RESTInferInputTensor) MarshalJSON() ([]byte, error) {
	if t.Data == nil {
		if _, binary := t.Parameters["binary_data_size"]; binary {
			return json.Marshal(struct {
				Name       string         `json:"name"`
				Shape      []int64        `json:"shape"`
				Datatype   string         `json:"datatype"`
				Parameters map[string]any `json:"parameters"`
			}{t.Name, t.Shape, t.Datatype, t.Parameters})
		}
	}
	type plain RESTInferInputTensor
	return json.Marshal(plain(t))
}

type RESTInferOutputTensor struct {
	Name       string         `json:"name"`
	Shape      []int64        `json:"shape,omitzero"`
	Datatype   string         `json:"datatype,omitempty"`
	Parameters map[string]any `json:"parameters,omitempty"`
	Data       any            `json:"data,omitempty"`
}

type ServerMetadataResponse struct {
	Name       string   `json:"name"`
	Version    string   `json:"version"`
	Extensions []string `json:"extensions,omitempty"`
}

type ModelMetadataResponse struct {
	Name     string               `json:"name"`
	Versions []string             `json:"versions,omitempty"`
	Platform string               `json:"platform,omitempty"`
	Inputs   []RESTTensorMetadata `json:"inputs,omitempty"`
	Outputs  []RESTTensorMetadata `json:"outputs,omitempty"`
}

type RESTTensorMetadata struct {
	Name     string  `json:"name"`
	Datatype string  `json:"datatype"`
	Shape    []int64 `json:"shape"`
	// Quantization params for int8/uint8 models, in the v2 `parameters` map.
	// Omitted for float models, so their response stays exactly as before.
	Parameters map[string]any `json:"parameters,omitempty"`
}

type ServerLiveResponse struct {
	Live bool `json:"live"`
}

type ServerReadyResponse struct {
	Ready bool `json:"ready"`
}

type ModelReadyResponse struct {
	Ready bool `json:"ready"`
}

// Register REST API handlers
func (oi *openInference) registerRESTHandlers(mux *http.ServeMux) {
	// Health endpoints
	mux.HandleFunc("/v2/health/live", oi.handleServerLive)
	mux.HandleFunc("/v2/health/ready", oi.handleServerReady)

	// Model endpoints
	mux.HandleFunc("/v2/models/", oi.handleModelEndpoints)

	// Metadata endpoints
	mux.HandleFunc("/v2", oi.handleServerMetadata)

	// Anything else: the error body of the protocol, not the plain text of the mux
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		oi.writeError(w, http.StatusNotFound, "Not found")
	})

	oi.logger.Info("REST handlers registered")
}

func (oi *openInference) handleServerLive(w http.ResponseWriter, r *http.Request) {
	response := ServerLiveResponse{Live: true}
	oi.writeJSONResponse(w, http.StatusOK, response)
}

func (oi *openInference) handleServerReady(w http.ResponseWriter, r *http.Request) {
	response := ServerReadyResponse{Ready: true}
	oi.writeJSONResponse(w, http.StatusOK, response)
}

func (oi *openInference) handleModelEndpoints(w http.ResponseWriter, r *http.Request) {
	// Parse URL to determine which endpoint
	// Format: /v2/models/{model_name}/[versions/{version}/][ready|infer|metadata]

	path := r.URL.Path

	// Simple routing based on path suffix. infer/ready validate the {model_name}
	// segment like gRPC ModelReady does, instead of accepting any name.
	if strings.HasSuffix(path, "/ready") || strings.HasSuffix(path, "/infer") {
		if name := modelNameFromPath(path); name != oi.configuration.ModelName {
			oi.writeError(w, http.StatusNotFound, "Model not found")
			return
		}
	}
	if strings.HasSuffix(path, "/ready") {
		oi.handleModelReady(w, r)
	} else if strings.HasSuffix(path, "/infer") {
		oi.handleModelInfer(w, r)
	} else if strings.HasSuffix(path, "/models/"+oi.configuration.ModelName) || strings.HasSuffix(path, "/models/"+oi.configuration.ModelName+"/versions/"+oi.configuration.ModelVersion) {
		oi.handleModelMetadata(w, r)
	} else {
		oi.writeError(w, http.StatusNotFound, "Not found")
	}
}

// modelNameFromPath extracts {model_name} from /v2/models/{model_name}[/versions/{v}]/...
func modelNameFromPath(path string) string {
	const prefix = "/v2/models/"
	if !strings.HasPrefix(path, prefix) {
		return ""
	}
	rest := strings.TrimPrefix(path, prefix)
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		return rest[:i]
	}
	return rest
}

func (oi *openInference) handleServerMetadata(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v2" {
		oi.writeError(w, http.StatusNotFound, "Not found")
		return
	}

	response := ServerMetadataResponse{
		Name:       "digitalhub-serverless",
		Version:    "1.0.0",
		Extensions: []string{},
	}
	oi.writeJSONResponse(w, http.StatusOK, response)
}

// modelTensors returns the signature to advertise: the model's own, when the
// workload can report it, otherwise the one declared in the configuration.
// Workloads that do not implement core.TensorMetadataProvider therefore behave
// exactly as before.
func (oi *openInference) modelTensors() (inputs, outputs []TensorDef) {
	if provider, ok := oi.workload.(core.TensorMetadataProvider); ok {
		if in, out := provider.ModelTensors(); len(in) > 0 || len(out) > 0 {
			return tensorDefs(in), tensorDefs(out)
		}
	}
	return oi.configuration.InputTensors, oi.configuration.OutputTensors
}

func toRESTTensorMetadata(t TensorDef) RESTTensorMetadata {
	m := RESTTensorMetadata{Name: t.Name, Datatype: t.DataType, Shape: t.Shape}
	if len(t.Scale) > 0 {
		m.Parameters = map[string]any{"scale": t.Scale, "zero_point": t.ZeroPoint}
		if t.QuantizedDimension != 0 {
			m.Parameters["quantized_dimension"] = t.QuantizedDimension
		}
	}
	return m
}

func (oi *openInference) handleModelMetadata(w http.ResponseWriter, _ *http.Request) {
	inputTensors, outputTensors := oi.modelTensors()

	inputs := make([]RESTTensorMetadata, len(inputTensors))
	for i, tensor := range inputTensors {
		inputs[i] = toRESTTensorMetadata(tensor)
	}

	outputs := make([]RESTTensorMetadata, len(outputTensors))
	for i, tensor := range outputTensors {
		outputs[i] = toRESTTensorMetadata(tensor)
	}

	response := ModelMetadataResponse{
		Name:     oi.configuration.ModelName,
		Versions: []string{oi.configuration.ModelVersion},
		Platform: oi.platform,
		Inputs:   inputs,
		Outputs:  outputs,
	}
	oi.writeJSONResponse(w, http.StatusOK, response)
}

func (oi *openInference) handleModelReady(w http.ResponseWriter, _ *http.Request) {
	response := ModelReadyResponse{Ready: true}
	oi.writeJSONResponse(w, http.StatusOK, response)
}

func (oi *openInference) handleModelInfer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		oi.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	// The binary data extension appends raw tensors after the JSON header, whose
	// length this header carries (Triton's HTTP client does so by default).
	if r.Header.Get("Inference-Header-Content-Length") != "" {
		oi.writeError(w, http.StatusBadRequest, "the binary data extension is not supported: send tensor data as JSON")
		return
	}

	// Read request body, bounded to the same 512MB the gRPC server accepts so an
	// oversized/unbounded body cannot OOM the pod (io.ReadAll grows in memory).
	r.Body = http.MaxBytesReader(w, r.Body, 512*1024*1024)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		if _, tooLarge := err.(*http.MaxBytesError); tooLarge {
			oi.writeError(w, http.StatusRequestEntityTooLarge, "Request body too large (max 512MB)")
			return
		}
		oi.logger.Warn("Failed to read request body", "error", err)
		oi.writeError(w, http.StatusBadRequest, "Failed to read request")
		return
	}
	defer r.Body.Close()

	// Parse inference request
	var inferRequest RESTInferenceRequest
	if err := decodeJSON(body, &inferRequest); err != nil {
		oi.logger.Warn("Failed to parse inference request", "error", err)
		oi.writeError(w, http.StatusBadRequest, "Invalid request format")
		return
	}

	// A workload that takes tensors gets them packed, without the JSON form.
	if invoker, typed := oi.workload.(core.TensorInvoker); typed {
		oi.inferTypedREST(w, r, invoker, &inferRequest)
		return
	}

	// Reject malformed tensors here, as the gRPC path does, rather than leaving
	// each runtime to fail on them.
	for i := range inferRequest.Inputs {
		input := &inferRequest.Inputs[i]
		if err := checkInputTensor(input); err != nil {
			oi.writeError(w, http.StatusBadRequest, fmt.Sprintf("input[%d] %q: %v", i, input.Name, err))
			return
		}
	}

	body, err = Serialize(&inferRequest)
	if err != nil {
		oi.logger.Warn("Failed to serialize inference request", "error", err)
		oi.writeError(w, http.StatusInternalServerError, "Failed to process request")
		return
	}

	// The workload gets the REST inference request as the body of one event
	inferRequest.Inputs = nil
	response, err := oi.infer(r.Context(), "POST /v2/models/{model}/infer", propagation.HeaderCarrier(r.Header),
		map[string]string{"X-Request-ID": inferRequest.ID}, body, inferRequest.Parameters)
	if err != nil {
		oi.logger.Warn("Failed to process event", "error", err)
		if reason := core.Reason(err); reason != "" {
			w.Header().Set(core.GatewayErrorHeader, reason)
		}
		code, message := inferenceHTTPError(err)
		oi.writeError(w, code, message)
		return
	}

	// An error status keeps the function's own message instead of reshaping
	// its body into an (empty) inference response.
	if code, message, failed := functionError(response); failed {
		oi.writeError(w, code, message)
		return
	}

	inferResponse, err := Deserialize(response.Body)
	if err != nil {
		oi.logger.Warn("Failed to parse function response", "error", err)
		oi.writeError(w, http.StatusInternalServerError, "Invalid function response: "+err.Error())
		return
	}
	// Same checks as the gRPC conversion, so both protocols accept the same
	// responses. The data itself is written back as the function returned it.
	for i := range inferResponse.Outputs {
		output := &inferResponse.Outputs[i]
		if _, err := checkOutputTensor(output, false); err != nil {
			oi.logger.Warn("Invalid function response", "output", output.Name, "error", err)
			oi.writeError(w, http.StatusInternalServerError, fmt.Sprintf("Invalid function response: output %q: %v", output.Name, err))
			return
		}
	}

	// Set model name and version if not present
	if inferResponse.ModelName == "" {
		inferResponse.ModelName = oi.configuration.ModelName
	}
	if inferResponse.ModelVersion == "" {
		inferResponse.ModelVersion = oi.configuration.ModelVersion
	}
	if inferResponse.ID == "" && inferRequest.ID != "" {
		inferResponse.ID = inferRequest.ID
	}

	statusCode := response.StatusCode
	if statusCode == 0 {
		statusCode = http.StatusOK
	}
	oi.writeJSONResponse(w, statusCode, inferResponse)
}

// writeError writes the protocol's JSON error body.
func (oi *openInference) writeError(w http.ResponseWriter, statusCode int, message string) {
	oi.writeJSONResponse(w, statusCode, ErrorResponse{Error: message})
}

func (oi *openInference) writeJSONResponse(w http.ResponseWriter, statusCode int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)

	if err := json.NewEncoder(w).Encode(data); err != nil {
		oi.logger.Warn("Failed to write JSON response", "error", err)
	}
}
