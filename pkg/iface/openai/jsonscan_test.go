// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package openai

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
)

// scan gives a document to a scanner in pieces of the given size and returns
// what it emits, in order.
func scan(document string, piece int, paths ...string) []string {
	var found []string
	scanner := newJSONScanner(func(path string, raw []byte) {
		found = append(found, path+"="+string(raw))
	}, paths...)
	for begin := 0; begin < len(document); begin += piece {
		scanner.Write([]byte(document[begin:min(begin+piece, len(document))]))
	}
	return found
}

func TestTheScannerGivesTheValuesAskedFor(t *testing.T) {
	document := `{
	  "id": "chatcmpl-1", "object": "chat.completion", "model": "my-model",
	  "messages": [{"role": "user", "content": [{"type": "text", "text": "the \"model\": \"wrong\" } ] is quoted \\"}, {"model": "nested"}]}],
	  "choices": [
	    {"index": 0, "message": {"content": "a } in text", "finish_reason": "too deep"}, "finish_reason": "stop"},
	    {"index": 1, "finish_reason":null},
	    {"finish_reason" : "length", "index": 2}
	  ],
	  "stream": true, "temperature": 0.25, "max_tokens":128,
	  "usage": {"prompt_tokens": 12, "completion_tokens": 34, "details": {"cached": [1, 2]}},
	  "model_extra": "not the model", "tail": -1.5e3}`
	want := []string{
		`id="chatcmpl-1"`, `model="my-model"`,
		`choices.[].finish_reason="stop"`, `choices.[].finish_reason=null`, `choices.[].finish_reason="length"`,
		`stream=true`, `temperature=0.25`, `max_tokens=128`,
		`usage={"prompt_tokens": 12, "completion_tokens": 34, "details": {"cached": [1, 2]}}`,
		`tail=-1.5e3`,
	}
	paths := []string{"id", "model", "stream", "temperature", "max_tokens", "usage", "choices.[].finish_reason", "tail", "absent"}
	// whatever the pieces the document comes in
	for _, piece := range []int{1, 2, 3, 5, 7, 16, 64, len(document)} {
		if got := scan(document, piece, paths...); !reflect.DeepEqual(got, want) {
			t.Errorf("In pieces of %d:\n got %q\nwant %q", piece, got, want)
		}
	}
}

func TestTheScannerSkipsWhatItIsNotAskedFor(t *testing.T) {
	image := base64.StdEncoding.EncodeToString(make([]byte, 3<<20))
	document := `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + image + `"}}]}],"model":"after-the-image","stream":false}`
	scanner := newJSONScanner(func(string, []byte) {}, "model", "stream")
	var found []string
	scanner.emit = func(path string, raw []byte) { found = append(found, path+"="+string(raw)) }
	for begin := 0; begin < len(document); begin += 32 << 10 {
		scanner.Write([]byte(document[begin:min(begin+32<<10, len(document))]))
	}
	if fmt.Sprint(found) != `[model="after-the-image" stream=false]` {
		t.Errorf("Found %v", found)
	}
	// nothing of the image is kept
	if cap(scanner.capture) > maxCapture || cap(scanner.key) > 2*maxKey {
		t.Errorf("The scanner holds %d and %d bytes", cap(scanner.capture), cap(scanner.key))
	}
	allocations := testing.AllocsPerRun(5, func() {
		again := newJSONScanner(func(string, []byte) {}, "model", "stream")
		again.Write([]byte(document))
	})
	if allocations > 40 {
		t.Errorf("%v allocations to scan a request with an image", allocations)
	}
}

func TestTheScannerLeavesWhatIsTooLong(t *testing.T) {
	long := strings.Repeat("m", maxCapture)
	document := `{"model":"` + long + `","` + strings.Repeat("k", 100) + `":"x","stream":true}`
	if got := scan(document, 100, "model", "stream"); fmt.Sprint(got) != "[stream=true]" {
		t.Errorf("Got %.80q", got)
	}
	// a key that begins as one asked for, and goes on, is another key
	if got := scan(`{"modelling":1,"model":2}`, 4, "model"); fmt.Sprint(got) != "[model=2]" {
		t.Errorf("Got %q", got)
	}
}

func TestTheScannerSurvivesWhatIsNotJSON(t *testing.T) {
	for _, document := range []string{
		"", "}", "]]]", `"just a string"`, "42", `{"model"`, `{"model":`, `{"model":"unterminated`, `{{{{{{{{{{{{`,
		`[{"model":"in an array"}]`, `{"a":{"b":{"c":{"d":{"e":{"model":"deep"}}}}}}`, "\x00\xff{\"model\": \"x\"}", `{"model":"a"}{"model":"b"}`,
		`{"model":"a\`, `{"\":"model"}`, strings.Repeat(`\`, 9) + `"`,
	} {
		for _, piece := range []int{1, 3, 1000} {
			scan(document, piece, "model", "usage", "choices.[].finish_reason") // must not panic
		}
	}
	// a second document after the first is not read
	if got := scan(`{"model":"a"}{"model":"b"}`, 5, "model"); fmt.Sprint(got) != `[model="a"]` {
		t.Errorf("Got %q", got)
	}
	// only the top level of the document is the request
	if got := scan(`[{"model":"in an array"}]`, 5, "model"); len(got) != 0 {
		t.Errorf("Got %q", got)
	}
}

// randomValue makes a JSON value with awkward strings and nesting.
func randomValue(random *rand.Rand, depth int) any {
	texts := []string{"", "plain", `quote " inside`, `backslash \ inside`, `\"`, `\\`, "{", "}", "[", "]", ",", ":", `"model":"fake"`, "ünïcode ✓", "tab\there", "\\\\\"", "null", "tr\"ue"}
	switch choice := random.Intn(10); {
	case depth > 4 || choice < 3:
		return texts[random.Intn(len(texts))]
	case choice < 5:
		return random.Float64() * 1000
	case choice == 5:
		return random.Intn(3) == 0
	case choice == 6:
		return nil
	case choice < 9:
		object := map[string]any{}
		for range random.Intn(4) {
			object[texts[random.Intn(len(texts))]+fmt.Sprint(random.Intn(3))] = randomValue(random, depth+1)
		}
		return object
	default:
		array := make([]any, random.Intn(4))
		for index := range array {
			array[index] = randomValue(random, depth+1)
		}
		return array
	}
}

func TestTheScannerAgreesWithADecoder(t *testing.T) {
	random := rand.New(rand.NewSource(7))
	for round := range 3000 {
		document := map[string]any{}
		for range random.Intn(6) {
			document[fmt.Sprintf("k%d", random.Intn(8))] = randomValue(random, 1)
		}
		wantModel := randomValue(random, 1)
		wantUsage := randomValue(random, 1)
		document["model"], document["usage"] = wantModel, wantUsage
		choices := make([]any, random.Intn(4))
		var wantReasons []any
		for index := range choices {
			reason := randomValue(random, 3)
			choices[index] = map[string]any{"other": randomValue(random, 3), "finish_reason": reason}
			wantReasons = append(wantReasons, reason)
		}
		document["choices"] = choices
		var encoded []byte
		if round%2 == 0 {
			encoded, _ = json.Marshal(document)
		} else {
			encoded, _ = json.MarshalIndent(document, " ", "\t")
		}

		got := map[string][]any{}
		scanner := newJSONScanner(func(path string, raw []byte) {
			var value any
			if err := json.Unmarshal(raw, &value); err != nil {
				t.Fatalf("Round %d: %s is %q, which does not decode: %v\n%s", round, path, raw, err, encoded)
			}
			got[path] = append(got[path], value)
		}, "model", "usage", "choices.[].finish_reason")
		for rest := encoded; len(rest) > 0; {
			piece := min(1+random.Intn(9), len(rest))
			scanner.Write(rest[:piece])
			rest = rest[piece:]
		}
		// compare as a decoder gives them back
		normal := func(value any) any {
			data, _ := json.Marshal(value)
			var decoded any
			json.Unmarshal(data, &decoded) // nolint: errcheck
			return decoded
		}
		if len(got["model"]) != 1 || !reflect.DeepEqual(got["model"][0], normal(wantModel)) {
			t.Fatalf("Round %d: model is %v, want %v\n%s", round, got["model"], wantModel, encoded)
		}
		if len(got["usage"]) != 1 || !reflect.DeepEqual(got["usage"][0], normal(wantUsage)) {
			t.Fatalf("Round %d: usage is %v, want %v\n%s", round, got["usage"], wantUsage, encoded)
		}
		if len(wantReasons) != len(got["choices.[].finish_reason"]) || (len(wantReasons) > 0 && !reflect.DeepEqual(got["choices.[].finish_reason"], normal(wantReasons))) {
			t.Fatalf("Round %d: finish reasons are %v, want %v\n%s", round, got["choices.[].finish_reason"], wantReasons, encoded)
		}
	}
}

func FuzzTheScanner(f *testing.F) {
	f.Add(`{"model":"m","stream":true,"usage":{"a":1}}`, 3)
	f.Add(`{"choices":[{"finish_reason":"stop"}]}`, 1)
	f.Add(`{"a":"\\\"","model":"x"}`, 2)
	f.Fuzz(func(t *testing.T, document string, piece int) {
		if piece < 1 || piece > 1<<16 {
			piece = 1
		}
		whole := scan(document, len(document)+1, "model", "usage", "choices.[].finish_reason", "stream")
		pieces := scan(document, piece, "model", "usage", "choices.[].finish_reason", "stream")
		// the pieces a document comes in change nothing
		if !reflect.DeepEqual(whole, pieces) {
			t.Fatalf("Whole %q, in pieces of %d %q", whole, piece, pieces)
		}
		// of a valid document, a value given is the value a decoder reads
		var decoded map[string]any
		if json.Unmarshal([]byte(document), &decoded) != nil {
			return
		}
		for _, found := range whole {
			path, raw, _ := strings.Cut(found, "=")
			if strings.Contains(path, ".") {
				continue
			}
			var value any
			if err := json.Unmarshal([]byte(raw), &value); err != nil {
				t.Fatalf("%s is %q, which does not decode", path, raw)
			}
		}
	})
}

func BenchmarkScanARequestWithAnImage(b *testing.B) {
	image := base64.StdEncoding.EncodeToString(make([]byte, 5<<20))
	document := []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + image + `"}}]}],"stream":true}`)
	b.SetBytes(int64(len(document)))
	for b.Loop() {
		scanner := newJSONScanner(func(string, []byte) {}, "model", "stream")
		for begin := 0; begin < len(document); begin += 32 << 10 {
			scanner.Write(document[begin:min(begin+32<<10, len(document))])
		}
	}
}
