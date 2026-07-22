package logging

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestNewWritesStructuredJSONAndFiltersLevels(t *testing.T) {
	var output bytes.Buffer
	logger, err := New(&output, "info")
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	logger.Debug("hidden")
	logger.Info("started", "service", "aster-gateway")

	var record map[string]any
	if err := json.Unmarshal(output.Bytes(), &record); err != nil {
		t.Fatalf("decode log: %v", err)
	}
	if record["level"] != "INFO" || record["msg"] != "started" || record["service"] != "aster-gateway" {
		t.Fatalf("unexpected log record: %#v", record)
	}
}

func TestNewRejectsUnknownLevel(t *testing.T) {
	if _, err := New(&bytes.Buffer{}, "trace"); err == nil {
		t.Fatal("New() error = nil, want error")
	}
}
