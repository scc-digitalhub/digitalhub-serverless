package integrationtests

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestGetRequest(t *testing.T) {
	p := startProcessor(t, "get.yaml")
	p.waitReady(t)

	resp, err := http.Get(p.URL)
	if err != nil {
		t.Fatalf("Failed to send request: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("Failed to read response body: %v", err)
	}

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Unexpected status code: %d", resp.StatusCode)
	}
	if actual, expected := string(body), "Hello, world!"; actual != expected {
		t.Fatalf("Response mismatch.\nExpected: %v\nActual: %v", expected, actual)
	}
}

func TestPostTextRequest(t *testing.T) {
	p := startProcessor(t, "post_text.yaml")
	p.waitReady(t)

	for _, tc := range []struct{ name, expected string }{
		{"world", "Hello, world!"},
		{"John", "Hello, John!"},
	} {
		// no content type: the function reads the raw body
		status, body := p.post(t, "", strings.NewReader(tc.name))
		if status != http.StatusOK {
			t.Fatalf("Unexpected status code: %d", status)
		}
		if body != tc.expected {
			t.Fatalf("Response mismatch.\nExpected: %v\nActual: %v", tc.expected, body)
		}
	}
}

func TestPostJSONRequest(t *testing.T) {
	p := startProcessor(t, "post_json.yaml")
	p.waitReady(t)

	jsonData, err := json.Marshal(map[string]any{"id": 0, "country": "Italy"})
	if err != nil {
		t.Fatalf("Failed to marshal JSON: %v", err)
	}
	// no content type: the function decodes the raw body itself
	status, body := p.post(t, "", bytes.NewBuffer(jsonData))
	if status != http.StatusOK {
		t.Fatalf("Unexpected status code: %d", status)
	}

	var expected, actual map[string]any
	if err := json.Unmarshal([]byte(`{"body":{"id": 0, "country":"Italy"}}`), &expected); err != nil {
		t.Fatalf("Failed to unmarshal expected JSON: %v", err)
	}
	if err := json.Unmarshal([]byte(body), &actual); err != nil {
		t.Fatalf("Failed to unmarshal actual JSON: %v\nResponse: %s", err, body)
	}
	if !reflect.DeepEqual(expected, actual) {
		t.Fatalf("Response mismatch.\nExpected: %v\nActual: %v", expected, actual)
	}
}
