package main

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

func TestNewLogger(t *testing.T) {
	var buf bytes.Buffer
	logger := newLogger(zap.WriteTo(&buf))

	if !logger.Enabled() {
		t.Fatal("expected logger to be enabled")
	}

	logger.Info("test message", "key", "value")

	var entry map[string]interface{}
	if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
		t.Fatalf("expected JSON log output, got error: %v\nraw output: %s", err, buf.String())
	}

	ts, ok := entry["ts"].(string)
	if !ok {
		t.Fatalf("expected string 'ts' field, got: %v", entry["ts"])
	}
	if _, err := time.Parse(time.RFC3339, ts); err != nil {
		t.Errorf("expected RFC3339 timestamp, got %q: %v", ts, err)
	}

	if msg, _ := entry["msg"].(string); msg != "test message" {
		t.Errorf("expected msg 'test message', got %q", msg)
	}

	if v, _ := entry["key"].(string); v != "value" {
		t.Errorf("expected key 'value', got %q", v)
	}
}

func TestNewRootCommand(t *testing.T) {
	cmd := newRootCommand()
	names := make([]string, 0, len(cmd.Commands()))
	for _, sub := range cmd.Commands() {
		names = append(names, sub.Name())
	}
	for _, want := range []string{"create", "destroy", "version", "from-hub"} {
		found := false
		for _, n := range names {
			if n == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected root command to register %q, got %v", want, names)
		}
	}
}
