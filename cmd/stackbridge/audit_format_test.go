package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"stackbridge/internal/state"
)

func TestAuditHidesInternalCommandsUnlessRequested(t *testing.T) {
	dir := t.TempDir()
	log := state.Audit(dir)
	if err := log.Log("request", "cudator-core", map[string]any{"action": "up", "args": map[string]any{"build": true}}); err != nil {
		t.Fatal(err)
	}
	if err := log.Log("command-start", "cudator-core", map[string]any{"argv": []string{"podman", "--url=unix:///private/api.sock", "ps"}}); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		raw, verbose bool
		wantSocket   bool
	}{
		{},
		{verbose: true, wantSocket: true},
		{raw: true, wantSocket: true},
	} {
		var output bytes.Buffer
		if err := audit(t.Context(), dir, "cudator-core", 2, false, tt.raw, tt.verbose, &output); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(output.String(), "/private/api.sock"); got != tt.wantSocket {
			t.Fatalf("unexpected visibility for socket in audit output: %s", &output)
		}
		switch {
		case tt.raw:
			for line := range strings.SplitSeq(strings.TrimSpace(output.String()), "\n") {
				if !json.Valid([]byte(line)) {
					t.Fatalf("machine output isn't valid JSON: %q", line)
				}
			}
		case tt.verbose:
			if !strings.Contains(output.String(), "up  build=true") {
				t.Fatalf("verbose arguments missing: %s", &output)
			}
		default:
			if !strings.Contains(output.String(), "→ cudator-core · up\n") || !strings.Contains(output.String(), "Build: true") {
				t.Fatalf("human request heading or arguments missing: %s", &output)
			}
		}
	}
}

func TestAuditGroupsInterleavedRequestsAndReportsRefusalOnce(t *testing.T) {
	dir := t.TempDir()
	log := state.Audit(dir)
	for _, entry := range []struct {
		name   string
		fields map[string]any
	}{
		{"request", map[string]any{"id": "request-check", "action": "check"}},
		{"request", map[string]any{"id": "request-logs", "action": "build-logs", "args": map[string]any{"lines": 10}}},
		{"progress", map[string]any{"id": "request-check", "action": "check", "step": "Configuration validated"}},
		{"refusal", map[string]any{"id": "request-logs", "refusals": []map[string]string{{"rule": "no-build-log"}}}},
		{"result", map[string]any{"id": "request-logs", "action": "build-logs", "status": "refused", "duration_ms": 30}},
		{"result", map[string]any{"id": "request-check", "action": "check", "status": "ok", "duration_ms": 69, "summary": "7 services validated"}},
	} {
		if err := log.Log(entry.name, "cudator-core", entry.fields); err != nil {
			t.Fatal(err)
		}
	}
	var output bytes.Buffer
	if err := audit(t.Context(), dir, "cudator-core", 2, false, false, false, &output); err != nil {
		t.Fatal(err)
	}
	if strings.Count(output.String(), "Refused") != 1 {
		t.Fatalf("a refusal should be reported once:\n%s", &output)
	}
	blocks := strings.Split(strings.TrimSpace(output.String()), "\n\n")
	if len(blocks) != 2 || !strings.Contains(blocks[0], "· check") || !strings.Contains(blocks[0], "↻ Configuration validated") ||
		!strings.Contains(blocks[0], "✓ OK · 69ms — 7 services validated") ||
		!strings.Contains(blocks[1], "build-logs") || !strings.Contains(blocks[1], "Lines: 10") ||
		!strings.Contains(blocks[1], "✗ Refused · 30ms — No build logs captured yet") {
		t.Fatalf("unexpected grouped audit:\n%s", &output)
	}
	output.Reset()
	if err := audit(t.Context(), dir, "cudator-core", 1, false, false, false, &output); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "build-logs") || !strings.Contains(output.String(), "7 services validated") {
		t.Fatalf("--tail should count whole requests:\n%s", &output)
	}
}
