package integrationtests

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestJobEvent(t *testing.T) {
	outputPath := filepath.Join(t.TempDir(), "job_output.txt")
	p := startProcessor(t, "job_event.yaml", "JOB_OUTPUT_FILE="+outputPath)

	// the job trigger runs the function once, then stops the processor with the
	// function's outcome as exit status
	select {
	case err := <-p.done:
		if err != nil {
			t.Fatalf("Processor exited with an error after a successful job: %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatalf("Job did not complete within timeout")
	}

	output, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("Failed to read job output file: %v", err)
	}
	actual := strings.TrimSpace(string(output))
	expected := `{"body": {"text": "Test text. Job is done."}}`
	if actual != expected {
		t.Fatalf("Response mismatch.\nExpected: %v\nActual: %v", expected, actual)
	}
}
