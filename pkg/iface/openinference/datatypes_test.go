/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

package openinference

// The datatype matrix: every datatype of the protocol, with values at the ends
// of its range, on every way into a workload and out of it.
//
//	in:  REST (flat and nested JSON), gRPC typed contents, gRPC raw contents
//	out: REST, gRPC typed contents, gRPC raw contents
//
// once towards a function, which takes and gives the JSON form, and once
// towards a workload that takes packed tensors. The three forms of each case
// (JSON, typed contents, raw bytes) are written by hand, so the conversions
// are checked against the protocol and not against each other.

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/core"
	pb "github.com/scc-digitalhub/digitalhub-serverless/pkg/proto/inference/v2"
)

// datatypeCase is one tensor in the three forms of the protocol.
type datatypeCase struct {
	datatype string
	// json holds the elements as a flat JSON array: what REST carries and what
	// a function takes and gives.
	json string
	// raw holds the same elements in the raw layout: little-endian, row-major,
	// BYTES elements each after their 4-byte length.
	raw []byte
	// contents holds the same elements in the typed field of the datatype;
	// nil where the protocol has none (FP16, BF16).
	contents *pb.InferTensorContents
	count    int
}

func le16(values ...uint16) []byte {
	raw := []byte{}
	for _, value := range values {
		raw = binary.LittleEndian.AppendUint16(raw, value)
	}
	return raw
}

func le32(values ...uint32) []byte {
	raw := []byte{}
	for _, value := range values {
		raw = binary.LittleEndian.AppendUint32(raw, value)
	}
	return raw
}

func le64(values ...uint64) []byte {
	raw := []byte{}
	for _, value := range values {
		raw = binary.LittleEndian.AppendUint64(raw, value)
	}
	return raw
}

// floatsJSON writes floats with every digit of their exact value, as a client
// that holds them as doubles does.
func floatsJSON(values ...float64) string {
	parts := make([]string, len(values))
	for i, value := range values {
		parts[i] = strconv.FormatFloat(value, 'g', -1, 64)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func lengthPrefixed(elements ...string) []byte {
	raw := []byte{}
	for _, element := range elements {
		raw = binary.LittleEndian.AppendUint32(raw, uint32(len(element)))
		raw = append(raw, element...)
	}
	return raw
}

var (
	fp32Values = []float32{
		0, float32(math.Copysign(0, -1)), 1.5, -2.25, 0.1,
		math.MaxFloat32, -math.MaxFloat32, math.SmallestNonzeroFloat32,
	}
	fp64Values = []float64{
		0, math.Copysign(0, -1), 1.5, -2.25, 0.1,
		math.MaxFloat64, -math.MaxFloat64, math.SmallestNonzeroFloat64, 9007199254740993,
	}
	// half precision: zero, 1.5, -2, the largest, the smallest normal and the
	// smallest subnormal, by their bits
	fp16Bits   = []uint16{0x0000, 0x8000, 0x3e00, 0xc000, 0x7bff, 0xfbff, 0x0400, 0x0001}
	fp16Values = []float64{0, math.Copysign(0, -1), 1.5, -2, 65504, -65504, math.Ldexp(1, -14), math.Ldexp(1, -24)}
	// bfloat16: the upper half of a float32
	bf16Bits = []uint16{0x0000, 0x8000, 0x3fc0, 0xc000, 0x7f7f, 0x0080, 0x0001}
)

func bf16Values() []float64 {
	values := make([]float64, len(bf16Bits))
	for i, bits := range bf16Bits {
		values[i] = float64(math.Float32frombits(uint32(bits) << 16))
	}
	return values
}

func widen(values []float32) []float64 {
	wide := make([]float64, len(values))
	for i, value := range values {
		wide[i] = float64(value)
	}
	return wide
}

func fp32Raw() []byte {
	raw := []byte{}
	for _, value := range fp32Values {
		raw = binary.LittleEndian.AppendUint32(raw, math.Float32bits(value))
	}
	return raw
}

func fp64Raw() []byte {
	raw := []byte{}
	for _, value := range fp64Values {
		raw = binary.LittleEndian.AppendUint64(raw, math.Float64bits(value))
	}
	return raw
}

// datatypeCases covers the fourteen datatypes of the protocol.
func datatypeCases() []datatypeCase {
	return []datatypeCase{
		{
			datatype: "BOOL", json: `[true,false,true]`, count: 3,
			raw:      []byte{1, 0, 1},
			contents: &pb.InferTensorContents{BoolContents: []bool{true, false, true}},
		},
		{
			datatype: "INT8", json: `[-128,-1,0,127]`, count: 4,
			raw:      []byte{0x80, 0xff, 0x00, 0x7f},
			contents: &pb.InferTensorContents{IntContents: []int32{-128, -1, 0, 127}},
		},
		{
			datatype: "INT16", json: `[-32768,-1,0,32767]`, count: 4,
			raw:      le16(0x8000, 0xffff, 0x0000, 0x7fff),
			contents: &pb.InferTensorContents{IntContents: []int32{-32768, -1, 0, 32767}},
		},
		{
			datatype: "INT32", json: `[-2147483648,-1,0,2147483647]`, count: 4,
			raw:      le32(0x80000000, 0xffffffff, 0, 0x7fffffff),
			contents: &pb.InferTensorContents{IntContents: []int32{math.MinInt32, -1, 0, math.MaxInt32}},
		},
		{
			// beyond what a double holds exactly: the digits must survive
			datatype: "INT64", json: `[-9223372036854775808,-9007199254740993,-1,0,9007199254740993,9223372036854775807]`, count: 6,
			raw: le64(0x8000000000000000, 0xffdfffffffffffff, 0xffffffffffffffff, 0, 0x0020000000000001, 0x7fffffffffffffff),
			contents: &pb.InferTensorContents{Int64Contents: []int64{
				math.MinInt64, -9007199254740993, -1, 0, 9007199254740993, math.MaxInt64,
			}},
		},
		{
			datatype: "UINT8", json: `[0,1,128,255]`, count: 4,
			raw:      []byte{0, 1, 128, 255},
			contents: &pb.InferTensorContents{UintContents: []uint32{0, 1, 128, 255}},
		},
		{
			datatype: "UINT16", json: `[0,1,32768,65535]`, count: 4,
			raw:      le16(0, 1, 0x8000, 0xffff),
			contents: &pb.InferTensorContents{UintContents: []uint32{0, 1, 32768, 65535}},
		},
		{
			datatype: "UINT32", json: `[0,1,2147483648,4294967295]`, count: 4,
			raw:      le32(0, 1, 0x80000000, 0xffffffff),
			contents: &pb.InferTensorContents{UintContents: []uint32{0, 1, 2147483648, math.MaxUint32}},
		},
		{
			datatype: "UINT64", json: `[0,1,9007199254740993,9223372036854775808,18446744073709551615]`, count: 5,
			raw:      le64(0, 1, 0x0020000000000001, 0x8000000000000000, 0xffffffffffffffff),
			contents: &pb.InferTensorContents{Uint64Contents: []uint64{0, 1, 9007199254740993, 9223372036854775808, math.MaxUint64}},
		},
		{
			datatype: "FP16", json: floatsJSON(fp16Values...), count: len(fp16Bits),
			raw: le16(fp16Bits...),
		},
		{
			datatype: "BF16", json: floatsJSON(bf16Values()...), count: len(bf16Bits),
			raw: le16(bf16Bits...),
		},
		{
			datatype: "FP32", json: floatsJSON(widen(fp32Values)...), count: len(fp32Values),
			raw:      fp32Raw(),
			contents: &pb.InferTensorContents{Fp32Contents: fp32Values},
		},
		{
			datatype: "FP64", json: floatsJSON(fp64Values...), count: len(fp64Values),
			raw:      fp64Raw(),
			contents: &pb.InferTensorContents{Fp64Contents: fp64Values},
		},
		{
			// text: plain strings in JSON, with an empty one and more bytes than characters
			datatype: "BYTES", json: `["hello","","héllo wörld ✓","a\"b\\c\n"]`, count: 4,
			raw: lengthPrefixed("hello", "", "héllo wörld ✓", "a\"b\\c\n"),
			contents: &pb.InferTensorContents{BytesContents: [][]byte{
				[]byte("hello"), {}, []byte("héllo wörld ✓"), []byte("a\"b\\c\n"),
			}},
		},
	}
}

func TestTheMatrixCoversEveryDatatype(t *testing.T) {
	covered := map[string]bool{}
	for _, dc := range datatypeCases() {
		covered[dc.datatype] = true
	}
	for name := range datatypes {
		require.True(t, covered[name], "datatype %s has no case in the matrix", name)
	}
	require.Len(t, covered, len(datatypes))
}

// compactJSON removes the insignificant white space of a JSON text.
func compactJSON(t *testing.T, text string) string {
	t.Helper()
	var buffer strings.Builder
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var value any
	require.NoError(t, decoder.Decode(&value), text)
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	require.NoError(t, encoder.Encode(value))
	return strings.TrimSpace(buffer.String())
}

// flattenJSON returns the elements of JSON tensor data in row-major order:
// json.Number, bool, string or nil.
func flattenJSON(t *testing.T, text string) []any {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var value any
	require.NoError(t, decoder.Decode(&value), text)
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

// requireSameElements checks JSON tensor data against the JSON of a case, at
// the precision of the datatype: integers digit by digit, floats bit by bit
// once narrowed to the width of the datatype.
func requireSameElements(t *testing.T, dc datatypeCase, got string) {
	t.Helper()
	want, have := flattenJSON(t, dc.json), flattenJSON(t, got)
	require.Len(t, have, len(want), "elements of %s in %s", dc.datatype, got)
	for i := range want {
		switch {
		case dc.datatype == "BOOL" || dc.datatype == "BYTES":
			require.Equal(t, want[i], have[i], "%s element %d", dc.datatype, i)
		case strings.Contains(dc.datatype, "INT"):
			wanted, ok := new(big.Int).SetString(string(want[i].(json.Number)), 10)
			require.True(t, ok)
			number, isNumber := have[i].(json.Number)
			require.True(t, isNumber, "%s element %d is %T %v", dc.datatype, i, have[i], have[i])
			having, ok := new(big.Int).SetString(string(number), 10)
			require.True(t, ok, "%s element %d is not written as an integer: %s", dc.datatype, i, number)
			require.Zero(t, wanted.Cmp(having), "%s element %d: want %s, got %s", dc.datatype, i, wanted, having)
		default:
			number, isNumber := have[i].(json.Number)
			require.True(t, isNumber, "%s element %d is %T %v", dc.datatype, i, have[i], have[i])
			wanted, err := strconv.ParseFloat(string(want[i].(json.Number)), 64)
			require.NoError(t, err)
			having, err := strconv.ParseFloat(string(number), 64)
			require.NoError(t, err)
			if dc.datatype == "FP64" {
				require.Equal(t, math.Float64bits(wanted), math.Float64bits(having), "FP64 element %d: want %v, got %s", i, wanted, number)
			} else {
				require.Equal(t, math.Float32bits(float32(wanted)), math.Float32bits(float32(having)),
					"%s element %d: want %v, got %s", dc.datatype, i, wanted, number)
			}
		}
	}
}

// eventTensor is a tensor as a function finds it in the body of its event.
type eventTensor struct {
	Name       string          `json:"name"`
	Datatype   string          `json:"datatype"`
	Shape      json.RawMessage `json:"shape"`
	Parameters map[string]any  `json:"parameters"`
	Data       json.RawMessage `json:"data"`
}

type eventBody struct {
	ID         string          `json:"id"`
	Parameters map[string]any  `json:"parameters"`
	Inputs     []eventTensor   `json:"inputs"`
	Outputs    json.RawMessage `json:"outputs"`
}

func decodeEvent(t *testing.T, body []byte) eventBody {
	t.Helper()
	var event eventBody
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.UseNumber()
	require.NoError(t, decoder.Decode(&event), string(body))
	return event
}

func restRequest(dc datatypeCase, shape, data string) string {
	return fmt.Sprintf(`{"id":"m1","inputs":[{"name":"x","datatype":%q,"shape":%s,"data":%s}]}`, dc.datatype, shape, data)
}

func functionReply(dc datatypeCase, shape, data string) string {
	return fmt.Sprintf(`{"outputs":[{"name":"y","datatype":%q,"shape":%s,"data":%s}]}`, dc.datatype, shape, data)
}

func grpcTyped(dc datatypeCase) *pb.ModelInferRequest {
	return &pb.ModelInferRequest{
		ModelName: "test-model", Id: "m1",
		Inputs: []*pb.ModelInferRequest_InferInputTensor{{
			Name: "x", Datatype: dc.datatype, Shape: []int64{int64(dc.count)}, Contents: dc.contents,
		}},
	}
}

func grpcRaw(dc datatypeCase) *pb.ModelInferRequest {
	return &pb.ModelInferRequest{
		ModelName: "test-model", Id: "m1",
		Inputs: []*pb.ModelInferRequest_InferInputTensor{{
			Name: "x", Datatype: dc.datatype, Shape: []int64{int64(dc.count)},
		}},
		RawInputContents: [][]byte{dc.raw},
	}
}

// What a function finds in its event, for a tensor that came in each form.
func TestEveryDatatypeReachesAFunction(t *testing.T) {
	for _, dc := range datatypeCases() {
		flat := fmt.Sprintf("[%d]", dc.count)
		t.Run(dc.datatype+"/REST flat", func(t *testing.T) {
			oi, function := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
			recorder := postInfer(oi, restRequest(dc, flat, dc.json))
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			tensor := decodeEvent(t, function.body).Inputs[0]
			require.Equal(t, dc.datatype, tensor.Datatype)
			require.Equal(t, flat, string(tensor.Shape))
			// REST does not rewrite the data: a function reads what the client wrote
			require.Equal(t, compactJSON(t, dc.json), compactJSON(t, string(tensor.Data)))
		})
		t.Run(dc.datatype+"/REST nested", func(t *testing.T) {
			oi, function := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
			nested := fmt.Sprintf("[1,%d]", dc.count)
			recorder := postInfer(oi, restRequest(dc, nested, "["+dc.json+"]"))
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			tensor := decodeEvent(t, function.body).Inputs[0]
			require.Equal(t, nested, string(tensor.Shape))
			require.Equal(t, compactJSON(t, "["+dc.json+"]"), compactJSON(t, string(tensor.Data)), "the nesting is kept")
		})
		t.Run(dc.datatype+"/gRPC typed", func(t *testing.T) {
			oi, function := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
			server := &grpcInferenceServer{trigger: oi}
			if dc.contents == nil {
				// no typed field: the tensor can only come as raw contents
				request := grpcTyped(dc)
				request.Inputs[0].Shape = []int64{1}
				request.Inputs[0].Contents = &pb.InferTensorContents{Fp32Contents: []float32{1}}
				_, err := server.ModelInfer(context.Background(), request)
				require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
				require.Nil(t, function.body, "the function must not be called")
				return
			}
			_, err := server.ModelInfer(context.Background(), grpcTyped(dc))
			require.NoError(t, err)
			tensor := decodeEvent(t, function.body).Inputs[0]
			require.Equal(t, dc.datatype, tensor.Datatype)
			require.Equal(t, flat, string(tensor.Shape))
			requireSameElements(t, dc, string(tensor.Data))
		})
		t.Run(dc.datatype+"/gRPC raw", func(t *testing.T) {
			oi, function := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
			_, err := (&grpcInferenceServer{trigger: oi}).ModelInfer(context.Background(), grpcRaw(dc))
			require.NoError(t, err)
			tensor := decodeEvent(t, function.body).Inputs[0]
			require.Equal(t, dc.datatype, tensor.Datatype)
			require.Equal(t, flat, string(tensor.Shape))
			requireSameElements(t, dc, string(tensor.Data))
		})
	}
}

// What a client gets, in each form, for a tensor a function answers.
func TestEveryDatatypeComesBackFromAFunction(t *testing.T) {
	for _, dc := range datatypeCases() {
		flat := fmt.Sprintf("[%d]", dc.count)
		reply := functionReply(dc, flat, dc.json)
		t.Run(dc.datatype+"/REST", func(t *testing.T) {
			oi, _ := newScriptedTrigger(t, http.StatusOK, reply)
			recorder := postInfer(oi, `{"inputs":[{"name":"x","datatype":"FP32","shape":[1],"data":[1]}]}`)
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			var answer struct {
				Outputs []eventTensor `json:"outputs"`
			}
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &answer))
			require.Len(t, answer.Outputs, 1)
			require.Equal(t, dc.datatype, answer.Outputs[0].Datatype)
			require.Equal(t, flat, string(answer.Outputs[0].Shape))
			// the data is written back as the function wrote it
			require.Equal(t, compactJSON(t, dc.json), compactJSON(t, string(answer.Outputs[0].Data)))
		})
		t.Run(dc.datatype+"/gRPC typed", func(t *testing.T) {
			response, err := grpcReply(t, reply)
			require.NoError(t, err)
			require.Len(t, response.Outputs, 1)
			require.Equal(t, dc.datatype, response.Outputs[0].Datatype)
			require.Equal(t, []int64{int64(dc.count)}, response.Outputs[0].Shape)
			if dc.contents == nil {
				// no typed field: the output can only go as raw contents
				require.Nil(t, response.Outputs[0].Contents)
				require.Equal(t, [][]byte{dc.raw}, response.RawOutputContents)
				return
			}
			require.Empty(t, response.RawOutputContents)
			require.True(t, proto.Equal(dc.contents, response.Outputs[0].Contents),
				"want %v, got %v", dc.contents, response.Outputs[0].Contents)
		})
		t.Run(dc.datatype+"/gRPC raw", func(t *testing.T) {
			oi, _ := newScriptedTrigger(t, http.StatusOK, reply)
			// the client sent raw contents, so it reads raw contents
			response, err := (&grpcInferenceServer{trigger: oi}).ModelInfer(context.Background(), &pb.ModelInferRequest{
				ModelName:        "test-model",
				Inputs:           []*pb.ModelInferRequest_InferInputTensor{{Name: "x", Datatype: "FP32", Shape: []int64{1}}},
				RawInputContents: [][]byte{le32(math.Float32bits(1))},
			})
			require.NoError(t, err)
			require.Nil(t, response.Outputs[0].Contents)
			require.Equal(t, [][]byte{dc.raw}, response.RawOutputContents)
		})
		t.Run(dc.datatype+"/nested reply", func(t *testing.T) {
			// as ndarray.tolist() writes a tensor of more than one dimension
			oi, _ := newScriptedTrigger(t, http.StatusOK, functionReply(dc, fmt.Sprintf("[1,%d]", dc.count), "["+dc.json+"]"))
			response, err := (&grpcInferenceServer{trigger: oi}).ModelInfer(context.Background(), &pb.ModelInferRequest{
				ModelName:        "test-model",
				Inputs:           []*pb.ModelInferRequest_InferInputTensor{{Name: "x", Datatype: "FP32", Shape: []int64{1}}},
				RawInputContents: [][]byte{le32(math.Float32bits(1))},
			})
			require.NoError(t, err)
			require.Equal(t, []int64{1, int64(dc.count)}, response.Outputs[0].Shape)
			require.Equal(t, [][]byte{dc.raw}, response.RawOutputContents, "row-major order")
		})
	}
}

// echoFunction answers every input as an output, as a function written in
// Python does with the tensors of its event: it only moves JSON.
type echoFunction struct{}

func (echoFunction) Invoke(_ context.Context, event *core.Event) (*core.Response, error) {
	var request struct {
		ID     string            `json:"id"`
		Inputs []json.RawMessage `json:"inputs"`
	}
	if err := json.Unmarshal(event.Body, &request); err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]any{"id": request.ID, "outputs": request.Inputs})
	if err != nil {
		return nil, err
	}
	return &core.Response{StatusCode: http.StatusOK, ContentType: "application/json", Body: body}, nil
}
func (echoFunction) Ready(context.Context) error { return nil }
func (echoFunction) Close(context.Context) error { return nil }

// The whole way: binary in, the JSON form through a function, binary out. Not
// one bit may change, for any datatype.
func TestEveryDatatypeSurvivesTheJSONFormBitForBit(t *testing.T) {
	oi := createTestOpenInferenceTrigger(t)
	oi.setWorkload(echoFunction{})
	server := &grpcInferenceServer{trigger: oi}

	for _, dc := range datatypeCases() {
		t.Run(dc.datatype+"/raw to raw", func(t *testing.T) {
			response, err := server.ModelInfer(context.Background(), grpcRaw(dc))
			require.NoError(t, err)
			require.Equal(t, [][]byte{dc.raw}, response.RawOutputContents)
			require.Equal(t, dc.datatype, response.Outputs[0].Datatype)
			require.Equal(t, []int64{int64(dc.count)}, response.Outputs[0].Shape)
			require.Equal(t, "x", response.Outputs[0].Name)
		})
		if dc.contents == nil {
			continue
		}
		t.Run(dc.datatype+"/typed to typed", func(t *testing.T) {
			response, err := server.ModelInfer(context.Background(), grpcTyped(dc))
			require.NoError(t, err)
			require.True(t, proto.Equal(dc.contents, response.Outputs[0].Contents),
				"want %v, got %v", dc.contents, response.Outputs[0].Contents)
		})
	}

	t.Run("all datatypes in one request", func(t *testing.T) {
		request := &pb.ModelInferRequest{ModelName: "test-model", Id: "all"}
		want := [][]byte{}
		for _, dc := range datatypeCases() {
			request.Inputs = append(request.Inputs, &pb.ModelInferRequest_InferInputTensor{
				Name: "in_" + dc.datatype, Datatype: dc.datatype, Shape: []int64{int64(dc.count)},
			})
			request.RawInputContents = append(request.RawInputContents, dc.raw)
			want = append(want, dc.raw)
		}
		response, err := server.ModelInfer(context.Background(), request)
		require.NoError(t, err)
		require.Equal(t, "all", response.Id)
		require.Equal(t, want, response.RawOutputContents)
		for i, dc := range datatypeCases() {
			require.Equal(t, "in_"+dc.datatype, response.Outputs[i].Name, "the order of the tensors is kept")
			require.Equal(t, dc.datatype, response.Outputs[i].Datatype)
		}
	})
}

// A workload that takes tensors gets every datatype packed, whatever the form
// the client used, and its packed outputs go back in the form the client reads.
func TestEveryDatatypeOnTheTypedPath(t *testing.T) {
	for _, dc := range datatypeCases() {
		// typed gRPC contents exist for the datatypes that have a typed field
		packable := dc.contents != nil

		t.Run(dc.datatype+"/REST", func(t *testing.T) {
			workload := &tensorWorkload{}
			oi := typedServer(t, workload).trigger
			recorder := postInfer(oi, restRequest(dc, fmt.Sprintf("[%d]", dc.count), dc.json))
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			require.Equal(t, dc.raw, workload.request.Inputs[0].Raw, "the JSON data, packed")
			require.Equal(t, dc.datatype, workload.request.Inputs[0].Datatype)
			require.Equal(t, []int64{int64(dc.count)}, workload.request.Inputs[0].Shape)

			var answer struct {
				Outputs []eventTensor `json:"outputs"`
			}
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &answer))
			require.Equal(t, dc.datatype, answer.Outputs[0].Datatype)
			requireSameElements(t, dc, string(answer.Outputs[0].Data))
		})
		t.Run(dc.datatype+"/REST nested", func(t *testing.T) {
			workload := &tensorWorkload{}
			oi := typedServer(t, workload).trigger
			recorder := postInfer(oi, restRequest(dc, fmt.Sprintf("[1,%d]", dc.count), "["+dc.json+"]"))
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			require.Equal(t, dc.raw, workload.request.Inputs[0].Raw)
			require.Equal(t, []int64{1, int64(dc.count)}, workload.request.Inputs[0].Shape)
		})
		t.Run(dc.datatype+"/gRPC typed", func(t *testing.T) {
			workload := &tensorWorkload{}
			server := typedServer(t, workload)
			request := grpcTyped(dc)
			if !packable {
				request.Inputs[0].Shape = []int64{1}
				request.Inputs[0].Contents = &pb.InferTensorContents{Fp32Contents: []float32{1}}
				_, err := server.ModelInfer(context.Background(), request)
				require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
				require.Nil(t, workload.request, "the workload must not be called")
				return
			}
			response, err := server.ModelInfer(context.Background(), request)
			require.NoError(t, err)
			require.Equal(t, dc.raw, workload.request.Inputs[0].Raw, "the typed contents, packed")
			require.True(t, proto.Equal(dc.contents, response.Outputs[0].Contents),
				"want %v, got %v", dc.contents, response.Outputs[0].Contents)
			require.Empty(t, response.RawOutputContents)
		})
		t.Run(dc.datatype+"/gRPC raw", func(t *testing.T) {
			workload := &tensorWorkload{}
			server := typedServer(t, workload)
			response, err := server.ModelInfer(context.Background(), grpcRaw(dc))
			require.NoError(t, err)
			require.Equal(t, dc.raw, workload.request.Inputs[0].Raw)
			if len(dc.raw) > 0 {
				require.Same(t, &dc.raw[0], &workload.request.Inputs[0].Raw[0], "raw contents are handed over, not copied")
			}
			require.Equal(t, [][]byte{dc.raw}, response.RawOutputContents)
			require.Nil(t, response.Outputs[0].Contents)
		})
	}
}

// The pack and unpack of typed contents are inverses for every datatype that
// has them, and say so for those that do not.
func TestContentsAndRawAreInverses(t *testing.T) {
	for _, dc := range datatypeCases() {
		t.Run(dc.datatype, func(t *testing.T) {
			if dc.contents == nil {
				_, err := contentsToRaw(dc.datatype, &pb.InferTensorContents{Fp32Contents: []float32{1}})
				require.ErrorContains(t, err, "must use raw_input_contents")
				_, err = rawToContents(dc.datatype, dc.raw)
				require.ErrorContains(t, err, "no typed contents")
				return
			}
			raw, err := contentsToRaw(dc.datatype, dc.contents)
			require.NoError(t, err)
			require.Equal(t, dc.raw, raw)
			contents, err := rawToContents(dc.datatype, dc.raw)
			require.NoError(t, err)
			require.True(t, proto.Equal(dc.contents, contents), "want %v, got %v", dc.contents, contents)

			// no contents at all is an empty tensor
			raw, err = contentsToRaw(dc.datatype, nil)
			require.NoError(t, err)
			require.Empty(t, raw)

			// contents that are not whole elements
			if size := len(dc.raw) / dc.count; dc.datatype != "BYTES" && size > 1 {
				_, err := rawToContents(dc.datatype, dc.raw[:len(dc.raw)-1])
				require.ErrorContains(t, err, "not a whole number of "+dc.datatype)
			}
		})
	}
	for _, name := range []string{"", "fp32", "FP8"} {
		_, err := contentsToRaw(name, &pb.InferTensorContents{})
		require.Error(t, err, name)
		_, err = rawToContents(name, []byte{})
		require.Error(t, err, name)
	}
	_, err := rawToContents("BYTES", []byte{9, 0, 0, 0, 'a'})
	require.ErrorContains(t, err, "exceeds")
}

// On the typed path a client that sent typed contents reads typed contents,
// unless an output has no typed field: then every output is raw, as the
// protocol wants.
func TestTypedPathAnswersHalfPrecisionRaw(t *testing.T) {
	workload := &tensorWorkload{infer: func(*core.InferRequest) (*core.InferResponse, error) {
		return &core.InferResponse{Outputs: []core.Tensor{
			{Name: "h", Datatype: "FP16", Shape: []int64{2}, Raw: le16(0x3c00, 0xc000)},
			{Name: "f", Datatype: "FP32", Shape: []int64{1}, Raw: le32(math.Float32bits(1.5))},
		}}, nil
	}}
	server := typedServer(t, workload)
	response, err := server.ModelInfer(context.Background(), &pb.ModelInferRequest{
		ModelName: "test-model",
		Inputs: []*pb.ModelInferRequest_InferInputTensor{{
			Name: "x", Datatype: "FP32", Shape: []int64{1}, Contents: &pb.InferTensorContents{Fp32Contents: []float32{1}},
		}},
		Outputs: []*pb.ModelInferRequest_InferRequestedOutputTensor{{Name: "h"}, {Name: "f"}},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"h", "f"}, workload.request.Outputs, "the outputs the client asks for")
	require.Equal(t, [][]byte{le16(0x3c00, 0xc000), le32(math.Float32bits(1.5))}, response.RawOutputContents)
	require.Nil(t, response.Outputs[0].Contents)
	require.Nil(t, response.Outputs[1].Contents)

	// over REST half precision is numbers
	recorder := postInfer(server.trigger, `{"inputs":[{"name":"x","datatype":"FP32","shape":[1],"data":[1]}]}`)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Contains(t, recorder.Body.String(), `"data":[1.0,-2.0]`)
	require.Contains(t, recorder.Body.String(), `"data":[1.5]`)
}

// An output that is not what its datatype and shape say is the workload's
// fault: an internal error, not a wrong tensor for the client.
func TestTypedPathRefusesMalformedOutputs(t *testing.T) {
	for name, output := range map[string]core.Tensor{
		"half an element":     {Name: "y", Datatype: "FP32", Shape: []int64{1}, Raw: []byte{1, 2}},
		"an unknown datatype": {Name: "y", Datatype: "FP8", Shape: []int64{1}, Raw: []byte{1}},
		"a cut text element":  {Name: "y", Datatype: "BYTES", Shape: []int64{1}, Raw: []byte{5, 0, 0, 0, 'a'}},
	} {
		workload := &tensorWorkload{infer: func(*core.InferRequest) (*core.InferResponse, error) {
			return &core.InferResponse{Outputs: []core.Tensor{output}}, nil
		}}
		server := typedServer(t, workload)
		_, err := server.ModelInfer(context.Background(), &pb.ModelInferRequest{
			ModelName: "test-model",
			Inputs: []*pb.ModelInferRequest_InferInputTensor{{
				Name: "x", Datatype: "FP32", Shape: []int64{1}, Contents: &pb.InferTensorContents{Fp32Contents: []float32{1}},
			}},
		})
		require.Equal(t, codes.Internal, status.Code(err), "%s: %v", name, err)
		recorder := postInfer(server.trigger, `{"inputs":[{"name":"x","datatype":"FP32","shape":[1],"data":[1]}]}`)
		require.Equal(t, http.StatusInternalServerError, recorder.Code, name)
	}
}

// BYTES that are not text: base64 in the JSON form, marked with the
// content_type parameter of the tensor; the bytes themselves in the binary forms.
func TestBinaryBytesOnEveryPath(t *testing.T) {
	elements := [][]byte{{0xff, 0x00, 0xfe}, {}, []byte("text"), {0x80}}
	raw := []byte{}
	for _, element := range elements {
		raw = binary.LittleEndian.AppendUint32(raw, uint32(len(element)))
		raw = append(raw, element...)
	}
	const encoded = `["/wD+","","dGV4dA==","gA=="]`
	binaryCase := datatypeCase{datatype: "BYTES", json: encoded, raw: raw, count: 4,
		contents: &pb.InferTensorContents{BytesContents: elements}}

	for name, request := range map[string]*pb.ModelInferRequest{"typed": grpcTyped(binaryCase), "raw": grpcRaw(binaryCase)} {
		t.Run("gRPC "+name+" to a function", func(t *testing.T) {
			oi, function := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
			_, err := (&grpcInferenceServer{trigger: oi}).ModelInfer(context.Background(), request)
			require.NoError(t, err)
			tensor := decodeEvent(t, function.body).Inputs[0]
			require.Equal(t, encoded, compactJSON(t, string(tensor.Data)), "every element is base64 when one is not text")
			require.Equal(t, "base64", tensor.Parameters["content_type"])
		})
	}
	t.Run("REST to a function", func(t *testing.T) {
		oi, function := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
		recorder := postInfer(oi, `{"inputs":[{"name":"x","datatype":"BYTES","shape":[4],"parameters":{"content_type":"base64"},"data":`+encoded+`}]}`)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		tensor := decodeEvent(t, function.body).Inputs[0]
		require.Equal(t, encoded, compactJSON(t, string(tensor.Data)))
		require.Equal(t, "base64", tensor.Parameters["content_type"])
	})
	t.Run("REST with invalid base64", func(t *testing.T) {
		oi, function := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
		recorder := postInfer(oi, `{"inputs":[{"name":"x","datatype":"BYTES","shape":[1],"parameters":{"content_type":"base64"},"data":["not base64!"]}]}`)
		require.Equal(t, http.StatusBadRequest, recorder.Code)
		require.Nil(t, function.body)
	})

	reply := `{"outputs":[{"name":"y","datatype":"BYTES","shape":[4],"parameters":{"content_type":"base64","kept":"yes"},"data":` + encoded + `}]}`
	t.Run("a function to gRPC typed", func(t *testing.T) {
		response, err := grpcReply(t, reply)
		require.NoError(t, err)
		require.Equal(t, elements, response.Outputs[0].Contents.BytesContents)
		require.NotContains(t, response.Outputs[0].Parameters, "content_type", "the bytes are decoded: the mark does not apply any more")
		require.Equal(t, "yes", response.Outputs[0].Parameters["kept"].GetStringParam())
	})
	t.Run("a function to gRPC raw", func(t *testing.T) {
		oi, _ := newScriptedTrigger(t, http.StatusOK, reply)
		response, err := (&grpcInferenceServer{trigger: oi}).ModelInfer(context.Background(), grpcRaw(binaryCase))
		require.NoError(t, err)
		require.Equal(t, [][]byte{raw}, response.RawOutputContents)
	})
	t.Run("a function to REST", func(t *testing.T) {
		oi, _ := newScriptedTrigger(t, http.StatusOK, reply)
		recorder := postInfer(oi, `{"inputs":[{"name":"x","datatype":"FP32","shape":[1],"data":[1]}]}`)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		var answer struct {
			Outputs []eventTensor `json:"outputs"`
		}
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &answer))
		require.Equal(t, encoded, compactJSON(t, string(answer.Outputs[0].Data)), "REST keeps the base64 and its mark")
		require.Equal(t, "base64", answer.Outputs[0].Parameters["content_type"])
	})
	t.Run("without the mark the strings are the bytes", func(t *testing.T) {
		response, err := grpcReply(t, `{"outputs":[{"name":"y","datatype":"BYTES","shape":[1],"data":["/wD+"]}]}`)
		require.NoError(t, err)
		require.Equal(t, [][]byte{[]byte("/wD+")}, response.Outputs[0].Contents.BytesContents)
	})
	t.Run("the typed path", func(t *testing.T) {
		workload := &tensorWorkload{}
		oi := typedServer(t, workload).trigger
		recorder := postInfer(oi, `{"inputs":[{"name":"x","datatype":"BYTES","shape":[4],"parameters":{"content_type":"base64"},"data":`+encoded+`}]}`)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		require.Equal(t, raw, workload.request.Inputs[0].Raw)
		var answer struct {
			Outputs []eventTensor `json:"outputs"`
		}
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &answer))
		require.Equal(t, encoded, compactJSON(t, string(answer.Outputs[0].Data)))
		require.Equal(t, "base64", answer.Outputs[0].Parameters["content_type"])
	})
}

// badElements are JSON values that are not an element of the datatype.
var badElements = map[string][]string{
	"BOOL":   {`1`, `0`, `"true"`, `null`, `1.0`},
	"INT8":   {`128`, `-129`, `1.5`, `"1"`, `true`, `null`, `1e3`, `"NaN"`},
	"INT16":  {`32768`, `-32769`, `0.5`, `"1"`, `false`, `null`},
	"INT32":  {`2147483648`, `-2147483649`, `1e10`, `"1"`, `null`},
	"INT64":  {`9223372036854775808`, `-9223372036854775809`, `1e19`, `0.1`, `"1"`, `null`},
	"UINT8":  {`256`, `-1`, `1.5`, `"1"`, `true`, `null`},
	"UINT16": {`65536`, `-1`, `"1"`, `null`},
	"UINT32": {`4294967296`, `-1`, `"1"`, `null`},
	"UINT64": {`18446744073709551616`, `-1`, `1e20`, `0.5`, `"1"`, `null`},
	"FP16":   {`"1.5"`, `true`, `null`, `"nan"`, `"inf"`},
	"BF16":   {`"1.5"`, `true`, `null`},
	"FP32":   {`"1.5"`, `true`, `null`, `"nan"`, `"Inf"`, `""`},
	"FP64":   {`"1.5"`, `false`, `null`, `"+Infinity"`},
	"BYTES":  {`1`, `true`, `null`, `1.5`},
}

// oddElements are JSON values that are an element of the datatype although
// they are not written as one usually is.
var oddElements = map[string][]string{
	"INT8":   {`1.0`, `1e2`, `-0`, `-1.28e2`},
	"INT64":  {`1e18`, `-9.223372036854775808e18`},
	"UINT8":  {`2.55e2`, `0.0`},
	"UINT64": {`1e19`},
	"FP16":   {`1`, `"NaN"`, `"Infinity"`, `"-Infinity"`},
	"BF16":   {`1`, `"NaN"`},
	"FP32":   {`1`, `-0`, `1e-60`, `"NaN"`, `"Infinity"`, `"-Infinity"`},
	"FP64":   {`1`, `"NaN"`, `"Infinity"`, `"-Infinity"`},
	"BYTES":  {`""`, `"null"`, `"1"`},
}

func TestElementsThatAreNotOfTheDatatypeAreRefused(t *testing.T) {
	for _, dc := range datatypeCases() {
		require.NotEmpty(t, badElements[dc.datatype], "datatype %s has no refused elements to test", dc.datatype)
		for _, element := range badElements[dc.datatype] {
			name := fmt.Sprintf("%s/%s", dc.datatype, element)
			t.Run(name+"/in a request", func(t *testing.T) {
				oi, function := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
				recorder := postInfer(oi, restRequest(dc, "[1]", "["+element+"]"))
				require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
				require.Nil(t, function.body, "the function must not be called")
				require.Contains(t, recorder.Body.String(), `\"x\"`, "the error names the tensor")

				// and on the typed path
				workload := &tensorWorkload{}
				recorder = postInfer(typedServer(t, workload).trigger, restRequest(dc, "[1]", "["+element+"]"))
				require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
				require.Nil(t, workload.request)
			})
			t.Run(name+"/in an answer", func(t *testing.T) {
				reply := functionReply(dc, "[1]", "["+element+"]")
				oi, _ := newScriptedTrigger(t, http.StatusOK, reply)
				recorder := postInfer(oi, `{"inputs":[{"name":"x","datatype":"FP32","shape":[1],"data":[1]}]}`)
				require.Equal(t, http.StatusInternalServerError, recorder.Code, recorder.Body.String())
				require.Contains(t, recorder.Body.String(), `\"y\"`, "the error names the tensor")
				_, err := grpcReply(t, reply)
				require.Equal(t, codes.Internal, status.Code(err), "%v", err)
			})
		}
		for _, element := range oddElements[dc.datatype] {
			t.Run(fmt.Sprintf("%s/%s/accepted", dc.datatype, element), func(t *testing.T) {
				oi, function := newScriptedTrigger(t, http.StatusOK, functionReply(dc, "[1]", "["+element+"]"))
				recorder := postInfer(oi, restRequest(dc, "[1]", "["+element+"]"))
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				require.Equal(t, "["+element+"]", compactJSON(t, string(decodeEvent(t, function.body).Inputs[0].Data)))
				_, err := grpcReply(t, functionReply(dc, "[1]", "["+element+"]"))
				require.NoError(t, err)
			})
		}
	}
}

// Non-finite floats have no JSON number. A function names them with the
// strings "NaN", "Infinity" and "-Infinity"; the binary forms get the values.
func TestNonFiniteFloatsFromAFunction(t *testing.T) {
	reply := func(datatype string) string {
		return fmt.Sprintf(`{"outputs":[{"name":"y","datatype":%q,"shape":[3],"data":["NaN","Infinity","-Infinity"]}]}`, datatype)
	}
	rawOf := func(t *testing.T, datatype string) []byte {
		oi, _ := newScriptedTrigger(t, http.StatusOK, reply(datatype))
		response, err := (&grpcInferenceServer{trigger: oi}).ModelInfer(context.Background(), &pb.ModelInferRequest{
			ModelName:        "test-model",
			Inputs:           []*pb.ModelInferRequest_InferInputTensor{{Name: "x", Datatype: "FP32", Shape: []int64{1}}},
			RawInputContents: [][]byte{le32(math.Float32bits(1))},
		})
		require.NoError(t, err)
		return response.RawOutputContents[0]
	}

	t.Run("FP32", func(t *testing.T) {
		response, err := grpcReply(t, reply("FP32"))
		require.NoError(t, err)
		values := response.Outputs[0].Contents.Fp32Contents
		require.True(t, math.IsNaN(float64(values[0])))
		require.True(t, math.IsInf(float64(values[1]), 1))
		require.True(t, math.IsInf(float64(values[2]), -1))
		raw := rawOf(t, "FP32")
		require.True(t, math.IsNaN(float64(math.Float32frombits(binary.LittleEndian.Uint32(raw)))))
		require.Equal(t, le32(0x7f800000, 0xff800000), raw[4:])
	})
	t.Run("FP64", func(t *testing.T) {
		response, err := grpcReply(t, reply("FP64"))
		require.NoError(t, err)
		values := response.Outputs[0].Contents.Fp64Contents
		require.True(t, math.IsNaN(values[0]))
		require.True(t, math.IsInf(values[1], 1))
		require.True(t, math.IsInf(values[2], -1))
		require.Equal(t, le64(0x7ff0000000000000, 0xfff0000000000000), rawOf(t, "FP64")[8:])
	})
	t.Run("FP16", func(t *testing.T) {
		raw := rawOf(t, "FP16")
		require.Equal(t, uint16(0x7c00), binary.LittleEndian.Uint16(raw)&0x7c00, "NaN has every exponent bit")
		require.NotZero(t, binary.LittleEndian.Uint16(raw)&0x03ff, "and a mantissa")
		require.Equal(t, le16(0x7c00, 0xfc00), raw[2:])
	})
	t.Run("BF16", func(t *testing.T) {
		raw := rawOf(t, "BF16")
		require.True(t, math.IsNaN(float64(bfloat16ToFloat32(binary.LittleEndian.Uint16(raw)))))
		require.Equal(t, le16(0x7f80, 0xff80), raw[2:])
	})
	t.Run("REST keeps the strings", func(t *testing.T) {
		oi, _ := newScriptedTrigger(t, http.StatusOK, reply("FP32"))
		recorder := postInfer(oi, `{"inputs":[{"name":"x","datatype":"FP32","shape":[1],"data":[1]}]}`)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		require.Contains(t, recorder.Body.String(), `["NaN","Infinity","-Infinity"]`)
	})
	t.Run("the bare words of Python", func(t *testing.T) {
		// json.dumps(float("nan")) writes NaN, which is not JSON: it is read as the string
		body := `{"outputs":[{"name":"y NaN","datatype":"FP32","shape":[2,2],"data":[[NaN, Infinity], [-Infinity, -1.5e3]]}]}`
		response, err := grpcReply(t, body)
		require.NoError(t, err)
		values := response.Outputs[0].Contents.Fp32Contents
		require.True(t, math.IsNaN(float64(values[0])))
		require.True(t, math.IsInf(float64(values[1]), 1))
		require.True(t, math.IsInf(float64(values[2]), -1))
		require.Equal(t, float32(-1500), values[3])
		require.Equal(t, "y NaN", response.Outputs[0].Name, "a word inside a string is left alone")

		oi, _ := newScriptedTrigger(t, http.StatusOK, body)
		recorder := postInfer(oi, `{"inputs":[{"name":"x","datatype":"FP32","shape":[1],"data":[1]}]}`)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		require.Contains(t, recorder.Body.String(), `"data":[["NaN","Infinity"],["-Infinity",-1.5e3]]`, "REST answers JSON")

		// they are not integers, and nothing else that is not JSON is read
		for _, bad := range []string{
			`{"outputs":[{"name":"y","datatype":"INT32","shape":[1],"data":[NaN]}]}`,
			`{"outputs":[{"name":"y","datatype":"FP32","shape":[1],"data":[nan]}]}`,
			`{"outputs":[{"name":"y","datatype":"FP32","shape":[1],"data":[NaN,]}]}`,
			`{"outputs":[{"name":"y","datatype":"FP32","shape":[1],"data":[+Infinity]}]}`,
			`{"outputs":[{"name":"y","datatype":"FP32","shape":[1],"data":[None]}]}`,
		} {
			_, err := grpcReply(t, bad)
			require.Equal(t, codes.Internal, status.Code(err), bad)
		}
	})
	t.Run("a request must be JSON", func(t *testing.T) {
		oi, function := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
		recorder := postInfer(oi, `{"inputs":[{"name":"x","datatype":"FP32","shape":[1],"data":[NaN]}]}`)
		require.Equal(t, http.StatusBadRequest, recorder.Code)
		require.Nil(t, function.body)
	})
}

func TestQuoteNonFinite(t *testing.T) {
	for given, want := range map[string]string{
		`[NaN]`:                          `["NaN"]`,
		`[Infinity,-Infinity]`:           `["Infinity","-Infinity"]`,
		`{"a":NaN,"b":[1,-Infinity,-2]}`: `{"a":"NaN","b":[1,"-Infinity",-2]}`,
		`NaN`:                            `"NaN"`,
		`[ NaN , Infinity ]`:             `[ "NaN" , "Infinity" ]`,
	} {
		quoted, found := quoteNonFinite([]byte(given))
		require.True(t, found, given)
		require.Equal(t, want, string(quoted), given)
	}
	for _, untouched := range []string{
		`["NaN","Infinity","-Infinity"]`, `{"NaN":1}`, `["a\"NaN"]`, `["\\","NaN"]`, `[1,-2,1e5,true,false,null]`, ``, `["Not a Number"]`,
		`"unterminated NaN`, `["x\`,
	} {
		quoted, found := quoteNonFinite([]byte(untouched))
		require.False(t, found, untouched)
		require.Equal(t, untouched, string(quoted))
	}
	// a word after a string that ends with an escaped backslash
	quoted, found := quoteNonFinite([]byte(`["\\",NaN]`))
	require.True(t, found)
	require.Equal(t, `["\\","NaN"]`, string(quoted))
}

// A float that does not fit the width of its datatype becomes infinity when
// it is packed, as it does in any narrowing of IEEE floats.
func TestNarrowingOfFloats(t *testing.T) {
	for datatype, value := range map[string]string{"FP32": "1e39", "FP16": "70000", "BF16": "1e39"} {
		oi, _ := newScriptedTrigger(t, http.StatusOK,
			fmt.Sprintf(`{"outputs":[{"name":"y","datatype":%q,"shape":[2],"data":[%s,-%s]}]}`, datatype, value, value))
		response, err := (&grpcInferenceServer{trigger: oi}).ModelInfer(context.Background(), &pb.ModelInferRequest{
			ModelName:        "test-model",
			Inputs:           []*pb.ModelInferRequest_InferInputTensor{{Name: "x", Datatype: "FP32", Shape: []int64{1}}},
			RawInputContents: [][]byte{le32(math.Float32bits(1))},
		})
		require.NoError(t, err, datatype)
		switch datatype {
		case "FP32":
			require.Equal(t, le32(0x7f800000, 0xff800000), response.RawOutputContents[0])
		case "FP16":
			require.Equal(t, le16(0x7c00, 0xfc00), response.RawOutputContents[0])
		case "BF16":
			require.Equal(t, le16(0x7f80, 0xff80), response.RawOutputContents[0])
		}
	}
	// a decimal that is not a float32 is rounded to the nearest one
	response, err := grpcReply(t, `{"outputs":[{"name":"y","datatype":"FP32","shape":[2],"data":[0.1,16777217]}]}`)
	require.NoError(t, err)
	require.Equal(t, []float32{0.1, 16777216}, response.Outputs[0].Contents.Fp32Contents)
}

// A float that came in binary is written for the function with the fewest
// digits that still name it (0.1, and not 0.10000000149011612) and always as a
// float (2.0, and not 2), so that a function reads floats and not integers.
func TestBinaryFloatsAreWrittenShortAndAsFloats(t *testing.T) {
	for name, request := range map[string]*pb.ModelInferRequest{
		"typed": {ModelName: "test-model", Inputs: []*pb.ModelInferRequest_InferInputTensor{{
			Name: "x", Datatype: "FP32", Shape: []int64{3}, Contents: &pb.InferTensorContents{Fp32Contents: []float32{0.1, 1e-7, 16777216}},
		}}},
		"raw": {ModelName: "test-model", Inputs: []*pb.ModelInferRequest_InferInputTensor{{
			Name: "x", Datatype: "FP32", Shape: []int64{3},
		}}, RawInputContents: [][]byte{le32(math.Float32bits(0.1), math.Float32bits(1e-7), math.Float32bits(16777216))}},
	} {
		oi, function := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
		_, err := (&grpcInferenceServer{trigger: oi}).ModelInfer(context.Background(), request)
		require.NoError(t, err, name)
		require.Equal(t, `[0.1,1e-7,16777216.0]`, compactJSON(t, string(decodeEvent(t, function.body).Inputs[0].Data)), name)
	}
	oi, function := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
	_, err := (&grpcInferenceServer{trigger: oi}).ModelInfer(context.Background(), &pb.ModelInferRequest{
		ModelName: "test-model", Inputs: []*pb.ModelInferRequest_InferInputTensor{{Name: "x", Datatype: "FP16", Shape: []int64{2}}},
		RawInputContents: [][]byte{le16(0x2e66, 0x3c00)}, // the half nearest to 0.1, and 1
	})
	require.NoError(t, err)
	require.Equal(t, `[0.099975586,1.0]`, compactJSON(t, string(decodeEvent(t, function.body).Inputs[0].Data)))

	oi, function = newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
	_, err = (&grpcInferenceServer{trigger: oi}).ModelInfer(context.Background(), &pb.ModelInferRequest{
		ModelName: "test-model", Inputs: []*pb.ModelInferRequest_InferInputTensor{{
			Name: "x", Datatype: "FP64", Shape: []int64{8}, Contents: &pb.InferTensorContents{Fp64Contents: []float64{
				0, math.Copysign(0, -1), 2, -3, 1e20, 1e21, 123456789012345680000, 1e-6,
			}},
		}},
	})
	require.NoError(t, err)
	require.Equal(t, `[0.0,-0.0,2.0,-3.0,100000000000000000000.0,1e+21,123456789012345680000.0,0.000001]`,
		compactJSON(t, string(decodeEvent(t, function.body).Inputs[0].Data)))
}

// The writer of floats against encoding/json and against the values: the same
// digits, a float for every value, and the same bits when read back.
func TestFloatWriter(t *testing.T) {
	check := func(value float64, bits int) {
		t.Helper()
		written, err := appendJSONFloat(nil, value, bits, false)
		require.NoError(t, err)
		text := string(written)
		require.True(t, strings.ContainsAny(text, ".e"), "%s is not written as a float", text)
		require.True(t, json.Valid(written), text)
		read, err := strconv.ParseFloat(text, bits)
		require.NoError(t, err, text)
		var reference []byte
		if bits == 32 {
			require.Equal(t, math.Float32bits(float32(value)), math.Float32bits(float32(read)), text)
			reference, err = json.Marshal(float32(value))
		} else {
			require.Equal(t, math.Float64bits(value), math.Float64bits(read), text)
			reference, err = json.Marshal(value)
		}
		require.NoError(t, err)
		// encoding/json writes the same digits, without the fraction of a whole number
		if text != string(reference) {
			require.Equal(t, string(reference)+".0", text)
		}
	}
	for _, value := range []float64{0, math.Copysign(0, -1), 1, -1, 0.1, 1e-6, 9.99e-7, 1e-7, 1e20, 1e21, 9.99e20, 123456, 1.5e300, 5e-324,
		math.MaxFloat64, math.MaxFloat32, math.SmallestNonzeroFloat32, 16777216, 16777217, 1e-9, 1e-10, 2.5e-9} {
		check(value, 64)
		check(-value, 64)
		if narrow := float64(float32(value)); !math.IsInf(narrow, 0) {
			check(narrow, 32)
			check(-narrow, 32)
		}
	}
	// and a walk over the bit patterns of both widths
	for pattern := uint64(1); pattern < 1<<63; pattern = pattern*3 + 0x9e3779b97f4a7c15>>40 {
		if value := math.Float64frombits(pattern); !math.IsNaN(value) && !math.IsInf(value, 0) {
			check(value, 64)
		}
		if value := float64(math.Float32frombits(uint32(pattern >> 17))); !math.IsNaN(value) && !math.IsInf(value, 0) {
			check(value, 32)
		}
	}

	for _, value := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		_, err := appendJSONFloat(nil, value, 64, false)
		require.Error(t, err)
	}
	named, err := json.Marshal(floatElements{wide: []float64{math.NaN(), math.Inf(1), math.Inf(-1), 1}, named: true})
	require.NoError(t, err)
	require.Equal(t, `["NaN","Infinity","-Infinity",1.0]`, string(named))
	_, err = json.Marshal(floatElements{narrow: []float32{1, float32(math.NaN())}})
	require.ErrorContains(t, err, "element 1")
	empty, err := json.Marshal(floatElements{narrow: []float32{}})
	require.NoError(t, err)
	require.Equal(t, `[]`, string(empty))
	empty, err = json.Marshal(floatElements{wide: []float64{}})
	require.NoError(t, err)
	require.Equal(t, `[]`, string(empty))
}

// What a model computed may not be finite. Over REST the JSON form names
// those values; over gRPC they are the values.
func TestNonFiniteOutputsOfAModel(t *testing.T) {
	workload := &tensorWorkload{infer: func(*core.InferRequest) (*core.InferResponse, error) {
		return &core.InferResponse{Outputs: []core.Tensor{
			{Name: "a", Datatype: "FP32", Shape: []int64{4}, Raw: le32(0x7fc00000, 0x7f800000, 0xff800000, math.Float32bits(2))},
			{Name: "b", Datatype: "FP64", Shape: []int64{2}, Raw: le64(0x7ff8000000000000, math.Float64bits(-0.5))},
			{Name: "c", Datatype: "FP16", Shape: []int64{2}, Raw: le16(0x7e00, 0xfc00)},
		}}, nil
	}}
	server := typedServer(t, workload)
	recorder := postInfer(server.trigger, `{"inputs":[{"name":"x","datatype":"FP32","shape":[1],"data":[1]}]}`)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.True(t, json.Valid(recorder.Body.Bytes()), recorder.Body.String())
	require.Contains(t, recorder.Body.String(), `"data":["NaN","Infinity","-Infinity",2.0]`)
	require.Contains(t, recorder.Body.String(), `"data":["NaN",-0.5]`)
	require.Contains(t, recorder.Body.String(), `"data":["NaN","-Infinity"]`)

	response, err := server.ModelInfer(context.Background(), &pb.ModelInferRequest{
		ModelName:        "test-model",
		Inputs:           []*pb.ModelInferRequest_InferInputTensor{{Name: "x", Datatype: "FP32", Shape: []int64{1}}},
		RawInputContents: [][]byte{le32(math.Float32bits(1))},
	})
	require.NoError(t, err)
	require.Equal(t, le32(0x7fc00000, 0x7f800000, 0xff800000, math.Float32bits(2)), response.RawOutputContents[0])
}

// Typed gRPC contents hold 8 and 16 bit integers in 32 bit fields: a value
// outside the datatype is refused, in the field of another datatype too.
func TestTypedContentsOutsideTheDatatype(t *testing.T) {
	for name, tc := range map[string]struct {
		datatype string
		contents *pb.InferTensorContents
	}{
		"INT8 above":             {"INT8", &pb.InferTensorContents{IntContents: []int32{128}}},
		"INT8 below":             {"INT8", &pb.InferTensorContents{IntContents: []int32{-129}}},
		"INT16 above":            {"INT16", &pb.InferTensorContents{IntContents: []int32{32768}}},
		"INT16 below":            {"INT16", &pb.InferTensorContents{IntContents: []int32{-32769}}},
		"UINT8 above":            {"UINT8", &pb.InferTensorContents{UintContents: []uint32{256}}},
		"UINT16 above":           {"UINT16", &pb.InferTensorContents{UintContents: []uint32{65536}}},
		"BOOL in int field":      {"BOOL", &pb.InferTensorContents{IntContents: []int32{1}}},
		"INT32 in int64 field":   {"INT32", &pb.InferTensorContents{Int64Contents: []int64{1}}},
		"INT64 in int field":     {"INT64", &pb.InferTensorContents{IntContents: []int32{1}}},
		"UINT32 in int field":    {"UINT32", &pb.InferTensorContents{IntContents: []int32{1}}},
		"UINT64 in uint field":   {"UINT64", &pb.InferTensorContents{UintContents: []uint32{1}}},
		"FP32 in fp64 field":     {"FP32", &pb.InferTensorContents{Fp64Contents: []float64{1}}},
		"FP64 in fp32 field":     {"FP64", &pb.InferTensorContents{Fp32Contents: []float32{1}}},
		"BYTES in int field":     {"BYTES", &pb.InferTensorContents{IntContents: []int32{1}}},
		"FP32 with two fields":   {"FP32", &pb.InferTensorContents{Fp32Contents: []float32{1}, IntContents: []int32{1}}},
		"FP16 has no field":      {"FP16", &pb.InferTensorContents{Fp32Contents: []float32{1}}},
		"BF16 has no field":      {"BF16", &pb.InferTensorContents{Fp32Contents: []float32{1}}},
		"unknown datatype":       {"FP8", &pb.InferTensorContents{Fp32Contents: []float32{1}}},
		"lower-case datatype":    {"fp32", &pb.InferTensorContents{Fp32Contents: []float32{1}}},
		"missing datatype":       {"", &pb.InferTensorContents{Fp32Contents: []float32{1}}},
		"more than the shape":    {"FP32", &pb.InferTensorContents{Fp32Contents: []float32{1, 2}}},
		"fewer than the shape":   {"FP32", &pb.InferTensorContents{}},
		"no contents and no raw": {"FP32", nil},
	} {
		t.Run(name, func(t *testing.T) {
			request := func() *pb.ModelInferRequest {
				return &pb.ModelInferRequest{ModelName: "test-model", Inputs: []*pb.ModelInferRequest_InferInputTensor{{
					Name: "x", Datatype: tc.datatype, Shape: []int64{1}, Contents: tc.contents,
				}}}
			}
			oi, function := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
			_, err := (&grpcInferenceServer{trigger: oi}).ModelInfer(context.Background(), request())
			require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
			require.Nil(t, function.body, "the function must not be called")

			// and towards a workload that takes tensors
			workload := &tensorWorkload{}
			_, err = typedServer(t, workload).ModelInfer(context.Background(), request())
			require.Equal(t, codes.InvalidArgument, status.Code(err), "typed path: %v", err)
			require.Nil(t, workload.request, "the workload must not be called")
		})
	}
}

// Raw contents must hold exactly the elements of the shape.
func TestRawContentsMustFitTheShape(t *testing.T) {
	for _, dc := range datatypeCases() {
		if dc.datatype == "BYTES" {
			continue
		}
		size := len(dc.raw) / dc.count
		for name, raw := range map[string][]byte{
			"one byte more":     append(append([]byte{}, dc.raw...), 0),
			"one element more":  append(append([]byte{}, dc.raw...), dc.raw[:size]...),
			"one element fewer": dc.raw[:len(dc.raw)-size],
			"nothing":           {},
		} {
			t.Run(dc.datatype+"/"+name, func(t *testing.T) {
				for _, typedPath := range []bool{false, true} {
					request := grpcRaw(dc)
					request.RawInputContents = [][]byte{raw}
					var err error
					if typedPath {
						workload := &tensorWorkload{}
						_, err = typedServer(t, workload).ModelInfer(context.Background(), request)
						require.Nil(t, workload.request, "the workload must not be called")
					} else {
						oi, function := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
						_, err = (&grpcInferenceServer{trigger: oi}).ModelInfer(context.Background(), request)
						require.Nil(t, function.body, "the function must not be called")
					}
					require.Equal(t, codes.InvalidArgument, status.Code(err), "typed path %v: %v", typedPath, err)
				}
			})
		}
	}
	for name, raw := range map[string][]byte{
		"a length cut short":            {5, 0, 0},
		"an element cut short":          append(le32(5), "hell"...),
		"fewer elements than the shape": lengthPrefixed("a"),
		"more elements than the shape":  lengthPrefixed("a", "b", "c"),
	} {
		t.Run("BYTES/"+name, func(t *testing.T) {
			request := func() *pb.ModelInferRequest {
				return &pb.ModelInferRequest{
					ModelName:        "test-model",
					Inputs:           []*pb.ModelInferRequest_InferInputTensor{{Name: "x", Datatype: "BYTES", Shape: []int64{2}}},
					RawInputContents: [][]byte{raw},
				}
			}
			oi, function := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
			_, err := (&grpcInferenceServer{trigger: oi}).ModelInfer(context.Background(), request())
			require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
			require.Nil(t, function.body)

			workload := &tensorWorkload{}
			_, err = typedServer(t, workload).ModelInfer(context.Background(), request())
			require.Equal(t, codes.InvalidArgument, status.Code(err), "typed path: %v", err)
			require.Nil(t, workload.request)
		})
	}
	t.Run("one raw entry for two inputs", func(t *testing.T) {
		oi, _ := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
		_, err := (&grpcInferenceServer{trigger: oi}).ModelInfer(context.Background(), &pb.ModelInferRequest{
			ModelName: "test-model",
			Inputs: []*pb.ModelInferRequest_InferInputTensor{
				{Name: "a", Datatype: "UINT8", Shape: []int64{1}}, {Name: "b", Datatype: "UINT8", Shape: []int64{1}},
			},
			RawInputContents: [][]byte{{1}},
		})
		require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
	})
	t.Run("typed contents next to raw contents", func(t *testing.T) {
		request := &pb.ModelInferRequest{
			ModelName: "test-model",
			Inputs: []*pb.ModelInferRequest_InferInputTensor{
				{Name: "a", Datatype: "UINT8", Shape: []int64{1}, Contents: &pb.InferTensorContents{UintContents: []uint32{1}}},
			},
			RawInputContents: [][]byte{{1}},
		}
		oi, _ := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
		_, err := (&grpcInferenceServer{trigger: oi}).ModelInfer(context.Background(), request)
		require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
		workload := &tensorWorkload{}
		_, err = typedServer(t, workload).ModelInfer(context.Background(), request)
		require.Equal(t, codes.InvalidArgument, status.Code(err), "typed path: %v", err)
		require.Nil(t, workload.request)
	})
}

// Shapes: scalars, empty tensors, more dimensions, and what does not hold.
func TestShapes(t *testing.T) {
	type shapeCase struct {
		shape, data string
		accepted    bool
	}
	cases := map[string]shapeCase{
		"a vector":                         {`[3]`, `[1,2,3]`, true},
		"a matrix, flat":                   {`[2,3]`, `[1,2,3,4,5,6]`, true},
		"a matrix, nested":                 {`[2,3]`, `[[1,2,3],[4,5,6]]`, true},
		"three dimensions, nested":         {`[2,1,2]`, `[[[1,2]],[[3,4]]]`, true},
		"three dimensions, nested in part": {`[2,1,2]`, `[[1,2],[3,4]]`, true},
		"a scalar":                         {`[]`, `7`, true},
		"a scalar in an array":             {`[]`, `[7]`, true},
		"one element":                      {`[1]`, `7`, true},
		"no elements":                      {`[0]`, `[]`, true},
		"no elements, in two dimensions":   {`[2,0]`, `[[],[]]`, true},
		"no elements, without data":        {`[0]`, `null`, true},
		"rows of different lengths":        {`[2,2]`, `[[1,2,3],[4]]`, false},
		"an empty row and a full one":      {`[1]`, `[[],[1]]`, false},
		"an element next to a row":         {`[3]`, `[1,[2,3]]`, false},
		"a row next to an element":         {`[3]`, `[[1,2],3]`, false},
		"rows at different depths":         {`[4]`, `[[1,2],[[3],[4]]]`, false},
		"fewer elements":                   {`[2,3]`, `[1,2,3,4,5]`, false},
		"more elements":                    {`[2]`, `[1,2,3]`, false},
		"data for an empty shape":          {`[0]`, `[1]`, false},
		"no data for a shape":              {`[2]`, `null`, false},
		"a negative dimension":             {`[-1,2]`, `[1,2]`, false},
		"a dimension that overflows":       {`[4611686018427387904,4]`, `[1]`, false},
		"a shape that is not integers":     {`[1.5]`, `[1]`, false},
		"a shape that is not an array":     {`2`, `[1,2]`, false},
		"no shape":                         {`null`, `[1,2]`, false},
	}
	for name, tc := range cases {
		t.Run(name+"/in a request", func(t *testing.T) {
			for _, typedPath := range []bool{false, true} {
				body := fmt.Sprintf(`{"inputs":[{"name":"x","datatype":"INT32","shape":%s,"data":%s}]}`, tc.shape, tc.data)
				var recorder interface{ Result() *http.Response }
				var called bool
				if typedPath {
					workload := &tensorWorkload{}
					response := postInfer(typedServer(t, workload).trigger, body)
					recorder, called = response, workload.request != nil
				} else {
					oi, function := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
					response := postInfer(oi, body)
					recorder, called = response, function.body != nil
				}
				if tc.accepted {
					require.Equal(t, http.StatusOK, recorder.Result().StatusCode, "typed path %v", typedPath)
					require.True(t, called)
				} else {
					require.Equal(t, http.StatusBadRequest, recorder.Result().StatusCode, "typed path %v", typedPath)
					require.False(t, called, "the workload must not be called")
				}
			}
		})
		if tc.shape == "null" || tc.shape == "2" || tc.shape == "[1.5]" {
			continue // an answer without a shape is another case, below
		}
		t.Run(name+"/in an answer", func(t *testing.T) {
			reply := fmt.Sprintf(`{"outputs":[{"name":"y","datatype":"INT32","shape":%s,"data":%s}]}`, tc.shape, tc.data)
			oi, _ := newScriptedTrigger(t, http.StatusOK, reply)
			recorder := postInfer(oi, `{"inputs":[{"name":"x","datatype":"FP32","shape":[1],"data":[1]}]}`)
			_, err := grpcReply(t, reply)
			if tc.accepted {
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				require.NoError(t, err)
			} else {
				require.Equal(t, http.StatusInternalServerError, recorder.Code, recorder.Body.String())
				require.Equal(t, codes.Internal, status.Code(err))
			}
		})
	}

	t.Run("an answer without a shape takes the shape of its data", func(t *testing.T) {
		for data, shape := range map[string][]int64{`[1,2,3]`: {3}, `[[1,2],[3,4]]`: {4}, `7`: {}, `[]`: {0}} {
			response, err := grpcReply(t, fmt.Sprintf(`{"outputs":[{"name":"y","datatype":"INT32","data":%s}]}`, data))
			require.NoError(t, err, data)
			require.Equal(t, len(shape), len(response.Outputs[0].Shape), data)
			for i := range shape {
				require.Equal(t, shape[i], response.Outputs[0].Shape[i], data)
			}
		}
	})
	t.Run("a scalar over gRPC has the shape [] for the function, not null", func(t *testing.T) {
		oi, function := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
		_, err := (&grpcInferenceServer{trigger: oi}).ModelInfer(context.Background(), &pb.ModelInferRequest{
			ModelName: "test-model", Inputs: []*pb.ModelInferRequest_InferInputTensor{{
				Name: "x", Datatype: "INT32", Contents: &pb.InferTensorContents{IntContents: []int32{7}},
			}},
		})
		require.NoError(t, err)
		tensor := decodeEvent(t, function.body).Inputs[0]
		require.Equal(t, `[]`, string(tensor.Shape))
		require.Equal(t, `[7]`, compactJSON(t, string(tensor.Data)))
	})
	t.Run("an empty tensor over gRPC is [] for the function, not null", func(t *testing.T) {
		for _, dc := range datatypeCases() {
			request := &pb.ModelInferRequest{ModelName: "test-model", Inputs: []*pb.ModelInferRequest_InferInputTensor{{
				Name: "x", Datatype: dc.datatype, Shape: []int64{0},
			}}}
			for _, raw := range []bool{false, true} {
				if raw {
					request.Inputs[0].Contents, request.RawInputContents = nil, [][]byte{{}}
				} else if dc.contents == nil {
					continue
				} else {
					request.Inputs[0].Contents, request.RawInputContents = &pb.InferTensorContents{}, nil
				}
				oi, function := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
				_, err := (&grpcInferenceServer{trigger: oi}).ModelInfer(context.Background(), request)
				require.NoError(t, err, "%s raw %v", dc.datatype, raw)
				tensor := decodeEvent(t, function.body).Inputs[0]
				require.Equal(t, `[]`, compactJSON(t, string(tensor.Data)), "%s raw %v", dc.datatype, raw)
				require.Equal(t, `[0]`, string(tensor.Shape))
			}
		}
	})
	t.Run("an empty tensor from a function", func(t *testing.T) {
		for _, dc := range datatypeCases() {
			reply := functionReply(dc, "[0]", "[]")
			response, err := grpcReply(t, reply)
			require.NoError(t, err, dc.datatype)
			require.Equal(t, []int64{0}, response.Outputs[0].Shape)
			if dc.contents == nil {
				require.Equal(t, [][]byte{{}}, response.RawOutputContents, dc.datatype)
			}
		}
	})
}

// The names of the datatypes are those of the protocol, in upper case.
func TestDatatypeNames(t *testing.T) {
	for _, name := range []string{"", "fp32", "Fp32", "FLOAT", "FLOAT32", "STRING", "INT128", "FP8", "UINT", "BYTE", "BOOLEAN", " FP32"} {
		t.Run(fmt.Sprintf("%q", name), func(t *testing.T) {
			oi, function := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
			recorder := postInfer(oi, fmt.Sprintf(`{"inputs":[{"name":"x","datatype":%q,"shape":[1],"data":[1]}]}`, name))
			require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
			require.Nil(t, function.body)

			request := &pb.ModelInferRequest{ModelName: "test-model", Inputs: []*pb.ModelInferRequest_InferInputTensor{{
				Name: "x", Datatype: name, Shape: []int64{1},
			}}, RawInputContents: [][]byte{{1, 0, 0, 0}}}
			_, err := (&grpcInferenceServer{trigger: oi}).ModelInfer(context.Background(), request)
			require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)

			// a workload that takes tensors is not asked what the name might mean
			workload := &tensorWorkload{}
			typed := typedServer(t, workload)
			_, err = typed.ModelInfer(context.Background(), request)
			require.Equal(t, codes.InvalidArgument, status.Code(err), "typed path: %v", err)
			request.RawInputContents = nil
			request.Inputs[0].Contents = &pb.InferTensorContents{Fp32Contents: []float32{1}}
			_, err = typed.ModelInfer(context.Background(), request)
			require.Equal(t, codes.InvalidArgument, status.Code(err), "typed path, typed contents: %v", err)
			recorder = postInfer(typed.trigger, fmt.Sprintf(`{"inputs":[{"name":"x","datatype":%q,"shape":[1],"data":[1]}]}`, name))
			require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
			require.Nil(t, workload.request, "the workload must not be called")

			reply := fmt.Sprintf(`{"outputs":[{"name":"y","datatype":%q,"shape":[1],"data":[1]}]}`, name)
			oi, _ = newScriptedTrigger(t, http.StatusOK, reply)
			recorder = postInfer(oi, `{"inputs":[{"name":"x","datatype":"FP32","shape":[1],"data":[1]}]}`)
			require.Equal(t, http.StatusInternalServerError, recorder.Code, recorder.Body.String())
			_, err = grpcReply(t, reply)
			require.Equal(t, codes.Internal, status.Code(err), "%v", err)
		})
	}
	// the hint for a name in the wrong case
	_, err := lookupDatatype("int64")
	require.ErrorContains(t, err, `"INT64"`)
}

// Half precision, every one of its 65536 values: widening is exact, and
// narrowing brings back the same bits.
func TestEveryHalfPrecisionValue(t *testing.T) {
	for bits := 0; bits <= 0xffff; bits++ {
		half := uint16(bits)
		sign, exponent, mantissa := half>>15, int(half>>10)&0x1f, float64(half&0x3ff)
		wide := float16ToFloat32(half)
		switch {
		case exponent == 0x1f && mantissa != 0:
			require.True(t, math.IsNaN(float64(wide)), "%#04x", half)
			back := float32ToFloat16(wide)
			require.Equal(t, uint16(0x7c00), back&0x7c00, "%#04x", half)
			require.NotZero(t, back&0x03ff, "%#04x stays a NaN", half)
			continue
		case exponent == 0x1f:
			require.True(t, math.IsInf(float64(wide), 1-2*int(sign)), "%#04x", half)
		case exponent == 0:
			require.Equal(t, math.Ldexp(mantissa/1024, -14), math.Abs(float64(wide)), "%#04x (subnormal)", half)
		default:
			require.Equal(t, math.Ldexp(1+mantissa/1024, exponent-15), math.Abs(float64(wide)), "%#04x", half)
		}
		require.Equal(t, sign == 1, math.Signbit(float64(wide)), "%#04x", half)
		require.Equal(t, half, float32ToFloat16(wide), "%#04x", half)
	}
}

// Between two neighbouring halves, a float32 goes to the nearer one, and the
// one in the middle to the even one.
func TestHalfPrecisionRounding(t *testing.T) {
	for bits := 0; bits < 0x7c00; bits++ {
		low, high := float64(float16ToFloat32(uint16(bits))), float64(float16ToFloat32(uint16(bits+1)))
		if bits+1 == 0x7c00 {
			high = 65536 // where the next half would be, if it were not infinity
		}
		middle := (low + high) / 2
		even, odd := uint16(bits), uint16(bits+1)
		if bits&1 == 1 {
			even, odd = odd, even
		}
		require.Equal(t, even, float32ToFloat16(float32(middle)), "the middle of %#04x and its successor", bits)
		below, above := math.Nextafter32(float32(middle), 0), math.Nextafter32(float32(middle), float32(math.Inf(1)))
		require.Equal(t, uint16(bits), float32ToFloat16(below), "just below the middle after %#04x", bits)
		require.Equal(t, uint16(bits+1), float32ToFloat16(above), "just above the middle after %#04x", bits)
		_ = odd
		// and the same on the negative side
		require.Equal(t, even|0x8000, float32ToFloat16(float32(-middle)), "the middle of -%#04x and its successor", bits)
	}
	// smaller than half of the smallest subnormal: zero, with its sign
	require.Equal(t, uint16(0x0000), float32ToFloat16(float32(math.Ldexp(1, -26))))
	require.Equal(t, uint16(0x8000), float32ToFloat16(float32(-math.Ldexp(1, -26))))
	require.Equal(t, uint16(0x0000), float32ToFloat16(math.SmallestNonzeroFloat32))
	require.Equal(t, uint16(0x7c00), float32ToFloat16(math.MaxFloat32))
}

// bfloat16 is the upper half of a float32: every one of its values.
func TestEveryBFloat16Value(t *testing.T) {
	for bits := 0; bits <= 0xffff; bits++ {
		short := uint16(bits)
		wide := bfloat16ToFloat32(short)
		require.Equal(t, uint32(short)<<16, math.Float32bits(wide), "%#04x", short)
		if math.IsNaN(float64(wide)) {
			require.True(t, math.IsNaN(float64(bfloat16ToFloat32(float32ToBFloat16(wide)))), "%#04x stays a NaN", short)
			continue
		}
		require.Equal(t, short, float32ToBFloat16(wide), "%#04x", short)

		if math.IsInf(float64(wide), 0) {
			continue
		}
		// rounding of the lower half: below the middle, the middle (to even), above
		upper := uint32(short) << 16
		require.Equal(t, short, float32ToBFloat16(math.Float32frombits(upper|0x7fff)), "%#04x just below the middle", short)
		require.Equal(t, short+short&1, float32ToBFloat16(math.Float32frombits(upper|0x8000)), "%#04x the middle", short)
		require.Equal(t, short+1, float32ToBFloat16(math.Float32frombits(upper|0x8001)), "%#04x just above the middle", short)
	}
	// a NaN whose payload is in the lower half only stays a NaN
	require.True(t, math.IsNaN(float64(bfloat16ToFloat32(float32ToBFloat16(math.Float32frombits(0x7f800001))))))
}

// The elements of a tensor are also checked when they are Go values, as they
// are once a binary tensor is decoded.
func TestElementsFromGoValues(t *testing.T) {
	t.Run("signed", func(t *testing.T) {
		for _, value := range []any{int(-5), int8(-5), int16(-5), int32(-5), int64(-5), float32(-5), float64(-5), json.Number("-5"), json.Number("-5.0"), json.Number("-0.5e1")} {
			n, err := elementInt(value, 8)
			require.NoError(t, err, "%T", value)
			require.Equal(t, int64(-5), n, "%T", value)
		}
		for _, value := range []any{uint(200), uint8(200), uint16(200), uint32(200), uint64(200)} {
			n, err := elementInt(value, 16)
			require.NoError(t, err, "%T", value)
			require.Equal(t, int64(200), n)
			_, err = elementInt(value, 8)
			require.ErrorContains(t, err, "out of range for INT8", "%T", value)
		}
		for _, value := range []any{uint64(math.MaxUint64), float64(1e19), float64(-1e19), math.NaN(), math.Inf(1), 1.5, "5", true, nil, []int{1}} {
			_, err := elementInt(value, 64)
			require.Error(t, err, "%T %v", value, value)
		}
		n, err := elementInt(json.Number("-9223372036854775808"), 64)
		require.NoError(t, err)
		require.Equal(t, int64(math.MinInt64), n)
	})
	t.Run("unsigned", func(t *testing.T) {
		for _, value := range []any{int(5), int8(5), int16(5), int32(5), int64(5), uint(5), uint8(5), uint16(5), uint32(5), uint64(5), float32(5), float64(5), json.Number("5"), json.Number("5.0"), json.Number("0.5e1")} {
			n, err := elementUint(value, 8)
			require.NoError(t, err, "%T", value)
			require.Equal(t, uint64(5), n, "%T", value)
		}
		for _, value := range []any{int(-1), int8(-1), int16(-1), int32(-1), int64(-1), float64(-1), json.Number("-1"), json.Number("-1.0")} {
			_, err := elementUint(value, 64)
			require.ErrorContains(t, err, "out of range for UINT64", "%T", value)
		}
		for _, value := range []any{float64(2e19), math.NaN(), math.Inf(1), 1.5, "5", true, nil, json.Number("1.5"), json.Number("x")} {
			_, err := elementUint(value, 64)
			require.Error(t, err, "%T %v", value, value)
		}
		n, err := elementUint(uint64(math.MaxUint64), 64)
		require.NoError(t, err)
		require.Equal(t, uint64(math.MaxUint64), n)
		n, err = elementUint(json.Number("18446744073709551615"), 64)
		require.NoError(t, err)
		require.Equal(t, uint64(math.MaxUint64), n)
		_, err = elementUint(uint16(256), 8)
		require.ErrorContains(t, err, "out of range for UINT8")
	})
	t.Run("floats", func(t *testing.T) {
		for _, value := range []any{float32(2), float64(2), int(2), int8(2), int16(2), int32(2), int64(2), uint(2), uint8(2), uint16(2), uint32(2), uint64(2), json.Number("2"), json.Number("2.0"), json.Number("0.2e1")} {
			f, err := elementFloat(value)
			require.NoError(t, err, "%T", value)
			require.Equal(t, 2.0, f, "%T", value)
		}
		for _, value := range []any{"2", "nan", true, nil, json.Number("x"), []float64{1}} {
			_, err := elementFloat(value)
			require.Error(t, err, "%T %v", value, value)
		}
	})
	t.Run("booleans and bytes", func(t *testing.T) {
		for _, value := range []any{1, 0, "true", nil, json.Number("1")} {
			_, err := elementBool(value)
			require.Error(t, err, "%T %v", value, value)
		}
		b, err := elementBytes([]byte{1, 2}, false)
		require.NoError(t, err)
		require.Equal(t, []byte{1, 2}, b)
		b, err = elementBytes("AQI=", true)
		require.NoError(t, err)
		require.Equal(t, []byte{1, 2}, b)
		b, err = elementBytes("AQI=", false)
		require.NoError(t, err)
		require.Equal(t, []byte("AQI="), b)
		for _, value := range []any{1, true, nil, json.Number("1"), []string{"a"}} {
			_, err := elementBytes(value, false)
			require.Error(t, err, "%T %v", value, value)
		}
	})
	t.Run("a long string in an error is cut", func(t *testing.T) {
		_, err := elementFloat(strings.Repeat("x", 100))
		require.Error(t, err)
		require.Less(t, len(err.Error()), 80)
	})
}

// Raw contents decode to the elements of every datatype, and say what is wrong
// with contents that are not whole elements.
func TestRawDecoding(t *testing.T) {
	for _, dc := range datatypeCases() {
		t.Run(dc.datatype, func(t *testing.T) {
			data, err := BytesToTensor(dc.datatype, dc.raw, []int64{int64(dc.count)})
			require.NoError(t, err)
			if dc.datatype == "BYTES" {
				strs, encoded := bytesToJSONStrings(data.([][]byte))
				require.False(t, encoded)
				data = strs
			}
			text, err := json.Marshal(data)
			require.NoError(t, err)
			requireSameElements(t, dc, string(text))

			// and packed again, they are the same bytes
			var decoded any
			require.NoError(t, decodeJSON(text, &decoded))
			dt, err := lookupDatatype(dc.datatype)
			require.NoError(t, err)
			values, err := parseTensorData(dt, decoded, false, true)
			require.NoError(t, err)
			require.Equal(t, dc.count, values.count)
			require.Equal(t, dc.raw, values.raw())

			if size := len(dc.raw) / dc.count; dc.datatype != "BYTES" && size > 1 {
				_, err := BytesToTensor(dc.datatype, dc.raw[:len(dc.raw)-1], nil)
				require.ErrorContains(t, err, fmt.Sprintf("not a multiple of %d for %s", size, dc.datatype))
			}
		})
	}
	// any byte that is not zero is true
	data, err := BytesToTensor("BOOL", []byte{0, 1, 2, 255}, nil)
	require.NoError(t, err)
	require.Equal(t, []bool{false, true, true, true}, data)
	_, err = BytesToTensor("FP8", []byte{1}, nil)
	require.ErrorContains(t, err, "unsupported data type")
}

// Parameters keep their type on the way to the function and back.
func TestParametersOfEveryType(t *testing.T) {
	parameters := func() map[string]*pb.InferParameter {
		return map[string]*pb.InferParameter{
			"flag":    {ParameterChoice: &pb.InferParameter_BoolParam{BoolParam: true}},
			"count":   {ParameterChoice: &pb.InferParameter_Int64Param{Int64Param: -9007199254740993}},
			"name":    {ParameterChoice: &pb.InferParameter_StringParam{StringParam: "héllo"}},
			"ratio":   {ParameterChoice: &pb.InferParameter_DoubleParam{DoubleParam: 0.25}},
			"big":     {ParameterChoice: &pb.InferParameter_Uint64Param{Uint64Param: math.MaxUint64}},
			"nothing": {},
		}
	}
	wanted := map[string]any{
		"flag": true, "count": json.Number("-9007199254740993"), "name": "héllo",
		"ratio": json.Number("0.25"), "big": json.Number("18446744073709551615"),
	}

	t.Run("gRPC to the function", func(t *testing.T) {
		oi := createTestOpenInferenceTrigger(t)
		var fields map[string]any
		var body []byte
		oi.setWorkload(&testWorkload{invoke: func(_ context.Context, event *core.Event) (*core.Response, error) {
			fields, body = event.Fields, event.Body
			return &core.Response{StatusCode: http.StatusOK, Body: []byte(`{"outputs":[]}`)}, nil
		}})
		_, err := (&grpcInferenceServer{trigger: oi}).ModelInfer(context.Background(), &pb.ModelInferRequest{
			ModelName: "test-model", Parameters: parameters(),
			Inputs: []*pb.ModelInferRequest_InferInputTensor{{
				Name: "x", Datatype: "INT32", Shape: []int64{1}, Parameters: parameters(),
				Contents: &pb.InferTensorContents{IntContents: []int32{1}},
			}},
			Outputs: []*pb.ModelInferRequest_InferRequestedOutputTensor{{Name: "y", Parameters: parameters()}},
		})
		require.NoError(t, err)
		event := decodeEvent(t, body)
		require.Equal(t, wanted, event.Parameters, "of the request")
		require.Equal(t, wanted, event.Inputs[0].Parameters, "of an input")
		var outputs []eventTensor
		decoder := json.NewDecoder(strings.NewReader(string(event.Outputs)))
		decoder.UseNumber()
		require.NoError(t, decoder.Decode(&outputs))
		require.Equal(t, "y", outputs[0].Name, "the outputs the client asks for")
		require.Equal(t, wanted, outputs[0].Parameters, "of a requested output")
		// the parameters of the request are also the fields of the event
		require.Equal(t, true, fields["flag"])
		require.Equal(t, int64(-9007199254740993), fields["count"])
		require.Equal(t, uint64(math.MaxUint64), fields["big"])
		require.NotContains(t, fields, "nothing")
	})

	t.Run("REST to the function", func(t *testing.T) {
		oi, function := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
		const given = `{"flag":true,"count":-9007199254740993,"name":"héllo","ratio":0.25,"big":18446744073709551615,"list":[1,"a"],"object":{"k":null}}`
		recorder := postInfer(oi, `{"parameters":`+given+`,"inputs":[{"name":"x","datatype":"INT32","shape":[1],"parameters":`+given+`,"data":[1]}],"outputs":[{"name":"y","parameters":`+given+`}]}`)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		var event struct {
			Parameters json.RawMessage `json:"parameters"`
			Inputs     []struct {
				Parameters json.RawMessage `json:"parameters"`
			} `json:"inputs"`
			Outputs []struct {
				Name       string          `json:"name"`
				Parameters json.RawMessage `json:"parameters"`
			} `json:"outputs"`
		}
		require.NoError(t, json.Unmarshal(function.body, &event))
		require.Equal(t, compactJSON(t, given), compactJSON(t, string(event.Parameters)))
		require.Equal(t, compactJSON(t, given), compactJSON(t, string(event.Inputs[0].Parameters)))
		require.Equal(t, "y", event.Outputs[0].Name)
		require.Equal(t, compactJSON(t, given), compactJSON(t, string(event.Outputs[0].Parameters)))
	})

	t.Run("the function to gRPC", func(t *testing.T) {
		const given = `{"flag":false,"count":-9007199254740993,"name":"héllo","ratio":0.25,"exp":1e3,"big":18446744073709551615,"nothing":null,"list":[1,"a"],"object":{"k":1}}`
		response, err := grpcReply(t, `{"parameters":`+given+`,"outputs":[{"name":"y","datatype":"INT32","shape":[1],"parameters":`+given+`,"data":[1]}]}`)
		require.NoError(t, err)
		for where, got := range map[string]map[string]*pb.InferParameter{"the response": response.Parameters, "an output": response.Outputs[0].Parameters} {
			require.Equal(t, false, got["flag"].GetBoolParam(), where)
			require.IsType(t, &pb.InferParameter_BoolParam{}, got["flag"].ParameterChoice, where)
			require.Equal(t, int64(-9007199254740993), got["count"].GetInt64Param(), where)
			require.Equal(t, "héllo", got["name"].GetStringParam(), where)
			require.Equal(t, 0.25, got["ratio"].GetDoubleParam(), where)
			require.Equal(t, 1000.0, got["exp"].GetDoubleParam(), where)
			require.Equal(t, uint64(math.MaxUint64), got["big"].GetUint64Param(), where)
			require.NotContains(t, got, "nothing", where)
			require.JSONEq(t, `[1,"a"]`, got["list"].GetStringParam(), where)
			require.JSONEq(t, `{"k":1}`, got["object"].GetStringParam(), where)
		}
	})

	t.Run("Go values", func(t *testing.T) {
		require.Equal(t, int64(-3), toGRPCParameter(int8(-3)).GetInt64Param())
		require.Equal(t, int64(3), toGRPCParameter(uint16(3)).GetInt64Param())
		require.Equal(t, uint64(math.MaxUint64), toGRPCParameter(uint64(math.MaxUint64)).GetUint64Param())
		require.Equal(t, 1.5, toGRPCParameter(float32(1.5)).GetDoubleParam())
		require.Equal(t, "x", toGRPCParameter(json.Number("x")).GetStringParam())
		require.Nil(t, toGRPCParameter(nil))
		require.JSONEq(t, `["a"]`, toGRPCParameter([]string{"a"}).GetStringParam())
	})
}

// The identity of a response: the function's, else the request's and the
// configuration's.
func TestResponseIdentity(t *testing.T) {
	response, err := grpcReply(t, `{"id":"from-function","model_name":"other","model_version":"9","outputs":[]}`)
	require.NoError(t, err)
	require.Equal(t, "from-function", response.Id)
	require.Equal(t, "other", response.ModelName)
	require.Equal(t, "9", response.ModelVersion)

	oi, _ := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
	response, err = (&grpcInferenceServer{trigger: oi}).ModelInfer(context.Background(), &pb.ModelInferRequest{
		ModelName: "test-model", Id: "from-request", Inputs: fp32Input(),
	})
	require.NoError(t, err)
	require.Equal(t, "from-request", response.Id)
	require.Equal(t, "test-model", response.ModelName)
	require.Equal(t, "1.0", response.ModelVersion)

	recorder := postInfer(oi, `{"id":"from-request","inputs":[{"name":"x","datatype":"FP32","shape":[1],"data":[1]}]}`)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.JSONEq(t, `{"id":"from-request","model_name":"test-model","model_version":"1.0","outputs":[]}`, recorder.Body.String())
}

// The corners of the JSON form.
func TestJSONFormCorners(t *testing.T) {
	t.Run("one JSON value, and nothing after it", func(t *testing.T) {
		const request = `{"inputs":[{"name":"x","datatype":"FP32","shape":[1],"data":[1]}]}`
		for name, body := range map[string]string{
			"a second value": request + request, "text after it": request + " x", "nothing": "", "not JSON": "tensor",
			"an array": "[]", "data that is not closed": `{"inputs":[{"name":"x","datatype":"FP32","shape":[1],"data":[1`,
		} {
			oi, function := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
			require.Equal(t, http.StatusBadRequest, postInfer(oi, body).Code, name)
			require.Nil(t, function.body, name)
		}
		for name, reply := range map[string]string{
			"a second value": `{"outputs":[]}{"outputs":[]}`, "text after it": `{"outputs":[]} x`, "nothing": "", "text": "done",
		} {
			oi, _ := newScriptedTrigger(t, http.StatusOK, reply)
			require.Equal(t, http.StatusInternalServerError, postInfer(oi, request).Code, name)
			_, err := grpcReply(t, reply)
			require.Equal(t, codes.Internal, status.Code(err), name)
		}
		oi, function := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
		require.Equal(t, http.StatusOK, postInfer(oi, request+" \n\t ").Code, "white space after the value is nothing")
		require.NotNil(t, function.body)
	})
	t.Run("one BYTES element that is not in an array", func(t *testing.T) {
		request := &RESTInferenceRequest{Inputs: []RESTInferInputTensor{
			{Name: "text", Datatype: "BYTES", Shape: []int64{}, Data: []byte("héllo")},
			{Name: "binary", Datatype: "BYTES", Shape: []int64{}, Data: []byte{0xff}},
			{Name: "none", Datatype: "BYTES", Shape: []int64{0}, Data: [][]byte{}},
		}}
		body, err := Serialize(request)
		require.NoError(t, err)
		require.JSONEq(t, `{"inputs":[
			{"name":"text","datatype":"BYTES","shape":[],"data":"héllo"},
			{"name":"binary","datatype":"BYTES","shape":[],"parameters":{"content_type":"base64"},"data":"/w=="},
			{"name":"none","datatype":"BYTES","shape":[0],"data":[]}]}`, string(body))
	})
	t.Run("the elements of nested Go values", func(t *testing.T) {
		dt, err := lookupDatatype("INT8")
		require.NoError(t, err)
		values, err := parseTensorData(dt, [][]int{{1, 2}, {3, 4}}, false, true)
		require.NoError(t, err)
		require.Equal(t, []byte{1, 2, 3, 4}, values.raw())
		_, err = parseTensorData(dt, [][]int{{1, 2}, {3, 400}}, false, true)
		require.ErrorContains(t, err, "element 3: value 400 out of range for INT8")
		_, err = parseTensorData(dt, [2][1]any{{1}, {"x"}}, false, true)
		require.ErrorContains(t, err, "element 1")

		require.False(t, isArray([]byte("one element")))
		require.False(t, isArray(nil))
		require.False(t, isArray(json.Number("1")))
		require.True(t, isArray([]any{}))
		require.True(t, isArray([2]int{}))

		// an empty BYTES tensor packs to no bytes, not to nil
		bytes, err := lookupDatatype("BYTES")
		require.NoError(t, err)
		values, err = parseTensorData(bytes, []any{}, false, true)
		require.NoError(t, err)
		require.Equal(t, []byte{}, values.raw())
	})
	t.Run("a parameter that has no JSON form", func(t *testing.T) {
		require.NotEmpty(t, toGRPCParameter(make(chan int)).GetStringParam())
	})
}

// The routes of the REST interface.
func TestRESTRoutes(t *testing.T) {
	oi, _ := newScriptedTrigger(t, http.StatusOK, `{"outputs":[]}`)
	mux := http.NewServeMux()
	oi.registerRESTHandlers(mux)
	call := func(method, path, body string) (int, string) {
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequest(method, path, strings.NewReader(body)))
		return recorder.Code, recorder.Body.String()
	}
	const request = `{"inputs":[{"name":"x","datatype":"FP32","shape":[1],"data":[1]}]}`

	for path, want := range map[string]string{
		"/v2/health/live":                          `{"live":true}`,
		"/v2/health/ready":                         `{"ready":true}`,
		"/v2/models/test-model/ready":              `{"ready":true}`,
		"/v2/models/test-model/versions/1.0/ready": `{"ready":true}`,
	} {
		code, body := call(http.MethodGet, path, "")
		require.Equal(t, http.StatusOK, code, path)
		require.JSONEq(t, want, body, path)
	}
	code, body := call(http.MethodGet, "/v2", "")
	require.Equal(t, http.StatusOK, code)
	require.Contains(t, body, `"name"`)
	for _, path := range []string{"/v2/models/test-model", "/v2/models/test-model/versions/1.0"} {
		code, body = call(http.MethodGet, path, "")
		require.Equal(t, http.StatusOK, code, path)
		require.Contains(t, body, `"inputs":[{"name":"input","datatype":"FP32","shape":[1,3]}]`, path)
		require.Contains(t, body, `"outputs":[{"name":"output","datatype":"FP32","shape":[1,1]}]`, path)
	}
	for _, path := range []string{"/v2/models/test-model/infer", "/v2/models/test-model/versions/1.0/infer"} {
		code, body = call(http.MethodPost, path, request)
		require.Equal(t, http.StatusOK, code, "%s: %s", path, body)
	}

	code, _ = call(http.MethodGet, "/v2/models/test-model/infer", "")
	require.Equal(t, http.StatusMethodNotAllowed, code)
	for _, path := range []string{"/v2/models/other/infer", "/v2/models/other", "/v2/models/other/ready", "/v2/models/", "/v2/nothing"} {
		code, body = call(http.MethodPost, path, request)
		require.Equal(t, http.StatusNotFound, code, "%s: %s", path, body)
		require.Contains(t, body, `"error"`, path)
	}
	// the binary data extension of the protocol is said not to be there
	recorder := httptest.NewRecorder()
	binaryRequest := httptest.NewRequest(http.MethodPost, "/v2/models/test-model/infer", strings.NewReader(request))
	binaryRequest.Header.Set("Inference-Header-Content-Length", "10")
	mux.ServeHTTP(recorder, binaryRequest)
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.Contains(t, recorder.Body.String(), "binary data extension")
	code, body = call(http.MethodPost, "/v2/models/test-model/infer",
		`{"inputs":[{"name":"x","datatype":"FP32","shape":[1],"parameters":{"binary_data_size":4}}]}`)
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, body, "binary data extension")
}
