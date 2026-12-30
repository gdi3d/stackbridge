package helper

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"stackbridge/internal/protocol"
)

func TestAddProjectRendersAndSavesSelectedComposeStack(t *testing.T) {
	a, project := testApp(t)
	if err := os.Remove(filepath.Join(project.Dir, "compose.yaml")); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"docker-compose.dev.yml", "docker-compose.prod.yml", "docker-compose.test.yml"} {
		testWrite(t, filepath.Join(project.Dir, file), "services: {}", 0600)
	}
	provider := filepath.Join(t.TempDir(), "compose")
	testWrite(t, provider, `#!/bin/sh
case " $* " in
  *" -f $PWD/docker-compose.test.yml -f $PWD/docker-compose.dev.yml "*) ;;
  *) exit 99 ;;
esac
printf '%s\n' '{"name":"selected","services":{"app":{"image":"alpine:3.22"}}}'
`, 0700)
	a.Engine.Settings.Compose = []string{provider}

	var output bytes.Buffer
	if err := a.AddProject(t.Context(), project.Dir, "selected", nil, strings.NewReader("3,1\na\n"), &output); err != nil {
		t.Fatalf("%v\n%s", err, &output)
	}
	registered, err := a.Config.Project("selected")
	want := []string{"docker-compose.test.yml", "docker-compose.dev.yml"}
	if err != nil || !slices.Equal(registered.Files, want) {
		t.Fatalf("registered files: %v (%v)\n%s", registered.Files, err, &output)
	}
	if !strings.Contains(output.String(), "separated by commas") {
		t.Fatalf("missing selection instructions:\n%s", &output)
	}
}

func TestRequestComposeSelection(t *testing.T) {
	a, project := testApp(t)
	testWrite(t, a.Config.ProjectPath(project.Name), fmt.Sprintf(
		"dir = %q\ncompose_files = ['compose.yaml', 'override.yaml']\nservices = ['app']\nimages = ['alpine:3*']\n", project.Dir), 0600)
	testWrite(t, filepath.Join(project.Dir, "override.yaml"), "services: {}", 0600)
	provider := filepath.Join(t.TempDir(), "compose")
	testWrite(t, provider, `#!/bin/sh
case " $* " in
  *" -f $PWD/override.yaml -f $PWD/compose.yaml config "*)
    printf 'reverse\n' >> renders;;
  *" -f $PWD/compose.yaml -f $PWD/override.yaml config "*)
    printf 'registered\n' >> renders;;
  *" -f $PWD/compose.yaml config "*)
    printf 'single\n' >> renders;;
  *) exit 99;;
esac
exec /bin/cat compose.yaml
`, 0700)
	a.Engine.Settings.Compose = []string{provider}

	request := func(action, args string) (protocol.Result, Proposal) {
		t.Helper()
		p, err := a.Config.Project(project.Name)
		if err != nil {
			t.Fatal(err)
		}
		req := protocol.Request{ID: protocol.RandomID(), Action: action, Project: p.Name, Args: json.RawMessage(args)}
		result := newResult(req)
		result.Status = "ok"
		a.Action(t.Context(), p, req, &result)
		if result.Status != "needs_approval" {
			return result, Proposal{}
		}
		proposal, err := a.pendingReview(result.Proposal.(map[string]any)["id"].(string))
		if err != nil {
			t.Fatal(err)
		}
		return result, proposal
	}
	for _, action := range []string{"check", "up", "start", "rebuild"} {
		args := `{}`
		if action == "start" || action == "rebuild" {
			args = `{"service":"app"}`
		}
		result, _ := request(action, args)
		if result.Status != "refused" || result.Refusals[0].Rule != "compose-files" || result.Data == nil {
			t.Fatalf("%s without a selection: %+v", action, result)
		}
	}
	for _, files := range []string{`[]`, `["compose.yaml","compose.yaml"]`, `["unregistered.yaml"]`} {
		result, _ := request("check", `{"compose_files":`+files+`}`)
		if result.Status != "refused" || result.Refusals[0].Rule != "compose-files" {
			t.Fatalf("invalid selection %s: %+v", files, result)
		}
	}
	if _, err := os.Stat(filepath.Join(project.Dir, "renders")); !os.IsNotExist(err) {
		t.Fatalf("invalid selections should not render: %v", err)
	}

	selections := []string{
		`{"compose_files":["compose.yaml"]}`,
		`{"compose_files":["override.yaml","compose.yaml"]}`,
		`{"compose_files":["compose.yaml","override.yaml"]}`,
	}
	for _, args := range selections {
		result, proposal := request("check", args)
		if result.Status != "needs_approval" {
			t.Fatalf("selection %s should be reviewed independently: %+v", args, result)
		}
		p, err := a.Config.Project(project.Name)
		if err != nil {
			t.Fatal(err)
		}
		result = newResult(proposal.Request)
		result.Status = "ok"
		a.applyComposeApproval(t.Context(), p, proposal, &result)
		if result.Status != "ok" {
			t.Fatalf("approval should resume selection %s: %+v", args, result)
		}
	}
	for _, args := range selections {
		if result, _ := request("check", args); result.Status != "ok" {
			t.Fatalf("approval should persist for %s: %+v", args, result)
		}
	}
	want := "single\nsingle\nsingle\nreverse\nreverse\nreverse\nregistered\nregistered\nregistered\nsingle\nreverse\nregistered\n"
	renders, err := os.ReadFile(filepath.Join(project.Dir, "renders"))
	if err != nil || string(renders) != want {
		t.Fatalf("unexpected render order: %q (%v)", renders, err)
	}
}

func TestNoninteractiveComposeSelection(t *testing.T) {
	root := t.TempDir()
	for _, file := range []string{"docker-compose.dev.yml", "docker-compose.prod.yml", "nested/test.yml"} {
		testWrite(t, filepath.Join(root, file), "services: {}", 0600)
	}
	selectFiles := func(files []string) ([]string, error) {
		selected, _, err := selectComposeFiles(t.Context(), root, files, nil, io.Discard)
		return selected, err
	}
	if _, err := selectFiles(nil); err == nil || !strings.Contains(err.Error(), "multiple Compose files") {
		t.Fatalf("ambiguous selection: %v", err)
	}
	for _, files := range [][]string{
		{"docker-compose.dev.yml", "nested/test.yml"},
		{"docker-compose.prod.yml"},
	} {
		if selected, err := selectFiles(files); err != nil || !slices.Equal(selected, files) {
			t.Fatalf("explicit selection: %v (%v)", selected, err)
		}
	}
	if _, err := selectFiles([]string{"../outside.yml"}); err == nil {
		t.Fatal("accepted a path outside the checkout")
	}
	if err := os.Symlink("docker-compose.dev.yml", filepath.Join(root, "linked.yml")); err != nil {
		t.Fatal(err)
	}
	if _, err := selectFiles([]string{"linked.yml"}); err == nil {
		t.Fatal("accepted a Compose file symlink")
	}
	defaults := []string{"compose.yaml", "compose.override.yaml"}
	for _, file := range defaults {
		testWrite(t, filepath.Join(root, file), "services: {}", 0600)
	}
	if selected, err := selectFiles(nil); err != nil || !slices.Equal(selected, defaults) {
		t.Fatalf("default selection: %v (%v)", selected, err)
	}
}
