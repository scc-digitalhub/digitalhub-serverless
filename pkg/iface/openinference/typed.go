/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

package openinference

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"net/http"
	"reflect"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	"github.com/scc-digitalhub/digitalhub-serverless/pkg/iface/serving"
	pb "github.com/scc-digitalhub/digitalhub-serverless/pkg/proto/inference/v2"
)

// The typed path serves a workload that takes tensors as they are
// (core.TensorInvoker, which the in-process TVM workload implements). A
// request reaches it without the JSON form of the protocol as an event: raw
// tensor contents of gRPC are handed over untouched, typed contents and the
// JSON data of REST are packed once.

// inferTyped serves a gRPC inference with a workload that takes tensors.
func (s *grpcInferenceServer) inferTyped(ctx context.Context, invoker core.TensorInvoker, req *pb.ModelInferRequest) (*pb.ModelInferResponse, error) {
	oi := s.trigger
	raw := len(req.RawInputContents) > 0
	if raw && len(req.RawInputContents) != len(req.Inputs) {
		return nil, status.Errorf(codes.InvalidArgument, "raw_input_contents has %d entries for %d inputs",
			len(req.RawInputContents), len(req.Inputs))
	}
	request := &core.InferRequest{
		ID: req.Id, ModelName: oi.configuration.ModelName, ModelVersion: oi.configuration.ModelVersion,
		Inputs: make([]core.Tensor, len(req.Inputs)),
	}
	for i, input := range req.Inputs {
		tensor := core.Tensor{Name: input.Name, Datatype: input.Datatype, Shape: input.Shape}
		if raw {
			if input.Contents != nil {
				return nil, status.Errorf(codes.InvalidArgument, "input[%d] %q: contents and raw_input_contents are mutually exclusive", i, input.Name)
			}
			// the bytes of the request, as they are
			tensor.Raw = req.RawInputContents[i]
		} else {
			packed, err := contentsToRaw(input.Datatype, input.Contents)
			if err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "input[%d] %q: %v", i, input.Name, err)
			}
			tensor.Raw = packed
		}
		// The same checks as on the way to a function: the workload gets whole
		// tensors of a datatype of the protocol, whatever it checks itself.
		if err := checkPacked(input.Datatype, input.Shape, tensor.Raw); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "input[%d] %q: %v", i, input.Name, err)
		}
		request.Inputs[i] = tensor
	}
	for _, output := range req.Outputs {
		request.Outputs = append(request.Outputs, output.Name)
	}

	var response *core.InferResponse
	err := oi.pipeline.Stream(ctx, oi.call("inference.GRPCInferenceService/ModelInfer", grpcCarrier(ctx)),
		func(ctx context.Context) (int, error) {
			var err error
			response, err = invoker.Infer(ctx, request)
			return 0, err
		})
	if err != nil {
		oi.logger.Warn("Failed to process inference", "error", err)
		if reason := core.Reason(err); reason != "" {
			grpc.SetTrailer(ctx, metadata.Pairs(strings.ToLower(core.GatewayErrorHeader), reason)) // nolint: errcheck
		}
		return nil, inferenceGRPCError(err)
	}

	answer := &pb.ModelInferResponse{
		ModelName: oi.configuration.ModelName, ModelVersion: oi.configuration.ModelVersion, Id: req.Id,
		Outputs: make([]*pb.ModelInferResponse_InferOutputTensor, len(response.Outputs)),
	}
	// A datatype without a typed field (FP16, BF16) can only go as raw
	// contents, and the protocol then wants every output raw.
	for _, output := range response.Outputs {
		if dt, err := lookupDatatype(output.Datatype); err == nil && dt.needsRaw() {
			raw = true
		}
	}
	for i, output := range response.Outputs {
		tensor := &pb.ModelInferResponse_InferOutputTensor{Name: output.Name, Datatype: output.Datatype, Shape: output.Shape}
		if raw {
			// answer raw when the client sent raw, as Triton and KServe do
			answer.RawOutputContents = append(answer.RawOutputContents, output.Raw)
		} else {
			contents, err := rawToContents(output.Datatype, output.Raw)
			if err != nil {
				oi.logger.Warn("Invalid inference response", "output", output.Name, "error", err)
				return nil, status.Errorf(codes.Internal, "invalid inference response: output %q: %v", output.Name, err)
			}
			tensor.Contents = contents
		}
		answer.Outputs[i] = tensor
	}
	return answer, nil
}

// inferTypedREST serves a REST inference with a workload that takes tensors:
// the JSON data of each input is validated and packed in one pass, and the
// outputs are written as JSON once.
func (oi *openInference) inferTypedREST(w http.ResponseWriter, r *http.Request, invoker core.TensorInvoker, inferRequest *RESTInferenceRequest) {
	request := &core.InferRequest{
		ID: inferRequest.ID, ModelName: oi.configuration.ModelName, ModelVersion: oi.configuration.ModelVersion,
		Inputs: make([]core.Tensor, len(inferRequest.Inputs)),
	}
	for i := range inferRequest.Inputs {
		input := &inferRequest.Inputs[i]
		values, err := parseInputTensor(input, true)
		if err != nil {
			oi.writeError(w, http.StatusBadRequest, fmt.Sprintf("input[%d] %q: %v", i, input.Name, err))
			return
		}
		request.Inputs[i] = core.Tensor{Name: input.Name, Datatype: values.datatype.name, Shape: input.Shape, Raw: values.raw()}
		// the parsed JSON is not needed any more: let it go before the inference
		input.Data = nil
	}
	for _, output := range inferRequest.Outputs {
		request.Outputs = append(request.Outputs, output.Name)
	}

	var response *core.InferResponse
	err := oi.pipeline.Stream(r.Context(), oi.restCall(r),
		func(ctx context.Context) (int, error) {
			var err error
			response, err = invoker.Infer(ctx, request)
			if clientLeft(r, err) {
				return serving.StatusClientClosed, err
			}
			if err != nil {
				code, _ := inferenceHTTPError(err)
				return code, err
			}
			return http.StatusOK, nil
		})
	if clientLeft(r, err) {
		return
	}
	if err != nil {
		oi.logger.Warn("Failed to process inference", "error", err)
		if reason := core.Reason(err); reason != "" {
			w.Header().Set(core.GatewayErrorHeader, reason)
		}
		code, message := inferenceHTTPError(err)
		oi.writeError(w, code, message)
		return
	}

	answer := RESTInferenceResponse{
		ModelName: oi.configuration.ModelName, ModelVersion: oi.configuration.ModelVersion, ID: inferRequest.ID,
		Outputs: make([]RESTInferOutputTensor, len(response.Outputs)),
	}
	for i, output := range response.Outputs {
		tensor := RESTInferOutputTensor{Name: output.Name, Datatype: output.Datatype, Shape: output.Shape}
		data, err := BytesToTensor(output.Datatype, output.Raw, output.Shape)
		if err == nil {
			err = checkElementCount(output.Shape, reflect.ValueOf(data).Len())
		}
		if err != nil {
			oi.logger.Warn("Invalid inference response", "output", output.Name, "error", err)
			oi.writeError(w, http.StatusInternalServerError, fmt.Sprintf("Invalid inference response: output %q: %v", output.Name, err))
			return
		}
		switch elements := data.(type) {
		case [][]byte:
			// text as it is; anything else as base64, and said so
			text, encoded := bytesToJSONStrings(elements)
			if encoded {
				tensor.Parameters = map[string]any{"content_type": "base64"}
			}
			data = text
		case []float32:
			// what a model computed may not be finite: the JSON form names those values
			data = floatElements{narrow: elements, named: true}
		case []float64:
			data = floatElements{wide: elements, named: true}
		}
		tensor.Data = data
		answer.Outputs[i] = tensor
	}
	oi.writeJSONResponse(w, http.StatusOK, answer)
}

// checkPacked verifies that packed contents are of a datatype of the protocol
// and hold exactly the elements of the shape.
func checkPacked(datatype string, shape []int64, raw []byte) error {
	dt, err := lookupDatatype(datatype)
	if err != nil {
		return err
	}
	if dt.kind == kindBytes {
		elements, err := splitRawBytes(raw)
		if err != nil {
			return err
		}
		return checkElementCount(shape, len(elements))
	}
	size := dt.bits / 8
	if len(raw)%size != 0 {
		return fmt.Errorf("%d bytes are not a whole number of %s elements", len(raw), datatype)
	}
	return checkElementCount(shape, len(raw)/size)
}

// contentsToRaw packs the typed contents of a tensor into little-endian
// bytes, the form raw_input_contents has.
func contentsToRaw(datatype string, contents *pb.InferTensorContents) ([]byte, error) {
	dt, err := lookupDatatype(datatype)
	if err != nil {
		return nil, err
	}
	if dt.needsRaw() {
		// the protocol has no typed field for half precision
		return nil, fmt.Errorf("unsupported datatype %q in contents: %s tensors must use raw_input_contents", datatype, datatype)
	}
	if contents == nil {
		return []byte{}, nil
	}
	// the elements must be in the field of the datatype, and in no other
	var given int
	switch dt.name {
	case "BOOL":
		given = len(contents.BoolContents)
	case "INT8", "INT16", "INT32":
		given = len(contents.IntContents)
	case "INT64":
		given = len(contents.Int64Contents)
	case "UINT8", "UINT16", "UINT32":
		given = len(contents.UintContents)
	case "UINT64":
		given = len(contents.Uint64Contents)
	case "FP32":
		given = len(contents.Fp32Contents)
	case "FP64":
		given = len(contents.Fp64Contents)
	case "BYTES":
		given = len(contents.BytesContents)
	}
	if total := len(contents.BoolContents) + len(contents.IntContents) + len(contents.Int64Contents) +
		len(contents.UintContents) + len(contents.Uint64Contents) + len(contents.Fp32Contents) +
		len(contents.Fp64Contents) + len(contents.BytesContents); total != given {
		return nil, fmt.Errorf("contents do not match datatype %q", datatype)
	}
	size := dt.bits / 8
	switch datatype {
	case "BYTES":
		raw := []byte{}
		for _, element := range contents.BytesContents {
			raw = binary.LittleEndian.AppendUint32(raw, uint32(len(element)))
			raw = append(raw, element...)
		}
		return raw, nil
	case "BOOL":
		raw := make([]byte, len(contents.BoolContents))
		for i, value := range contents.BoolContents {
			if value {
				raw[i] = 1
			}
		}
		return raw, nil
	case "INT8", "INT16", "INT32":
		raw := make([]byte, size*len(contents.IntContents))
		for i, value := range contents.IntContents {
			switch size {
			case 1:
				if value < math.MinInt8 || value > math.MaxInt8 {
					return nil, fmt.Errorf("value %d does not fit %s", value, datatype)
				}
				raw[i] = byte(int8(value))
			case 2:
				if value < math.MinInt16 || value > math.MaxInt16 {
					return nil, fmt.Errorf("value %d does not fit %s", value, datatype)
				}
				binary.LittleEndian.PutUint16(raw[2*i:], uint16(int16(value)))
			default:
				binary.LittleEndian.PutUint32(raw[4*i:], uint32(value))
			}
		}
		return raw, nil
	case "INT64":
		raw := make([]byte, 8*len(contents.Int64Contents))
		for i, value := range contents.Int64Contents {
			binary.LittleEndian.PutUint64(raw[8*i:], uint64(value))
		}
		return raw, nil
	case "UINT8", "UINT16", "UINT32":
		raw := make([]byte, size*len(contents.UintContents))
		for i, value := range contents.UintContents {
			switch size {
			case 1:
				if value > math.MaxUint8 {
					return nil, fmt.Errorf("value %d does not fit %s", value, datatype)
				}
				raw[i] = byte(value)
			case 2:
				if value > math.MaxUint16 {
					return nil, fmt.Errorf("value %d does not fit %s", value, datatype)
				}
				binary.LittleEndian.PutUint16(raw[2*i:], uint16(value))
			default:
				binary.LittleEndian.PutUint32(raw[4*i:], value)
			}
		}
		return raw, nil
	case "UINT64":
		raw := make([]byte, 8*len(contents.Uint64Contents))
		for i, value := range contents.Uint64Contents {
			binary.LittleEndian.PutUint64(raw[8*i:], value)
		}
		return raw, nil
	case "FP32":
		raw := make([]byte, 4*len(contents.Fp32Contents))
		for i, value := range contents.Fp32Contents {
			binary.LittleEndian.PutUint32(raw[4*i:], math.Float32bits(value))
		}
		return raw, nil
	default: // FP64
		raw := make([]byte, 8*len(contents.Fp64Contents))
		for i, value := range contents.Fp64Contents {
			binary.LittleEndian.PutUint64(raw[8*i:], math.Float64bits(value))
		}
		return raw, nil
	}
}

// rawToContents unpacks little-endian bytes into the typed contents of a
// tensor.
func rawToContents(datatype string, raw []byte) (*pb.InferTensorContents, error) {
	dt, err := lookupDatatype(datatype)
	if err != nil {
		return nil, err
	}
	if dt.needsRaw() {
		return nil, fmt.Errorf("datatype %q has no typed contents", datatype)
	}
	if dt.kind == kindBytes {
		elements, err := splitRawBytes(raw)
		if err != nil {
			return nil, err
		}
		return &pb.InferTensorContents{BytesContents: elements}, nil
	}
	size := dt.bits / 8
	if len(raw)%size != 0 {
		return nil, fmt.Errorf("%d bytes are not a whole number of %s elements", len(raw), datatype)
	}
	count := len(raw) / size
	contents := &pb.InferTensorContents{}
	switch datatype {
	case "BOOL":
		contents.BoolContents = make([]bool, count)
		for i := range contents.BoolContents {
			contents.BoolContents[i] = raw[i] != 0
		}
	case "INT8", "INT16", "INT32":
		contents.IntContents = make([]int32, count)
		for i := range contents.IntContents {
			switch size {
			case 1:
				contents.IntContents[i] = int32(int8(raw[i]))
			case 2:
				contents.IntContents[i] = int32(int16(binary.LittleEndian.Uint16(raw[2*i:])))
			default:
				contents.IntContents[i] = int32(binary.LittleEndian.Uint32(raw[4*i:]))
			}
		}
	case "INT64":
		contents.Int64Contents = make([]int64, count)
		for i := range contents.Int64Contents {
			contents.Int64Contents[i] = int64(binary.LittleEndian.Uint64(raw[8*i:]))
		}
	case "UINT8", "UINT16", "UINT32":
		contents.UintContents = make([]uint32, count)
		for i := range contents.UintContents {
			switch size {
			case 1:
				contents.UintContents[i] = uint32(raw[i])
			case 2:
				contents.UintContents[i] = uint32(binary.LittleEndian.Uint16(raw[2*i:]))
			default:
				contents.UintContents[i] = binary.LittleEndian.Uint32(raw[4*i:])
			}
		}
	case "UINT64":
		contents.Uint64Contents = make([]uint64, count)
		for i := range contents.Uint64Contents {
			contents.Uint64Contents[i] = binary.LittleEndian.Uint64(raw[8*i:])
		}
	case "FP32":
		contents.Fp32Contents = make([]float32, count)
		for i := range contents.Fp32Contents {
			contents.Fp32Contents[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[4*i:]))
		}
	default: // FP64
		contents.Fp64Contents = make([]float64, count)
		for i := range contents.Fp64Contents {
			contents.Fp64Contents[i] = math.Float64frombits(binary.LittleEndian.Uint64(raw[8*i:]))
		}
	}
	return contents, nil
}
