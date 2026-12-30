package helper

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"stackbridge/internal/config"
	"stackbridge/internal/protocol"
)

func TestAddProjectWritesDisabledJobSuggestions(t *testing.T) {
	a, p := testApp(t)
	provider := filepath.Join(t.TempDir(), "compose")
	testWrite(t, provider, "#!/bin/sh\ncat compose.yaml\n", 0700)
	a.Engine.Settings.Compose = []string{provider}
	testWrite(t, filepath.Join(p.Dir, "compose.yaml"), fmt.Sprintf(`{"name":"new-project","services":{"app":{"build":{"context":%q}}}}`, p.Dir), 0600)
	testWrite(t, filepath.Join(p.Dir, "alembic.ini"), "", 0600)
	testWrite(t, filepath.Join(p.Dir, "Dockerfile"), "FROM scratch\n", 0600)
	if err := a.AddProject(t.Context(), p.Dir, "new-project", nil, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	var project config.Project
	if err := config.Decode(a.Config.ProjectPath("new-project")+".draft", &project); err != nil {
		t.Fatal(err)
	}
	job, ok := project.Jobs["migrate-alembic-app"]
	if !ok || job.IsEnabled() || job.Service != "app" || strings.Join(job.Command, " ") != "alembic upgrade head" {
		t.Fatalf("unexpected generated job: %+v", job)
	}
}

func TestJobEnableApprovalChangesOnlyFlag(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprintf("changed=%t", changed), func(t *testing.T) {
			a, p := testApp(t)
			path := a.Config.ProjectPath(p.Name)
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			original = append(original, []byte(`
# Keep this comment.
[jobs.other]
enabled = false
service = "app"
command = ["alembic", "current"]

[jobs.migrate]
enabled = false # deliberately disabled
service = "app"
command = ["alembic", "upgrade", "head"]
[jobs.migrate.env]
TOKEN = "sensitive-value"
`)...)
			testWrite(t, path, string(original), 0600)
			project, err := a.Config.Project(p.Name)
			if err != nil {
				t.Fatal(err)
			}
			if project.Jobs["migrate"].IsEnabled() || !(config.Job{}).IsEnabled() {
				t.Fatal("enabled flag defaults are wrong")
			}
			request := protocol.Request{ID: "job-review-test", Project: p.Name, Action: "job", Args: json.RawMessage(`{"name":"migrate"}`)}
			result := newResult(request)
			result.Status = "ok"
			a.Action(t.Context(), project, request, &result)
			if data, err := json.Marshal(result); err != nil || result.Status != "needs_approval" || bytes.Contains(data, []byte("sensitive-value")) {
				t.Fatalf("unexpected disabled job response: %s (%v)", data, err)
			}

			proposals, err := a.proposals()
			if err != nil || len(proposals) != 1 {
				t.Fatalf("expected one proposal: %v (%v)", proposals, err)
			}
			var display bytes.Buffer
			if err := a.promptJobEnable(bufio.NewScanner(strings.NewReader("a\n")), &display, proposals[0]); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(display.String(), `["alembic", "upgrade", "head"]`) ||
				strings.Contains(display.String(), "sensitive-value") {
				t.Fatalf("unexpected review display: %s", &display)
			}
			want := bytes.Replace(original, []byte("enabled = false # deliberately disabled"), []byte("enabled = true # deliberately disabled"), 1)
			if changed {
				want = bytes.Replace(original, []byte(`"head"`), []byte(`"other-revision"`), 1)
				testWrite(t, path, string(want), 0600)
			}
			root, err := protocol.Open(a.Config.Helper.Shared)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			results, err := root.Child("results", true)
			if err != nil {
				t.Fatal(err)
			}
			defer results.Close()
			if err := a.processDecisions(t.Context(), results); err != nil {
				t.Fatal(err)
			}
			current, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(current, want) {
				t.Fatalf("unexpected TOML update: %s (%v)", current, err)
			}
			data, err := results.Read(request.ID+".json", 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			var decision protocol.Result
			if err := json.Unmarshal(data, &decision); err != nil {
				t.Fatal(err)
			}
			if changed {
				if decision.Status != "refused" || decision.Refusals[0].Rule != "job-review-stale" {
					t.Fatalf("unexpected stale result: %+v", decision)
				}
			} else if decision.Status != "ok" || !strings.Contains(decision.Output, "Retry") {
				t.Fatalf("unexpected approval result: %+v", decision)
			}
			audit, err := os.ReadFile(filepath.Join(a.Config.Helper.State, "audit.log"))
			if err != nil || bytes.Contains(audit, []byte(`"event":"job-enabled"`)) == changed ||
				bytes.Contains(audit, []byte(`"event":"command-start"`)) {
				t.Fatalf("unexpected audit: %s (%v)", audit, err)
			}
		})
	}
}
