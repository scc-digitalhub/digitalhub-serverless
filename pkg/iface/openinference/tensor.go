/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

package openinference

// Tensor datatypes, validation and conversion shared by the REST and gRPC paths.
//
// The function always receives and returns tensors in the REST (JSON) form. BYTES
// elements are JSON strings on both sides: plain text when the bytes are valid UTF-8,
// otherwise base64, flagged with the tensor parameter "content_type": "base64"
// (the convention MLServer uses). A function returning binary BYTES must base64 them
// and set the same parameter on the output tensor.

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf8"

	pb "github.com/scc-digitalhub/digitalhub-serverless/pkg/proto/inference/v2"
)

const (
	// ContentTypeParameter is the tensor parameter that marks BYTES elements as base64.
	ContentTypeParameter = "content_type"
	// ContentTypeBase64 is the ContentTypeParameter value for base64-encoded BYTES.
	ContentTypeBase64 = "base64"
)

type dataKind int

const (
	kindBool dataKind = iota
	kindInt
	kindUint
	kindFloat
	kindBytes
)

type datatypeInfo struct {
	name string
	kind dataKind
	bits int // element width; 0 for BYTES
}

var datatypes = map[string]datatypeInfo{
	"BOOL":   {"BOOL", kindBool, 8},
	"INT8":   {"INT8", kindInt, 8},
	"INT16":  {"INT16", kindInt, 16},
	"INT32":  {"INT32", kindInt, 32},
	"INT64":  {"INT64", kindInt, 64},
	"UINT8":  {"UINT8", kindUint, 8},
	"UINT16": {"UINT16", kindUint, 16},
	"UINT32": {"UINT32", kindUint, 32},
	"UINT64": {"UINT64", kindUint, 64},
	"FP16":   {"FP16", kindFloat, 16},
	"BF16":   {"BF16", kindFloat, 16},
	"FP32":   {"FP32", kindFloat, 32},
	"FP64":   {"FP64", kindFloat, 64},
	"BYTES":  {"BYTES", kindBytes, 0},
}

// lookupDatatype accepts only the protocol's upper-case datatype names.
func lookupDatatype(name string) (datatypeInfo, error) {
	if dt, ok := datatypes[name]; ok {
		return dt, nil
	}
	if _, ok := datatypes[strings.ToUpper(name)]; ok {
		return datatypeInfo{}, fmt.Errorf("unsupported datatype %q (datatypes are upper-case: %q)", name, strings.ToUpper(name))
	}
	if name == "" {
		return datatypeInfo{}, fmt.Errorf("missing datatype")
	}
	return datatypeInfo{}, fmt.Errorf("unsupported datatype %q", name)
}

// needsRaw reports whether the datatype has no typed field in InferTensorContents.
func (dt datatypeInfo) needsRaw() bool {
	return dt.name == "FP16" || dt.name == "BF16"
}

// elementCount returns how many elements a shape holds; an empty shape is a scalar.
func elementCount(shape []int64) (int64, error) {
	n := int64(1)
	for _, d := range shape {
		if d < 0 {
			return 0, fmt.Errorf("shape %v has a negative dimension", shape)
		}
		if d != 0 && n > math.MaxInt64/d {
			return 0, fmt.Errorf("shape %v is too large", shape)
		}
		n *= d
	}
	return n, nil
}

func checkElementCount(shape []int64, count int) error {
	n, err := elementCount(shape)
	if err != nil {
		return err
	}
	if n != int64(count) {
		return fmt.Errorf("shape %v holds %d elements but %d were provided", shape, n, count)
	}
	return nil
}

// isBase64Bytes reports whether a tensor's parameters mark its BYTES elements as base64.
func isBase64Bytes(parameters map[string]any) bool {
	value, ok := parameters[ContentTypeParameter].(string)
	return ok && value == ContentTypeBase64
}

// walkData visits tensor data elements in row-major order. It accepts a flat array
// and the nested form REST allows (and that ndarray.tolist() produces); data that
// is not an array is a single element, and nil data has no elements. A []byte is
// one BYTES element, not an array.
//
// Nested arrays must be regular: the arrays of one depth have the same length,
// and every element is at the same depth. The nesting need not be that of the
// shape (a tensor of three dimensions may come as rows), but data that no
// array library takes, such as [[1,2,3],[4]], is refused here.
func walkData(data any, visit func(any) error) error {
	if data == nil {
		return nil
	}
	var lengths []int // of the arrays at each depth
	elementDepth := -1
	array := func(depth, length int) error {
		if elementDepth >= 0 && depth >= elementDepth {
			return fmt.Errorf("the data mixes elements and arrays at depth %d", depth)
		}
		if depth == len(lengths) {
			lengths = append(lengths, length)
		} else if lengths[depth] != length {
			return fmt.Errorf("the data nests arrays of %d and of %d elements at depth %d", lengths[depth], length, depth)
		}
		return nil
	}
	element := func(depth int, value any) error {
		if elementDepth < 0 {
			if depth < len(lengths) {
				return fmt.Errorf("the data mixes elements and arrays at depth %d", depth)
			}
			elementDepth = depth
		} else if depth != elementDepth {
			return fmt.Errorf("the data mixes elements and arrays at depth %d", min(depth, elementDepth))
		}
		return visit(value)
	}
	var walk func(any, int) error
	walk = func(value any, depth int) error {
		switch typed := value.(type) {
		case []any:
			if err := array(depth, len(typed)); err != nil {
				return err
			}
			for _, item := range typed {
				if err := walk(item, depth+1); err != nil {
					return err
				}
			}
			return nil
		case []byte, string, json.Number, nil:
			return element(depth, value)
		}
		reflected := reflect.ValueOf(value)
		if kind := reflected.Kind(); kind == reflect.Slice || kind == reflect.Array {
			if err := array(depth, reflected.Len()); err != nil {
				return err
			}
			for i := 0; i < reflected.Len(); i++ {
				if err := walk(reflected.Index(i).Interface(), depth+1); err != nil {
					return err
				}
			}
			return nil
		}
		return element(depth, value)
	}
	return walk(data, 0)
}

func isArray(data any) bool {
	if _, ok := data.([]byte); ok || data == nil {
		return false
	}
	kind := reflect.ValueOf(data).Kind()
	return kind == reflect.Slice || kind == reflect.Array
}

func describe(value any) string {
	if s, ok := value.(string); ok {
		if len(s) > 32 {
			s = s[:32] + "..."
		}
		return fmt.Sprintf("string %q", s)
	}
	if value == nil {
		return "null"
	}
	return fmt.Sprintf("%T %v", value, value)
}

// elementFloat parses a floating-point element. Besides numbers it accepts the
// strings "NaN", "Infinity" and "-Infinity", which is how Python's JSON
// encoder writes non-finite floats.
func elementFloat(value any) (float64, error) {
	switch typed := value.(type) {
	case json.Number:
		f, err := strconv.ParseFloat(string(typed), 64)
		if err != nil {
			return 0, fmt.Errorf("invalid number %s", typed)
		}
		return f, nil
	case string:
		switch typed {
		case "NaN":
			return math.NaN(), nil
		case "Infinity":
			return math.Inf(1), nil
		case "-Infinity":
			return math.Inf(-1), nil
		}
		return 0, fmt.Errorf("expected a number, got %s", describe(value))
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Float32, reflect.Float64:
		return reflected.Float(), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return float64(reflected.Int()), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return float64(reflected.Uint()), nil
	}
	return 0, fmt.Errorf("expected a number, got %s", describe(value))
}

// integralFloat parses an element written as a float (e.g. 2.0 or 1e3) that must
// hold an integer value.
func integralFloat(value any) (float64, error) {
	f, err := elementFloat(value)
	if err != nil {
		return 0, err
	}
	if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
		return 0, fmt.Errorf("expected an integer, got %s", describe(value))
	}
	return f, nil
}

func elementInt(value any, bits int) (int64, error) {
	var n int64
	switch typed := value.(type) {
	case json.Number:
		parsed, err := strconv.ParseInt(string(typed), 10, 64)
		if err == nil {
			n = parsed
			break
		}
		if numErr, ok := err.(*strconv.NumError); ok && numErr.Err == strconv.ErrRange {
			return 0, fmt.Errorf("value %s out of range for INT%d", typed, bits)
		}
		f, err := integralFloat(value)
		if err != nil {
			return 0, err
		}
		if f < -(1<<63) || f >= 1<<63 {
			return 0, fmt.Errorf("value %s out of range for INT%d", typed, bits)
		}
		n = int64(f)
	default:
		reflected := reflect.ValueOf(value)
		switch reflected.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			n = reflected.Int()
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			if reflected.Uint() > math.MaxInt64 {
				return 0, fmt.Errorf("value %d out of range for INT%d", reflected.Uint(), bits)
			}
			n = int64(reflected.Uint())
		default:
			f, err := integralFloat(value)
			if err != nil {
				return 0, err
			}
			if f < -(1<<63) || f >= 1<<63 {
				return 0, fmt.Errorf("value %v out of range for INT%d", f, bits)
			}
			n = int64(f)
		}
	}
	if bits < 64 && (n < -(1<<(bits-1)) || n > 1<<(bits-1)-1) {
		return 0, fmt.Errorf("value %d out of range for INT%d", n, bits)
	}
	return n, nil
}

func elementUint(value any, bits int) (uint64, error) {
	var n uint64
	switch typed := value.(type) {
	case json.Number:
		parsed, err := strconv.ParseUint(string(typed), 10, 64)
		if err == nil {
			n = parsed
			break
		}
		if numErr, ok := err.(*strconv.NumError); ok && numErr.Err == strconv.ErrRange {
			return 0, fmt.Errorf("value %s out of range for UINT%d", typed, bits)
		}
		f, err := integralFloat(value)
		if err != nil {
			return 0, err
		}
		if f < 0 || f >= 1<<64 {
			return 0, fmt.Errorf("value %s out of range for UINT%d", typed, bits)
		}
		n = uint64(f)
	default:
		reflected := reflect.ValueOf(value)
		switch reflected.Kind() {
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			n = reflected.Uint()
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			if reflected.Int() < 0 {
				return 0, fmt.Errorf("value %d out of range for UINT%d", reflected.Int(), bits)
			}
			n = uint64(reflected.Int())
		default:
			f, err := integralFloat(value)
			if err != nil {
				return 0, err
			}
			if f < 0 || f >= 1<<64 {
				return 0, fmt.Errorf("value %v out of range for UINT%d", f, bits)
			}
			n = uint64(f)
		}
	}
	if bits < 64 && n > 1<<bits-1 {
		return 0, fmt.Errorf("value %d out of range for UINT%d", n, bits)
	}
	return n, nil
}

func elementBool(value any) (bool, error) {
	if b, ok := value.(bool); ok {
		return b, nil
	}
	return false, fmt.Errorf("expected a boolean, got %s", describe(value))
}

func elementBytes(value any, base64Encoded bool) ([]byte, error) {
	switch typed := value.(type) {
	case []byte:
		return typed, nil
	case string:
		if !base64Encoded {
			return []byte(typed), nil
		}
		decoded, err := base64.StdEncoding.DecodeString(typed)
		if err != nil {
			return nil, fmt.Errorf("invalid base64 element: %v", err)
		}
		return decoded, nil
	}
	return nil, fmt.Errorf("expected a string, got %s", describe(value))
}

// floatElements are float elements that came in a binary form, written as JSON
// by the gateway. Each is written as a float, with a fraction or an exponent:
// a reader that tells integers from floats, as Python does, then reads 2.0 and
// -0.0, and not the integers 2 and 0. The digits are the fewest that name the
// value at its width, as encoding/json writes them.
type floatElements struct {
	narrow []float32
	wide   []float64
	// named writes NaN and the infinities as the strings that name them in
	// the JSON form; they are an error otherwise.
	named bool
}

func (f floatElements) MarshalJSON() ([]byte, error) {
	count, bits := len(f.wide), 64
	if f.narrow != nil {
		count, bits = len(f.narrow), 32
	}
	out := make([]byte, 0, 2+12*count)
	out = append(out, '[')
	for i := 0; i < count; i++ {
		if i > 0 {
			out = append(out, ',')
		}
		value := 0.0
		if bits == 32 {
			value = float64(f.narrow[i])
		} else {
			value = f.wide[i]
		}
		var err error
		if out, err = appendJSONFloat(out, value, bits, f.named); err != nil {
			return nil, fmt.Errorf("element %d: %w", i, err)
		}
	}
	return append(out, ']'), nil
}

// appendJSONFloat writes one float of 32 or 64 bits.
func appendJSONFloat(out []byte, value float64, bits int, named bool) ([]byte, error) {
	switch {
	case math.IsNaN(value) || math.IsInf(value, 0):
		if !named {
			return nil, fmt.Errorf("unsupported value: %v", value)
		}
		switch {
		case math.IsNaN(value):
			return append(out, `"NaN"`...), nil
		case value > 0:
			return append(out, `"Infinity"`...), nil
		}
		return append(out, `"-Infinity"`...), nil
	case value == 0:
		if math.Signbit(value) {
			return append(out, "-0.0"...), nil
		}
		return append(out, "0.0"...), nil
	}
	// as encoding/json, and ES6: an exponent below 1e-6 and from 1e21
	abs := math.Abs(value)
	exponent := abs < 1e-6 || abs >= 1e21
	if bits == 32 {
		exponent = float32(abs) < 1e-6 || float32(abs) >= 1e21
	}
	if !exponent {
		start := len(out)
		out = strconv.AppendFloat(out, value, 'f', -1, bits)
		for _, c := range out[start:] {
			if c == '.' {
				return out, nil
			}
		}
		return append(out, '.', '0'), nil
	}
	out = strconv.AppendFloat(out, value, 'e', -1, bits)
	// e-09 is written e-9
	if n := len(out); n >= 4 && out[n-4] == 'e' && out[n-3] == '-' && out[n-2] == '0' {
		out[n-2] = out[n-1]
		out = out[:n-1]
	}
	return out, nil
}

// quoteNonFinite rewrites the bare words NaN, Infinity and -Infinity as the
// strings "NaN", "Infinity" and "-Infinity", and reports whether it found
// any. JSON has no such words, but Python's json module writes them for
// non-finite floats; the strings are how the JSON form names those values.
func quoteNonFinite(data []byte) ([]byte, bool) {
	var out []byte
	inString := false
	copied := 0
	for i := 0; i < len(data); i++ {
		c := data[i]
		if inString {
			if c == '\\' {
				i++
			} else if c == '"' {
				inString = false
			}
			continue
		}
		word := ""
		switch {
		case c == '"':
			inString = true
		case c == 'N' && bytes.HasPrefix(data[i:], []byte("NaN")):
			word = "NaN"
		case c == 'I' && bytes.HasPrefix(data[i:], []byte("Infinity")):
			word = "Infinity"
		case c == '-' && bytes.HasPrefix(data[i:], []byte("-Infinity")):
			word = "-Infinity"
		}
		if word == "" {
			continue
		}
		if out == nil {
			out = make([]byte, 0, len(data)+16)
		}
		out = append(out, data[copied:i]...)
		out = append(out, '"')
		out = append(out, word...)
		out = append(out, '"')
		i += len(word) - 1
		copied = i + 1
	}
	if out == nil {
		return data, false
	}
	return append(out, data[copied:]...), true
}

// tensorValues holds a tensor's elements, flattened and typed by its datatype.
type tensorValues struct {
	datatype datatypeInfo
	count    int
	bools    []bool
	ints     []int64
	uints    []uint64
	floats   []float64
	bytes    [][]byte
}

// parseTensorData validates JSON tensor data against its datatype and counts its
// elements; with keep it also collects them.
func parseTensorData(dt datatypeInfo, data any, base64Bytes, keep bool) (*tensorValues, error) {
	values := &tensorValues{datatype: dt}
	err := walkData(data, func(element any) error {
		var err error
		switch dt.kind {
		case kindBool:
			var b bool
			if b, err = elementBool(element); err == nil && keep {
				values.bools = append(values.bools, b)
			}
		case kindInt:
			var n int64
			if n, err = elementInt(element, dt.bits); err == nil && keep {
				values.ints = append(values.ints, n)
			}
		case kindUint:
			var n uint64
			if n, err = elementUint(element, dt.bits); err == nil && keep {
				values.uints = append(values.uints, n)
			}
		case kindFloat:
			var f float64
			if f, err = elementFloat(element); err == nil && keep {
				values.floats = append(values.floats, f)
			}
		case kindBytes:
			var b []byte
			if b, err = elementBytes(element, base64Bytes); err == nil && keep {
				values.bytes = append(values.bytes, b)
			}
		}
		if err != nil {
			return fmt.Errorf("element %d: %w", values.count, err)
		}
		values.count++
		return nil
	})
	if err != nil {
		return nil, err
	}
	return values, nil
}

// checkInputTensor validates a REST input tensor before it reaches the function.
func checkInputTensor(input *RESTInferInputTensor) error {
	_, err := parseInputTensor(input, false)
	return err
}

// parseInputTensor validates a REST input tensor; with keep it returns its
// elements.
func parseInputTensor(input *RESTInferInputTensor, keep bool) (*tensorValues, error) {
	dt, err := lookupDatatype(input.Datatype)
	if err != nil {
		return nil, err
	}
	if input.Shape == nil {
		return nil, fmt.Errorf("missing shape")
	}
	if input.Data == nil {
		if _, ok := input.Parameters["binary_data_size"]; ok {
			return nil, fmt.Errorf("the binary data extension is not supported")
		}
	}
	values, err := parseTensorData(dt, input.Data, dt.kind == kindBytes && isBase64Bytes(input.Parameters), keep)
	if err != nil {
		return nil, err
	}
	if err := checkElementCount(input.Shape, values.count); err != nil {
		return nil, err
	}
	return values, nil
}

// checkOutputTensor validates a function's output tensor. A missing shape is
// inferred from the data. With keep it returns the elements.
func checkOutputTensor(output *RESTInferOutputTensor, keep bool) (*tensorValues, error) {
	dt, err := lookupDatatype(output.Datatype)
	if err != nil {
		return nil, err
	}
	values, err := parseTensorData(dt, output.Data, dt.kind == kindBytes && isBase64Bytes(output.Parameters), keep)
	if err != nil {
		return nil, err
	}
	if output.Shape == nil {
		if isArray(output.Data) || output.Data == nil {
			output.Shape = []int64{int64(values.count)}
		} else {
			output.Shape = []int64{}
		}
	}
	if err := checkElementCount(output.Shape, values.count); err != nil {
		return nil, err
	}
	return values, nil
}

// contents renders the values in the typed InferTensorContents fields.
func (v *tensorValues) contents() *pb.InferTensorContents {
	contents := &pb.InferTensorContents{}
	switch v.datatype.name {
	case "BOOL":
		contents.BoolContents = v.bools
	case "INT8", "INT16", "INT32":
		contents.IntContents = make([]int32, len(v.ints))
		for i, n := range v.ints {
			contents.IntContents[i] = int32(n)
		}
	case "INT64":
		contents.Int64Contents = v.ints
	case "UINT8", "UINT16", "UINT32":
		contents.UintContents = make([]uint32, len(v.uints))
		for i, n := range v.uints {
			contents.UintContents[i] = uint32(n)
		}
	case "UINT64":
		contents.Uint64Contents = v.uints
	case "FP32":
		contents.Fp32Contents = make([]float32, len(v.floats))
		for i, f := range v.floats {
			contents.Fp32Contents[i] = float32(f)
		}
	case "FP64":
		contents.Fp64Contents = v.floats
	case "BYTES":
		contents.BytesContents = v.bytes
	}
	return contents
}

// raw renders the values in the protocol's raw little-endian layout; BYTES
// elements are each preceded by their 4-byte little-endian length.
func (v *tensorValues) raw() []byte {
	dt := v.datatype
	var out []byte
	switch dt.kind {
	case kindBool:
		out = make([]byte, len(v.bools))
		for i, b := range v.bools {
			if b {
				out[i] = 1
			}
		}
	case kindInt, kindUint:
		size := dt.bits / 8
		n := len(v.ints) + len(v.uints)
		out = make([]byte, n*size)
		for i := 0; i < n; i++ {
			var bits uint64
			if dt.kind == kindInt {
				bits = uint64(v.ints[i])
			} else {
				bits = v.uints[i]
			}
			for b := 0; b < size; b++ {
				out[i*size+b] = byte(bits >> (8 * b))
			}
		}
	case kindFloat:
		out = make([]byte, 0, len(v.floats)*dt.bits/8)
		for _, f := range v.floats {
			switch dt.name {
			case "FP16":
				out = binary.LittleEndian.AppendUint16(out, float32ToFloat16(float32(f)))
			case "BF16":
				out = binary.LittleEndian.AppendUint16(out, float32ToBFloat16(float32(f)))
			case "FP32":
				out = binary.LittleEndian.AppendUint32(out, math.Float32bits(float32(f)))
			case "FP64":
				out = binary.LittleEndian.AppendUint64(out, math.Float64bits(f))
			}
		}
	case kindBytes:
		for _, b := range v.bytes {
			out = binary.LittleEndian.AppendUint32(out, uint32(len(b)))
			out = append(out, b...)
		}
	}
	if out == nil {
		out = []byte{}
	}
	return out
}

// splitRawBytes splits raw BYTES contents into elements, each stored as a 4-byte
// little-endian length followed by that many bytes.
func splitRawBytes(data []byte) ([][]byte, error) {
	elements := [][]byte{}
	for len(data) > 0 {
		if len(data) < 4 {
			return nil, fmt.Errorf("tensor: BYTES element length truncated (%d trailing bytes)", len(data))
		}
		size := binary.LittleEndian.Uint32(data)
		data = data[4:]
		if uint64(size) > uint64(len(data)) {
			return nil, fmt.Errorf("tensor: BYTES element of %d bytes exceeds the %d remaining", size, len(data))
		}
		elements = append(elements, data[:size:size])
		data = data[size:]
	}
	return elements, nil
}

// bytesToJSONStrings renders BYTES elements for the function: plain strings when
// every element is valid UTF-8, otherwise base64 strings (reported by the result).
func bytesToJSONStrings(elements [][]byte) ([]string, bool) {
	encoded := false
	for _, element := range elements {
		if !utf8.Valid(element) {
			encoded = true
			break
		}
	}
	out := make([]string, len(elements))
	for i, element := range elements {
		if encoded {
			out[i] = base64.StdEncoding.EncodeToString(element)
		} else {
			out[i] = string(element)
		}
	}
	return out, encoded
}

func checkIntRange[T int32 | uint32](values []T, dt datatypeInfo) error {
	if dt.bits >= 32 {
		return nil
	}
	for i, value := range values {
		var err error
		if dt.kind == kindInt {
			_, err = elementInt(int64(value), dt.bits)
		} else {
			_, err = elementUint(uint64(value), dt.bits)
		}
		if err != nil {
			return fmt.Errorf("element %d: %w", i, err)
		}
	}
	return nil
}

// float32ToFloat16 converts to IEEE 754 half precision, rounding to nearest even.
func float32ToFloat16(f float32) uint16 {
	bits := math.Float32bits(f)
	sign := uint16(bits>>16) & 0x8000
	exponent := int32(bits>>23) & 0xff
	mantissa := bits & 0x7fffff

	if exponent == 0xff {
		if mantissa != 0 {
			return sign | 0x7e00 // NaN
		}
		return sign | 0x7c00 // Inf
	}
	halfExponent := exponent - 127 + 15
	if halfExponent >= 0x1f {
		return sign | 0x7c00 // overflow
	}
	if halfExponent <= 0 {
		if halfExponent < -10 {
			return sign // underflow to zero
		}
		// Subnormal: shift the mantissa, implicit bit included, into place.
		return sign | uint16(roundShift(mantissa|0x800000, uint32(14-halfExponent)))
	}
	// A carry out of the mantissa correctly bumps the exponent (up to Inf).
	return sign | uint16(uint32(halfExponent)<<10+roundShift(mantissa, 13))
}

// roundShift shifts value right, rounding to nearest even.
func roundShift(value, shift uint32) uint32 {
	result := value >> shift
	remainder := value & (1<<shift - 1)
	half := uint32(1) << (shift - 1)
	if remainder > half || (remainder == half && result&1 == 1) {
		result++
	}
	return result
}

// float32ToBFloat16 converts to bfloat16, rounding to nearest even.
func float32ToBFloat16(f float32) uint16 {
	bits := math.Float32bits(f)
	if bits&0x7fffffff > 0x7f800000 {
		return uint16(bits>>16) | 0x40 // quiet NaN
	}
	return uint16((bits + 0x7fff + (bits>>16)&1) >> 16)
}

func bfloat16ToFloat32(bits uint16) float32 {
	return math.Float32frombits(uint32(bits) << 16)
}
