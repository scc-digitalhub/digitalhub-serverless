/*
SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler

SPDX-License-Identifier: Apache-2.0
*/

package tvm

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
)

// DLPack type codes (dlpack.h DLDataTypeCode).
const (
	dlInt   = 0
	dlUInt  = 1
	dlFloat = 2
)

// dtypeInfo: DLPack (code, bits) + the metadata.json TVM dtype name (e.g. "float32").
type dtypeInfo struct {
	code, bits uint8
	tvmName    string
}

// dtypeTable is the source of truth for supported native dtypes, keyed by v2
// datatype name; every mapping below derives from it. FP16/BOOL deferred (mirrors rust).
var dtypeTable = map[string]dtypeInfo{
	"FP32":   {dlFloat, 32, "float32"},
	"FP64":   {dlFloat, 64, "float64"},
	"INT8":   {dlInt, 8, "int8"},
	"INT16":  {dlInt, 16, "int16"},
	"INT32":  {dlInt, 32, "int32"},
	"INT64":  {dlInt, 64, "int64"},
	"UINT8":  {dlUInt, 8, "uint8"},
	"UINT16": {dlUInt, 16, "uint16"},
	"UINT32": {dlUInt, 32, "uint32"},
	"UINT64": {dlUInt, 64, "uint64"},
}

// derived from dtypeTable: TVM dtype names, and the reverse (code, bits) -> v2 map.
var (
	dlpackToV2Name = func() map[[2]int]string {
		m := make(map[[2]int]string, len(dtypeTable))
		for name, info := range dtypeTable {
			m[[2]int{int(info.code), int(info.bits)}] = name
		}
		return m
	}()
	// metadata.json states TVM dtype names ("int8"); the v2 wire wants "INT8".
	tvmToV2Name = func() map[string]string {
		m := make(map[string]string, len(dtypeTable))
		for name, info := range dtypeTable {
			m[info.tvmName] = name
		}
		return m
	}()
)

// v2ToDLPack maps a v2 datatype to a DLPack (code, bits) pair; FP16/BOOL deferred.
func v2ToDLPack(datatype string) (code, bits uint8, err error) {
	if datatype == "FP16" {
		return 0, 0, fmt.Errorf("datatype 'FP16' is not supported by this serve image (deferred)")
	}
	info, ok := dtypeTable[datatype]
	if !ok {
		return 0, 0, fmt.Errorf("unsupported datatype %q", datatype)
	}
	return info.code, info.bits, nil
}

// Older manifests omit dtype for FP32 tensors.
func (s tensorSpec) v2Datatype() string {
	if s.Dtype == "" {
		return "FP32"
	}
	return tvmToV2Name[s.Dtype]
}

// supportedTvmDtype reports whether a metadata.json TVM dtype name is serveable.
func supportedTvmDtype(dt string) bool {
	_, ok := tvmToV2Name[dt]
	return ok
}

// dlpackToV2 maps a DLPack (code, bits) pair back to a v2 datatype string.
func dlpackToV2(code, bits int) (string, error) {
	if name, ok := dlpackToV2Name[[2]int{code, bits}]; ok {
		return name, nil
	}
	return "", fmt.Errorf("unsupported output dtype (code=%d bits=%d); FP16/others deferred", code, bits)
}

// collectNumbers flattens a JSON-decoded tensor payload (flat or nested) into a
// flat []json.Number, preserving integer precision (request decoded with UseNumber).
func collectNumbers(v any) ([]json.Number, error) {
	var out []json.Number
	var rec func(any) error
	rec = func(x any) error {
		switch t := x.(type) {
		case []any:
			for _, e := range t {
				if err := rec(e); err != nil {
					return err
				}
			}
		case json.Number:
			out = append(out, t)
		case float64:
			out = append(out, json.Number(strconv.FormatFloat(t, 'g', -1, 64)))
		case nil:
			return fmt.Errorf("nil data element")
		default:
			return fmt.Errorf("unsupported data element type %T", x)
		}
		return nil
	}
	if err := rec(v); err != nil {
		return nil, err
	}
	return out, nil
}

func integerNumber(n json.Number) (*big.Int, error) {
	f, err := n.Float64()
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) || math.Trunc(f) != f || f < -0x1p63 || f > 0x1p64 {
		return nil, fmt.Errorf("value %s must be a finite integer", n)
	}
	if f == 0 {
		mantissa := n.String()
		if i := strings.IndexAny(mantissa, "eE"); i >= 0 {
			mantissa = mantissa[:i]
		}
		if strings.Trim(mantissa, "-.0") != "" {
			return nil, fmt.Errorf("value %s must be an integer", n)
		}
		return big.NewInt(0), nil
	}
	value, ok := new(big.Rat).SetString(n.String())
	if !ok || !value.IsInt() {
		return nil, fmt.Errorf("value %s must be an integer", n)
	}
	return value.Num(), nil
}

func numInt64(n json.Number) (int64, error) {
	if value, err := n.Int64(); err == nil {
		return value, nil
	}
	value, err := integerNumber(n)
	if err != nil {
		return 0, err
	}
	if !value.IsInt64() {
		return 0, fmt.Errorf("value %s is out of range for INT64", n)
	}
	return value.Int64(), nil
}

func numUint64(n json.Number) (uint64, error) {
	if value, err := strconv.ParseUint(n.String(), 10, 64); err == nil {
		return value, nil
	}
	value, err := integerNumber(n)
	if err != nil {
		return 0, err
	}
	if !value.IsUint64() {
		return 0, fmt.Errorf("value %s is out of range for UINT64", n)
	}
	return value.Uint64(), nil
}

// encodeInputBytes packs numbers into raw little-endian bytes for the v2 datatype.
// Each element goes through its uint64 bit pattern, low bits/8 bytes written LE:
// two's-complement truncation makes that identical to the per-dtype casts.
func encodeInputBytes(nums []json.Number, datatype string) ([]byte, error) {
	info, ok := dtypeTable[datatype]
	if !ok {
		// defensively dead: v2ToDLPack already validated the datatype upstream.
		return nil, fmt.Errorf("unsupported datatype %q (FP16/others deferred)", datatype)
	}
	width := int(info.bits) / 8
	b := make([]byte, len(nums)*width)
	for i, n := range nums {
		var u uint64
		switch info.code {
		case dlFloat:
			f, err := n.Float64()
			if err != nil {
				return nil, err
			}
			if math.IsInf(f, 0) || math.IsNaN(f) {
				return nil, fmt.Errorf("value %s must be finite", n)
			}
			if info.bits == 32 {
				if math.IsInf(float64(float32(f)), 0) {
					return nil, fmt.Errorf("value %s is out of range for %s", n, datatype)
				}
				u = uint64(math.Float32bits(float32(f)))
			} else {
				u = math.Float64bits(f)
			}
		case dlInt:
			v, err := numInt64(n)
			if err != nil {
				return nil, err
			}
			if info.bits < 64 && (v < -(int64(1)<<(info.bits-1)) || v >= int64(1)<<(info.bits-1)) {
				return nil, fmt.Errorf("value %s is out of range for %s", n, datatype)
			}
			u = uint64(v)
		default: // dlUInt
			v, err := numUint64(n)
			if err != nil {
				return nil, err
			}
			if info.bits < 64 && v >= uint64(1)<<info.bits {
				return nil, fmt.Errorf("value %s is out of range for %s", n, datatype)
			}
			u = v
		}
		for k := 0; k < width; k++ {
			b[i*width+k] = byte(u >> (8 * k))
		}
	}
	return b, nil
}

// decodeLE reads `width` LE bytes per element into a uint64 that conv turns into T.
func decodeLE[T any](b []byte, width int, conv func(uint64) T) []T {
	out := make([]T, len(b)/width)
	for i := range out {
		var u uint64
		for k := 0; k < width; k++ {
			u |= uint64(b[i*width+k]) << (8 * k)
		}
		out[i] = conv(u)
	}
	return out
}

// decodeOutputData decodes raw LE bytes of the v2 datatype into a typed slice.
// UINT8 uses []int (not []uint8/[]byte, which json would base64-encode).
func decodeOutputData(b []byte, datatype string) (any, error) {
	switch datatype {
	case "FP32":
		return decodeLE(b, 4, func(u uint64) float32 { return math.Float32frombits(uint32(u)) }), nil
	case "FP64":
		return decodeLE(b, 8, math.Float64frombits), nil
	case "INT8":
		return decodeLE(b, 1, func(u uint64) int8 { return int8(u) }), nil
	case "INT16":
		return decodeLE(b, 2, func(u uint64) int16 { return int16(u) }), nil
	case "INT32":
		return decodeLE(b, 4, func(u uint64) int32 { return int32(u) }), nil
	case "INT64":
		return decodeLE(b, 8, func(u uint64) int64 { return int64(u) }), nil
	case "UINT8":
		return decodeLE(b, 1, func(u uint64) int { return int(u) }), nil
	case "UINT16":
		return decodeLE(b, 2, func(u uint64) uint16 { return uint16(u) }), nil
	case "UINT32":
		return decodeLE(b, 4, func(u uint64) uint32 { return uint32(u) }), nil
	case "UINT64":
		return decodeLE(b, 8, func(u uint64) uint64 { return u }), nil
	default:
		// defensively dead: dlpackToV2 only ever produces the names above.
		return nil, fmt.Errorf("unsupported output datatype %q", datatype)
	}
}
