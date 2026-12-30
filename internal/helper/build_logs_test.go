package helper

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"stackbridge/internal/check"
	"stackbridge/internal/protocol"
)

func TestBuildLogsReadableWhileCaptureIsOpen(t *testing.T) {
	a, project := testApp(t)
	root, err := protocol.Open(a.Config.Helper.Shared)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	a.Transport = root
	requests, err := root.Child(protocol.BuildLogQueue, true)
	if err != nil {
		t.Fatal(err)
	}
	defer requests.Close()
	results, err := root.Child("results", true)
	if err != nil {
		t.Fatal(err)
	}
	defer results.Close()
	launch := protocol.Request{ID: protocol.RandomID(), Project: project.Name}
	model := check.Model{"services": check.Model{"app": check.Model{"environment": check.Model{"API_TOKEN": "fixture-value"}}}}
	capture, err := a.startBuildLog(project, launch, strings.Repeat("a", 40), model)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := capture.finish(1); err != nil {
			t.Error(err)
		}
	}()
	_, _ = capture.Write([]byte("build output \x1b[31mfixture-"))
	_, _ = capture.Write([]byte("value\x1b[0m\nERROR password=another-secret\n"))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.serveBuildLogs(ctx, requests)
	}()
	defer func() { cancel(); <-done }()
	request := protocol.Request{ID: protocol.RandomID(), Project: project.Name, Action: "build-logs", Args: json.RawMessage(`{"lines":10}`)}
	if err := requests.Write(request.ID+".json", request); err != nil {
		t.Fatal(err)
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		data, err := results.Read(request.ID+".json", 1<<20)
		if err == nil {
			var result protocol.Result
			if err := json.Unmarshal(data, &result); err != nil {
				t.Fatal(err)
			}
			if result.Status != "pending" {
				if result.Status != "ok" || !strings.Contains(result.Output, "ERROR password=[redacted]") ||
					strings.Contains(result.Output, "fixture-value") || strings.Contains(result.Output, "another-secret") {
					t.Fatalf("unexpected live capture: %+v", result)
				}
				return
			}
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal("build log request did not finish while capture was still open")
		case <-ticker.C:
		}
	}
}
