// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	inference "github.com/scc-digitalhub/digitalhub-serverless/pkg/proto/inference/v2"
)

// Tensors between the Open Inference protocol and a Python function, with the
// gateway and a Python worker as a container runs them. The function
// (testdata/functions/e2e_tensors.py) says, for each tensor, which Python
// values it holds, and answers in the forms a function may answer in.

// tensorCase is one tensor in the three forms of the protocol, and the type
// its elements have in Python.
type tensorCase struct {
	datatype string
	json     string                         // flat JSON array, as a REST client writes it
	raw      []byte                         // raw contents
	contents *inference.InferTensorContents // typed contents; nil where the protocol has none
	count    int
	pyType   string
}

func leBytes(width int, values ...uint64) []byte {
	raw := make([]byte, 0, width*len(values))
	for _, value := range values {
		for shift := 0; shift < width; shift++ {
			raw = append(raw, byte(value>>(8*shift)))
		}
	}
	return raw
}

func textBytes(elements ...string) []byte {
	raw := []byte{}
	for _, element := range elements {
		raw = binary.LittleEndian.AppendUint32(raw, uint32(len(element)))
		raw = append(raw, element...)
	}
	return raw
}

// fullDigits writes floats with every digit of their value, as a client that
// holds doubles does (0.1 as a float32 is 0.10000000149011612), and each as a
// float: 3.0 and -0.0, as Python and most clients write them.
func fullDigits(values ...float64) string {
	parts := make([]string, len(values))
	for i, value := range values {
		parts[i] = strconv.FormatFloat(value, 'g', -1, 64)
		if !strings.ContainsAny(parts[i], ".e") {
			parts[i] += ".0"
		}
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func tensorCases() []tensorCase {
	fp32 := []float32{0, float32(math.Copysign(0, -1)), 1.5, -2.25, 0.1, 3, math.MaxFloat32, math.SmallestNonzeroFloat32}
	fp64 := []float64{0, math.Copysign(0, -1), 1.5, -2.25, 0.1, 3, math.MaxFloat64, math.SmallestNonzeroFloat64}
	fp32Wide, fp32Raw, fp64Raw := []float64{}, []byte{}, []byte{}
	for _, value := range fp32 {
		fp32Wide = append(fp32Wide, float64(value))
		fp32Raw = binary.LittleEndian.AppendUint32(fp32Raw, math.Float32bits(value))
	}
	for _, value := range fp64 {
		fp64Raw = binary.LittleEndian.AppendUint64(fp64Raw, math.Float64bits(value))
	}
	// half precision by its bits: 0, -0, 1.5, -2, the largest, the smallest normal and subnormal
	fp16 := []float64{0, math.Copysign(0, -1), 1.5, -2, 65504, math.Ldexp(1, -14), math.Ldexp(1, -24)}
	// bfloat16 by its bits: 0, -0, 1.5, -2, the largest
	bf16 := []float64{0, math.Copysign(0, -1), 1.5, -2, float64(math.Float32frombits(0x7f7f0000))}

	return []tensorCase{
		{datatype: "BOOL", json: `[true,false,true]`, count: 3, pyType: "bool",
			raw: []byte{1, 0, 1}, contents: &inference.InferTensorContents{BoolContents: []bool{true, false, true}}},
		{datatype: "INT8", json: `[-128,-1,0,127]`, count: 4, pyType: "int",
			raw: leBytes(1, 0x80, 0xff, 0, 0x7f), contents: &inference.InferTensorContents{IntContents: []int32{-128, -1, 0, 127}}},
		{datatype: "INT16", json: `[-32768,-1,0,32767]`, count: 4, pyType: "int",
			raw: leBytes(2, 0x8000, 0xffff, 0, 0x7fff), contents: &inference.InferTensorContents{IntContents: []int32{-32768, -1, 0, 32767}}},
		{datatype: "INT32", json: `[-2147483648,-1,0,2147483647]`, count: 4, pyType: "int",
			raw:      leBytes(4, 0x80000000, 0xffffffff, 0, 0x7fffffff),
			contents: &inference.InferTensorContents{IntContents: []int32{math.MinInt32, -1, 0, math.MaxInt32}}},
		{datatype: "INT64", json: `[-9223372036854775808,-9007199254740993,0,9223372036854775807]`, count: 4, pyType: "int",
			raw:      leBytes(8, 0x8000000000000000, 0xffdfffffffffffff, 0, 0x7fffffffffffffff),
			contents: &inference.InferTensorContents{Int64Contents: []int64{math.MinInt64, -9007199254740993, 0, math.MaxInt64}}},
		{datatype: "UINT8", json: `[0,1,128,255]`, count: 4, pyType: "int",
			raw: leBytes(1, 0, 1, 128, 255), contents: &inference.InferTensorContents{UintContents: []uint32{0, 1, 128, 255}}},
		{datatype: "UINT16", json: `[0,1,32768,65535]`, count: 4, pyType: "int",
			raw: leBytes(2, 0, 1, 0x8000, 0xffff), contents: &inference.InferTensorContents{UintContents: []uint32{0, 1, 32768, 65535}}},
		{datatype: "UINT32", json: `[0,1,2147483648,4294967295]`, count: 4, pyType: "int",
			raw:      leBytes(4, 0, 1, 0x80000000, 0xffffffff),
			contents: &inference.InferTensorContents{UintContents: []uint32{0, 1, 2147483648, math.MaxUint32}}},
		{datatype: "UINT64", json: `[0,9007199254740993,9223372036854775808,18446744073709551615]`, count: 4, pyType: "int",
			raw:      leBytes(8, 0, 0x0020000000000001, 0x8000000000000000, 0xffffffffffffffff),
			contents: &inference.InferTensorContents{Uint64Contents: []uint64{0, 9007199254740993, 9223372036854775808, math.MaxUint64}}},
		{datatype: "FP16", json: fullDigits(fp16...), count: len(fp16), pyType: "float",
			raw: leBytes(2, 0x0000, 0x8000, 0x3e00, 0xc000, 0x7bff, 0x0400, 0x0001)},
		{datatype: "BF16", json: fullDigits(bf16...), count: len(bf16), pyType: "float",
			raw: leBytes(2, 0x0000, 0x8000, 0x3fc0, 0xc000, 0x7f7f)},
		{datatype: "FP32", json: fullDigits(fp32Wide...), count: len(fp32), pyType: "float",
			raw: fp32Raw, contents: &inference.InferTensorContents{Fp32Contents: fp32}},
		{datatype: "FP64", json: fullDigits(fp64...), count: len(fp64), pyType: "float",
			raw: fp64Raw, contents: &inference.InferTensorContents{Fp64Contents: fp64}},
		{datatype: "BYTES", json: `["hello","","héllo wörld ✓","日本語","a\"b\\c\n"]`, count: 5, pyType: "str",
			raw: textBytes("hello", "", "héllo wörld ✓", "日本語", "a\"b\\c\n"),
			contents: &inference.InferTensorContents{BytesContents: [][]byte{
				[]byte("hello"), {}, []byte("héllo wörld ✓"), []byte("日本語"), []byte("a\"b\\c\n"),
			}}},
	}
}

func isFloat(datatype string) bool {
	return strings.HasPrefix(datatype, "FP") || datatype == "BF16"
}

// elementsOf decodes JSON tensor data into its elements, in row-major order.
func elementsOf(t *testing.T, text string) []any {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		t.Fatalf("not JSON: %q: %v", text, err)
	}
	elements := []any{}
	var walk func(any)
	walk = func(value any) {
		if list, isList := value.([]any); isList {
			for _, element := range list {
				walk(element)
			}
			return
		}
		elements = append(elements, value)
	}
	walk(value)
	return elements
}

// atWidth is the double a function gets for a float that came in binary: the
// double of the fewest digits that name the float at the width of its datatype.
func atWidth(t *testing.T, datatype string, value float64) float64 {
	t.Helper()
	if datatype == "FP64" {
		return value
	}
	short, err := strconv.ParseFloat(strconv.FormatFloat(float64(float32(value)), 'g', -1, 32), 64)
	if err != nil {
		t.Fatal(err)
	}
	return short
}

// checkPython compares what the function says it holds for a tensor with the
// tensor of the case. binary says the tensor came in a binary form, which the
// gateway writes as JSON; otherwise the function reads what a REST client wrote.
func checkPython(t *testing.T, tc tensorCase, binary bool, types, values string) {
	t.Helper()
	want, have := elementsOf(t, tc.json), elementsOf(t, values)
	if len(want) != len(have) {
		t.Fatalf("Python holds %d elements, want %d: %s", len(have), len(want), values)
	}
	if types != tc.pyType {
		t.Errorf("Python types = %q, want %q for every element (%s)", types, tc.pyType, values)
	}
	for i := range want {
		if !isFloat(tc.datatype) {
			if fmt.Sprint(want[i]) != fmt.Sprint(have[i]) {
				t.Errorf("Python element %d = %v, want %v", i, have[i], want[i])
			}
			continue
		}
		wanted, err := strconv.ParseFloat(string(want[i].(json.Number)), 64)
		if err != nil {
			t.Fatal(err)
		}
		var held float64
		switch element := have[i].(type) {
		case string:
			// a Python float, in the hexadecimal form of float.hex()
			if held, err = strconv.ParseFloat(element, 64); err != nil {
				t.Fatalf("Python element %d: %q is not a float: %v", i, element, err)
			}
		case json.Number:
			t.Errorf("Python element %d is the int %s, want a float", i, element)
			held, _ = strconv.ParseFloat(string(element), 64)
		default:
			t.Fatalf("Python element %d is %T %v", i, element, element)
		}
		if binary {
			wanted = atWidth(t, tc.datatype, wanted)
		}
		// over REST, the double of the digits the client wrote
		if math.Float64bits(wanted) != math.Float64bits(held) {
			t.Errorf("Python element %d = %v (%#x), want %v (%#x)", i, held, math.Float64bits(held), wanted, math.Float64bits(wanted))
		}
	}
}

type restTensor struct {
	Name       string          `json:"name"`
	Datatype   string          `json:"datatype"`
	Shape      []int64         `json:"shape"`
	Parameters map[string]any  `json:"parameters"`
	Data       json.RawMessage `json:"data"`
}

type restAnswer struct {
	ID           string         `json:"id"`
	ModelName    string         `json:"model_name"`
	ModelVersion string         `json:"model_version"`
	Parameters   map[string]any `json:"parameters"`
	Outputs      []restTensor   `json:"outputs"`
	Error        string         `json:"error"`
}

// tensors is the gateway with the function of these tests.
type tensors struct {
	t      *testing.T
	rest   string
	client inference.GRPCInferenceServiceClient
}

func startTensors(t *testing.T) *tensors {
	t.Helper()
	restPort, grpcPort := freePort(t), freePort(t)
	g := start(t, fmt.Sprintf(`
version: 1
name: e2e-tensors
workload: {kind: python, handler: "e2e_tensors:describe", workers: 1}
interfaces:
  - {kind: openinference, rest_port: %d, grpc_port: %d, model_name: tensors, model_version: "1"}
health: {address: "127.0.0.1:HEALTH_PORT"}
`, restPort, grpcPort))
	g.waitReady()
	return &tensors{t: t, rest: fmt.Sprintf("http://127.0.0.1:%d/v2/models/tensors/infer", restPort),
		client: inference.NewGRPCInferenceServiceClient(dial(t, grpcPort))}
}

func (s *tensors) post(body string) (int, restAnswer, string) {
	s.t.Helper()
	response, err := http.Post(s.rest, "application/json", strings.NewReader(body))
	if err != nil {
		s.t.Fatalf("POST: %v", err)
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(response.Body)
	var answer restAnswer
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&answer); err != nil {
		s.t.Fatalf("The answer is not JSON: %q", data)
	}
	return response.StatusCode, answer, string(data)
}

func (s *tensors) infer(request *inference.ModelInferRequest) (*inference.ModelInferResponse, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	request.ModelName = "tensors"
	return s.client.ModelInfer(ctx, request)
}

func replyParameter(reply string) map[string]*inference.InferParameter {
	return map[string]*inference.InferParameter{
		"reply": {ParameterChoice: &inference.InferParameter_StringParam{StringParam: reply}},
	}
}

func typedRequest(tc tensorCase, reply string) *inference.ModelInferRequest {
	return &inference.ModelInferRequest{
		Id: "t-" + tc.datatype, Parameters: replyParameter(reply),
		Inputs: []*inference.ModelInferRequest_InferInputTensor{{
			Name: "x", Datatype: tc.datatype, Shape: []int64{int64(tc.count)}, Contents: tc.contents,
		}},
	}
}

func rawRequest(tc tensorCase, reply string) *inference.ModelInferRequest {
	return &inference.ModelInferRequest{
		Id: "r-" + tc.datatype, Parameters: replyParameter(reply),
		Inputs: []*inference.ModelInferRequest_InferInputTensor{{
			Name: "x", Datatype: tc.datatype, Shape: []int64{int64(tc.count)},
		}},
		RawInputContents: [][]byte{tc.raw},
	}
}

func restBody(tc tensorCase, reply, shape, data string) string {
	return fmt.Sprintf(`{"id":"j-%s","parameters":{"reply":%q},"inputs":[{"name":"x","datatype":%q,"shape":%s,"data":%s}]}`,
		tc.datatype, reply, tc.datatype, shape, data)
}

// sameJSONElements compares JSON tensor data with the JSON of a case, at the
// width of the datatype.
func sameJSONElements(t *testing.T, tc tensorCase, got string) {
	t.Helper()
	want, have := elementsOf(t, tc.json), elementsOf(t, got)
	if len(want) != len(have) {
		t.Fatalf("%d elements, want %d: %s", len(have), len(want), got)
	}
	for i := range want {
		if !isFloat(tc.datatype) {
			if fmt.Sprint(want[i]) != fmt.Sprint(have[i]) {
				t.Errorf("element %d = %v, want %v", i, have[i], want[i])
			}
			continue
		}
		wanted, _ := strconv.ParseFloat(string(want[i].(json.Number)), 64)
		number, isNumber := have[i].(json.Number)
		if !isNumber {
			t.Fatalf("element %d is %T %v", i, have[i], have[i])
		}
		held, _ := strconv.ParseFloat(string(number), 64)
		if tc.datatype == "FP64" && math.Float64bits(wanted) != math.Float64bits(held) ||
			tc.datatype != "FP64" && math.Float32bits(float32(wanted)) != math.Float32bits(float32(held)) {
			t.Errorf("element %d = %s, want %v", i, number, wanted)
		}
	}
}

// Every datatype, on every way in: what Python holds, and what comes back
// when the function answers the tensor as it got it.
func TestPythonHoldsEveryDatatype(t *testing.T) {
	s := startTensors(t)
	for _, tc := range tensorCases() {
		t.Run(tc.datatype+"/gRPC raw", func(t *testing.T) {
			response, err := s.infer(rawRequest(tc, "describe"))
			if err != nil {
				t.Fatalf("ModelInfer: %v", err)
			}
			output := response.GetOutputs()[0]
			checkPython(t, tc, true, output.GetParameters()["py_types"].GetStringParam(), output.GetParameters()["py_values"].GetStringParam())
			if depth := output.GetParameters()["py_depth"].GetInt64Param(); depth != 1 {
				t.Errorf("The data is nested %d deep in Python, want a flat list", depth)
			}
			if shape := output.GetParameters()["py_shape"].GetStringParam(); shape != fmt.Sprintf("[%d]", tc.count) {
				t.Errorf("Python shape = %s", shape)
			}
			// through Python and back, the same bytes
			if len(response.GetRawOutputContents()) != 1 || !bytes.Equal(response.GetRawOutputContents()[0], tc.raw) {
				t.Errorf("Raw contents after Python = %x, want %x", response.GetRawOutputContents(), tc.raw)
			}
			if output.GetDatatype() != tc.datatype || output.GetName() != "x" || len(output.GetShape()) != 1 || output.GetShape()[0] != int64(tc.count) {
				t.Errorf("Output = %s %s %v", output.GetName(), output.GetDatatype(), output.GetShape())
			}
			parameters := response.GetParameters()
			for name, want := range map[string]string{
				"py_body": "dict", "py_content_type": "application/json", "py_method": "POST", "py_path": "/v2/models/tensors/infer",
				"py_model": "tensors:1", "py_protocol": "grpc", "py_request_id": "r-" + tc.datatype,
				"py_fields": `{"reply": "describe"}`, "py_requested": "[]",
			} {
				if got := parameters[name].GetStringParam(); got != want {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
			}
			if response.GetId() != "r-"+tc.datatype || response.GetModelName() != "tensors" || response.GetModelVersion() != "1" {
				t.Errorf("Response = %q %q %q", response.GetId(), response.GetModelName(), response.GetModelVersion())
			}
		})
		t.Run(tc.datatype+"/gRPC typed", func(t *testing.T) {
			if tc.contents == nil {
				// half precision has no typed contents: it comes raw or not at all
				request := typedRequest(tc, "describe")
				request.Inputs[0].Shape = []int64{1}
				request.Inputs[0].Contents = &inference.InferTensorContents{Fp32Contents: []float32{1}}
				if _, err := s.infer(request); status.Code(err) != codes.InvalidArgument {
					t.Errorf("ModelInfer = %v, want InvalidArgument", err)
				}
				return
			}
			response, err := s.infer(typedRequest(tc, "describe"))
			if err != nil {
				t.Fatalf("ModelInfer: %v", err)
			}
			output := response.GetOutputs()[0]
			checkPython(t, tc, true, output.GetParameters()["py_types"].GetStringParam(), output.GetParameters()["py_values"].GetStringParam())
			if !proto.Equal(output.GetContents(), tc.contents) {
				t.Errorf("Contents after Python = %v, want %v", output.GetContents(), tc.contents)
			}
		})
		for form, nested := range map[string]bool{"REST flat": false, "REST nested": true} {
			t.Run(tc.datatype+"/"+form, func(t *testing.T) {
				shape, data, depth := fmt.Sprintf("[%d]", tc.count), tc.json, "1"
				if nested {
					shape, data, depth = fmt.Sprintf("[1,%d]", tc.count), "["+tc.json+"]", "2"
				}
				code, answer, text := s.post(restBody(tc, "describe", shape, data))
				if code != http.StatusOK {
					t.Fatalf("Inference = %d %s", code, text)
				}
				output := answer.Outputs[0]
				checkPython(t, tc, false, fmt.Sprint(output.Parameters["py_types"]), fmt.Sprint(output.Parameters["py_values"]))
				if fmt.Sprint(output.Parameters["py_depth"]) != depth {
					t.Errorf("The data is nested %v deep in Python, want %s", output.Parameters["py_depth"], depth)
				}
				if output.Parameters["py_shape"] != strings.ReplaceAll(shape, ",", ", ") {
					t.Errorf("Python shape = %v, want %s", output.Parameters["py_shape"], shape)
				}
				sameJSONElements(t, tc, string(output.Data))
				if answer.Parameters["py_protocol"] != "rest" || answer.Parameters["py_request_id"] != "j-"+tc.datatype ||
					answer.Parameters["py_body"] != "dict" || answer.Parameters["py_model"] != "tensors:1" {
					t.Errorf("Parameters = %v", answer.Parameters)
				}
				if answer.ID != "j-"+tc.datatype || answer.ModelName != "tensors" {
					t.Errorf("Answer = %q %q", answer.ID, answer.ModelName)
				}
			})
		}
	}

	t.Run("every datatype in one request", func(t *testing.T) {
		request := &inference.ModelInferRequest{Id: "all", Parameters: replyParameter("describe")}
		for _, tc := range tensorCases() {
			request.Inputs = append(request.Inputs, &inference.ModelInferRequest_InferInputTensor{
				Name: "in_" + tc.datatype, Datatype: tc.datatype, Shape: []int64{int64(tc.count)},
			})
			request.RawInputContents = append(request.RawInputContents, tc.raw)
		}
		request.Outputs = []*inference.ModelInferRequest_InferRequestedOutputTensor{{Name: "in_FP32"}, {Name: "in_BOOL"}}
		response, err := s.infer(request)
		if err != nil {
			t.Fatalf("ModelInfer: %v", err)
		}
		for i, tc := range tensorCases() {
			if response.GetOutputs()[i].GetName() != "in_"+tc.datatype || !bytes.Equal(response.GetRawOutputContents()[i], tc.raw) {
				t.Errorf("Output %d = %s %x, want in_%s %x", i, response.GetOutputs()[i].GetName(), response.GetRawOutputContents()[i], tc.datatype, tc.raw)
			}
		}
		if requested := response.GetParameters()["py_requested"].GetStringParam(); requested != `["in_FP32", "in_BOOL"]` {
			t.Errorf("The outputs the client asks for, in Python = %s", requested)
		}
	})

	t.Run("bytes that are not text are base64 in Python", func(t *testing.T) {
		binaryCase := tensorCase{datatype: "BYTES", json: `["/wD+","","dGV4dA=="]`, count: 3, pyType: "str",
			raw:      append(append(leBytes(4, 3), 0xff, 0x00, 0xfe), append(leBytes(4, 0), append(leBytes(4, 4), "text"...)...)...),
			contents: &inference.InferTensorContents{BytesContents: [][]byte{{0xff, 0x00, 0xfe}, {}, []byte("text")}}}
		response, err := s.infer(rawRequest(binaryCase, "describe"))
		if err != nil {
			t.Fatalf("ModelInfer: %v", err)
		}
		output := response.GetOutputs()[0]
		checkPython(t, binaryCase, true, output.GetParameters()["py_types"].GetStringParam(), output.GetParameters()["py_values"].GetStringParam())
		if !bytes.Equal(response.GetRawOutputContents()[0], binaryCase.raw) {
			t.Errorf("Raw contents after Python = %x, want %x", response.GetRawOutputContents()[0], binaryCase.raw)
		}
		if _, marked := output.GetParameters()["content_type"]; marked {
			t.Error("The base64 mark of the JSON form must not reach a gRPC client, which gets the bytes")
		}
		response, err = s.infer(typedRequest(binaryCase, "describe"))
		if err != nil {
			t.Fatalf("ModelInfer: %v", err)
		}
		if !proto.Equal(response.GetOutputs()[0].GetContents(), binaryCase.contents) {
			t.Errorf("Contents after Python = %v", response.GetOutputs()[0].GetContents())
		}
	})

	t.Run("over REST a function reads what the client wrote", func(t *testing.T) {
		// The gateway does not rewrite the data of a REST request. JSON has one
		// kind of number and Python two: an integer written in a float tensor
		// is an int in Python, and -0 written without a fraction is the int 0.
		code, answer, text := s.post(`{"inputs":[{"name":"x","datatype":"FP32","shape":[4],"data":[3, -0, 2.5, 1e2]}]}`)
		if code != http.StatusOK {
			t.Fatalf("Inference = %d %s", code, text)
		}
		output := answer.Outputs[0]
		if output.Parameters["py_types"] != "float,int" || output.Parameters["py_values"] != `[3, 0, "0x1.4000000000000p+1", "0x1.9000000000000p+6"]` {
			t.Errorf("Python holds %v of types %v", output.Parameters["py_values"], output.Parameters["py_types"])
		}
		var compact bytes.Buffer
		json.Compact(&compact, output.Data) // nolint: errcheck
		if compact.String() != `[3,0,2.5,100.0]` {
			t.Errorf("Data after Python = %s", compact.String())
		}
		// the same values in a binary form are floats, one and all
		response, err := s.infer(&inference.ModelInferRequest{Parameters: replyParameter("describe"), Inputs: []*inference.ModelInferRequest_InferInputTensor{{
			Name: "x", Datatype: "FP32", Shape: []int64{4},
			Contents: &inference.InferTensorContents{Fp32Contents: []float32{3, float32(math.Copysign(0, -1)), 2.5, 1e2}},
		}}})
		if err != nil {
			t.Fatalf("ModelInfer: %v", err)
		}
		parameters := response.GetOutputs()[0].GetParameters()
		if parameters["py_types"].GetStringParam() != "float" ||
			parameters["py_values"].GetStringParam() != `["0x1.8000000000000p+1", "-0x0.0p+0", "0x1.4000000000000p+1", "0x1.9000000000000p+6"]` {
			t.Errorf("Python holds %s of types %s", parameters["py_values"].GetStringParam(), parameters["py_types"].GetStringParam())
		}
	})

	t.Run("the parameters of a request are fields of the event", func(t *testing.T) {
		response, err := s.infer(&inference.ModelInferRequest{
			Parameters: map[string]*inference.InferParameter{
				"flag":  {ParameterChoice: &inference.InferParameter_BoolParam{BoolParam: true}},
				"count": {ParameterChoice: &inference.InferParameter_Int64Param{Int64Param: -9007199254740993}},
				"ratio": {ParameterChoice: &inference.InferParameter_DoubleParam{DoubleParam: 0.25}},
				"big":   {ParameterChoice: &inference.InferParameter_Uint64Param{Uint64Param: math.MaxUint64}},
				"name":  {ParameterChoice: &inference.InferParameter_StringParam{StringParam: "héllo"}},
			},
			Inputs: []*inference.ModelInferRequest_InferInputTensor{{
				Name: "x", Datatype: "INT32", Shape: []int64{1}, Contents: &inference.InferTensorContents{IntContents: []int32{1}},
				Parameters: map[string]*inference.InferParameter{
					"scale": {ParameterChoice: &inference.InferParameter_DoubleParam{DoubleParam: 0.5}},
					"axis":  {ParameterChoice: &inference.InferParameter_Int64Param{Int64Param: 2}},
				},
			}},
		})
		if err != nil {
			t.Fatalf("ModelInfer: %v", err)
		}
		const fields = `{"big": 18446744073709551615, "count": -9007199254740993, "flag": true, "name": "h\u00e9llo", "ratio": 0.25}`
		if got := response.GetParameters()["py_fields"].GetStringParam(); got != fields {
			t.Errorf("Fields over gRPC = %s, want %s", got, fields)
		}
		// the parameters of a tensor come back with their types
		parameters := response.GetOutputs()[0].GetParameters()
		if parameters["scale"].GetDoubleParam() != 0.5 || parameters["axis"].GetInt64Param() != 2 {
			t.Errorf("Parameters of the tensor = %v", parameters)
		}
		code, answer, text := s.post(`{"parameters":{"flag":true,"count":-9007199254740993,"ratio":0.25,"big":18446744073709551615,"name":"héllo"},
			"inputs":[{"name":"x","datatype":"INT32","shape":[1],"data":[1]}]}`)
		if code != http.StatusOK || answer.Parameters["py_fields"] != fields {
			t.Errorf("Fields over REST = %v, want %s (%d %s)", answer.Parameters["py_fields"], fields, code, text)
		}
	})
}

// The forms a function may give its answer in.
func TestPythonAnswerForms(t *testing.T) {
	s := startTensors(t)
	tc := tensorCases()[4] // INT64, beyond what a double holds
	for _, reply := range []string{"describe", "response_str", "response_bytes", "response_dict", "text", "bytes", "tuple"} {
		t.Run(reply, func(t *testing.T) {
			response, err := s.infer(rawRequest(tc, reply))
			if err != nil {
				t.Fatalf("ModelInfer: %v", err)
			}
			if !bytes.Equal(response.GetRawOutputContents()[0], tc.raw) {
				t.Errorf("Raw contents = %x, want %x", response.GetRawOutputContents()[0], tc.raw)
			}
			code, answer, text := s.post(restBody(tc, reply, fmt.Sprintf("[%d]", tc.count), tc.json))
			if code != http.StatusOK {
				t.Fatalf("Inference = %d %s", code, text)
			}
			sameJSONElements(t, tc, string(answer.Outputs[0].Data))
		})
	}
}

// What a function answers, as Python has the values, and what the client gets.
func TestPythonAnswersInEveryDatatype(t *testing.T) {
	s := startTensors(t)
	ask := func(t *testing.T, reply string) (*inference.ModelInferResponse, error, int, restAnswer, string) {
		t.Helper()
		request := &inference.ModelInferRequest{Parameters: replyParameter(reply), Inputs: []*inference.ModelInferRequest_InferInputTensor{{
			Name: "x", Datatype: "FP32", Shape: []int64{1}, Contents: &inference.InferTensorContents{Fp32Contents: []float32{1}},
		}}}
		response, err := s.infer(request)
		code, answer, text := s.post(fmt.Sprintf(`{"parameters":{"reply":%q},"inputs":[{"name":"x","datatype":"FP32","shape":[1],"data":[1.0]}]}`, reply))
		return response, err, code, answer, text
	}

	accepted := map[string]struct {
		contents *inference.InferTensorContents
		shape    []int64
		rest     string // the data over REST, as the function wrote it
	}{
		"ints_for_floats":  {&inference.InferTensorContents{Fp32Contents: []float32{1, -2, 0}}, []int64{3}, `[1,-2,0]`},
		"floats_for_ints":  {&inference.InferTensorContents{IntContents: []int32{1, -2, 0}}, []int64{3}, `[1.0,-2.0,0.0]`},
		"bools":            {&inference.InferTensorContents{BoolContents: []bool{true, false}}, []int64{2}, `[true,false]`},
		"tuple_data":       {&inference.InferTensorContents{Fp32Contents: []float32{1.5, 2.5}}, []int64{2}, `[1.5,2.5]`},
		"nested":           {&inference.InferTensorContents{Fp64Contents: []float64{1, 2, 3, 4}}, []int64{2, 2, 1}, `[[[1.0],[2.0]],[[3.0],[4.0]]]`},
		"scalar":           {&inference.InferTensorContents{IntContents: []int32{7}}, []int64{}, `7`},
		"no_shape":         {&inference.InferTensorContents{IntContents: []int32{1, 2, 3}}, []int64{3}, `[1,2,3]`},
		"empty_tensor":     {&inference.InferTensorContents{}, []int64{0}, `[]`},
		"strings":          {&inference.InferTensorContents{BytesContents: [][]byte{[]byte("héllo"), {}, []byte("日本語")}}, []int64{3}, `["héllo","","日本語"]`},
		"base64":           {&inference.InferTensorContents{BytesContents: [][]byte{{0xff, 0x00, 0xfe}, {0x80}}}, []int64{2}, `["/wD+","gA=="]`},
		"tiny_and_huge":    {&inference.InferTensorContents{Fp64Contents: []float64{5e-324, math.MaxFloat64, math.Copysign(0, -1), 1e22, 0.30000000000000004}}, []int64{5}, `[5e-324,1.7976931348623157e+308,-0.0,1e+22,0.30000000000000004]`},
		"non_finite_named": {nil, []int64{4}, `["NaN","Infinity","-Infinity",1.0]`},
		// json.dumps writes NaN, Infinity and -Infinity, which the gateway reads as those names
		"non_finite": {nil, []int64{4}, `["NaN","Infinity","-Infinity",1.0]`},
	}
	for reply, want := range accepted {
		t.Run(reply, func(t *testing.T) {
			response, err, code, answer, text := ask(t, reply)
			if err != nil || code != http.StatusOK {
				t.Fatalf("gRPC: %v; REST: %d %s", err, code, text)
			}
			output := response.GetOutputs()[0]
			if fmt.Sprint(output.GetShape()) != fmt.Sprint(want.shape) || fmt.Sprint(answer.Outputs[0].Shape) != fmt.Sprint(want.shape) {
				t.Errorf("Shape = %v over gRPC and %v over REST, want %v", output.GetShape(), answer.Outputs[0].Shape, want.shape)
			}
			var compact bytes.Buffer
			json.Compact(&compact, answer.Outputs[0].Data) // nolint: errcheck
			if compact.String() != want.rest {
				t.Errorf("Data over REST = %s, want %s", compact.String(), want.rest)
			}
			if want.contents == nil {
				var values []float64
				for _, value := range output.GetContents().GetFp32Contents() {
					values = append(values, float64(value))
				}
				values = append(values, output.GetContents().GetFp64Contents()...)
				if len(values) != 4 || !math.IsNaN(values[0]) || !math.IsInf(values[1], 1) || !math.IsInf(values[2], -1) || values[3] != 1 {
					t.Errorf("Contents = %v, want NaN, +Inf, -Inf, 1", values)
				}
				return
			}
			if reply == "tiny_and_huge" {
				// proto.Equal does not tell -0 from 0
				if got := output.GetContents().GetFp64Contents(); len(got) != 5 || !math.Signbit(got[2]) {
					t.Errorf("Contents = %v, want -0 as the third", got)
				}
			}
			if len(want.contents.BytesContents)+len(want.contents.IntContents)+len(want.contents.Fp32Contents)+
				len(want.contents.Fp64Contents)+len(want.contents.BoolContents) == 0 {
				if got := output.GetContents(); got != nil && !proto.Equal(got, want.contents) {
					t.Errorf("Contents = %v, want none", got)
				}
				return
			}
			if !proto.Equal(output.GetContents(), want.contents) {
				t.Errorf("Contents = %v, want %v", output.GetContents(), want.contents)
			}
		})
	}

	t.Run("big_ints", func(t *testing.T) {
		response, err, code, answer, text := ask(t, "big_ints")
		if err != nil || code != http.StatusOK {
			t.Fatalf("gRPC: %v; REST: %d %s", err, code, text)
		}
		signed, unsigned := response.GetOutputs()[0].GetContents().GetInt64Contents(), response.GetOutputs()[1].GetContents().GetUint64Contents()
		if len(signed) != 2 || signed[0] != math.MinInt64 || signed[1] != math.MaxInt64 || len(unsigned) != 2 || unsigned[1] != math.MaxUint64 {
			t.Errorf("Contents = %v and %v", signed, unsigned)
		}
		if string(answer.Outputs[0].Data) != `[-9223372036854775808,9223372036854775807]` || string(answer.Outputs[1].Data) != `[0,18446744073709551615]` {
			t.Errorf("Data over REST = %s and %s", answer.Outputs[0].Data, answer.Outputs[1].Data)
		}
	})

	t.Run("no_outputs", func(t *testing.T) {
		response, err, code, answer, text := ask(t, "no_outputs")
		if err != nil || code != http.StatusOK || len(response.GetOutputs()) != 0 || len(answer.Outputs) != 0 {
			t.Errorf("gRPC: %v %v; REST: %d %s", response, err, code, text)
		}
	})

	// what is not a tensor of its datatype is an error of the function: the
	// client gets no wrong values
	for reply, message := range map[string]string{
		"fraction_for_int":    "expected an integer",
		"bools_for_ints":      "expected a number",
		"ints_for_bools":      "expected a boolean",
		"too_big":             "out of range for UINT64",
		"out_of_range":        "out of range for INT8",
		"non_finite_int":      "expected an integer",
		"wrong_count":         "holds 3 elements but 2 were provided",
		"ragged":              "nests arrays of 3 and of 1 elements",
		"numbers_for_strings": "expected a string",
		"unknown_datatype":    `unsupported datatype \"FLOAT\"`,
		"lower_case_datatype": `datatypes are upper-case`,
		"none":                "",
		"not_json":            "",
	} {
		t.Run(reply, func(t *testing.T) {
			_, err, code, answer, text := ask(t, reply)
			if status.Code(err) != codes.Internal {
				t.Errorf("gRPC: %v, want Internal", err)
			}
			if code != http.StatusInternalServerError || !strings.Contains(strings.ToLower(answer.Error), "invalid function response") {
				t.Errorf("REST: %d %s, want 500 and an invalid function response", code, text)
			}
			if !strings.Contains(text, message) || !strings.Contains(fmt.Sprint(err), strings.ReplaceAll(message, `\"`, `"`)) {
				t.Errorf("The error does not say %q: REST %s; gRPC %v", message, text, err)
			}
		})
	}

	// what Python cannot write as JSON fails in the function
	for _, reply := range []string{"python_bytes", "raise"} {
		t.Run(reply, func(t *testing.T) {
			_, err, code, _, text := ask(t, reply)
			if err == nil || code != http.StatusInternalServerError {
				t.Errorf("gRPC: %v; REST: %d %s, want an error of the function", err, code, text)
			}
		})
	}
	t.Run("status", func(t *testing.T) {
		_, err, code, answer, text := ask(t, "status")
		if status.Code(err) != codes.Unavailable || !strings.Contains(fmt.Sprint(err), "the model is not loaded") {
			t.Errorf("gRPC: %v, want Unavailable with the text of the function", err)
		}
		if code != http.StatusServiceUnavailable || answer.Error != "the model is not loaded" {
			t.Errorf("REST: %d %s, want 503 with the text of the function", code, text)
		}
	})
}

// With numpy, as most functions compute: an array of the dtype of the tensor,
// and tolist() for the answer.
func TestPythonWithNumpy(t *testing.T) {
	s := startTensors(t)
	if code, _, text := s.post(`{"parameters":{"reply":"numpy"},"inputs":[{"name":"x","datatype":"FP32","shape":[1],"data":[1]}]}`); code == http.StatusNotImplemented {
		t.Skip("numpy is not installed for the Python of this test")
	} else if code != http.StatusOK {
		t.Fatalf("Inference = %d %s", code, text)
	}
	dtypes := map[string]string{
		"BOOL": "bool", "INT8": "int8", "INT16": "int16", "INT32": "int32", "INT64": "int64",
		"UINT8": "uint8", "UINT16": "uint16", "UINT32": "uint32", "UINT64": "uint64",
		"FP16": "float16", "FP32": "float32", "FP64": "float64", "BF16": "float32", "BYTES": "object",
	}
	for _, tc := range tensorCases() {
		t.Run(tc.datatype+"/gRPC raw", func(t *testing.T) {
			response, err := s.infer(rawRequest(tc, "numpy"))
			if err != nil {
				t.Fatalf("ModelInfer: %v", err)
			}
			if dtype := response.GetOutputs()[0].GetParameters()["np_dtype"].GetStringParam(); dtype != dtypes[tc.datatype] {
				t.Errorf("numpy dtype = %s, want %s", dtype, dtypes[tc.datatype])
			}
			// into an array of the dtype and out of it, the same bytes
			if !bytes.Equal(response.GetRawOutputContents()[0], tc.raw) {
				t.Errorf("Raw contents after numpy = %x, want %x", response.GetRawOutputContents()[0], tc.raw)
			}
		})
		if tc.contents != nil {
			t.Run(tc.datatype+"/gRPC typed", func(t *testing.T) {
				response, err := s.infer(typedRequest(tc, "numpy"))
				if err != nil {
					t.Fatalf("ModelInfer: %v", err)
				}
				if !proto.Equal(response.GetOutputs()[0].GetContents(), tc.contents) {
					t.Errorf("Contents after numpy = %v, want %v", response.GetOutputs()[0].GetContents(), tc.contents)
				}
			})
		}
		t.Run(tc.datatype+"/REST in two dimensions", func(t *testing.T) {
			// the data flat, the shape of two dimensions: numpy gives it its shape,
			// and tolist() answers it nested
			code, answer, text := s.post(restBody(tc, "numpy", fmt.Sprintf("[%d,1]", tc.count), tc.json))
			if code != http.StatusOK {
				t.Fatalf("Inference = %d %s", code, text)
			}
			output := answer.Outputs[0]
			if output.Parameters["np_shape"] != fmt.Sprintf("[%d, 1]", tc.count) || fmt.Sprint(output.Shape) != fmt.Sprintf("[%d 1]", tc.count) {
				t.Errorf("numpy shape = %v, shape of the output = %v", output.Parameters["np_shape"], output.Shape)
			}
			if !strings.HasPrefix(strings.TrimSpace(string(output.Data)), "[[") && tc.count > 0 {
				t.Errorf("Data = %s, want it nested", output.Data)
			}
			sameJSONElements(t, tc, string(output.Data))
		})
	}

	// numpy objects are not JSON: a function converts them, with tolist()
	for _, reply := range []string{"numpy_objects", "numpy_scalars"} {
		t.Run(reply, func(t *testing.T) {
			code, _, text := s.post(fmt.Sprintf(`{"parameters":{"reply":%q},"inputs":[{"name":"x","datatype":"FP32","shape":[1],"data":[1]}]}`, reply))
			if code != http.StatusInternalServerError {
				t.Errorf("Inference = %d %s, want the error of the function", code, text)
			}
		})
	}
}
