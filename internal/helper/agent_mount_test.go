package helper

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
	"stackbridge/internal/check"
)

func TestConfigureAgentMountEditsOnlySelectedService(t *testing.T) {
	a, project := testApp(t)
	filename := filepath.Join(t.TempDir(), "llms.compose.yaml")
	const original = `# Agent infrastructure
services:
  app:
    image: alpine:3.22
  agents-clis:
    image: agent-image
    environment:
      - EXISTING=value
    volumes:
      - ${CODE}:/workspace
`
	testWrite(t, filename, original, 0644)
	if err := os.Chmod(filename, 0644); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := a.ConfigureAgentMount(t.Context(), filename, strings.NewReader("unknown\n1\ns\n"), &output); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"1. agents-clis", "2. app", "Save changes", "Recreate the agents-clis service"} {
		if !strings.Contains(output.String(), expected) {
			t.Fatalf("missing %q in output:\n%s", expected, &output)
		}
	}
	data, err := os.ReadFile(filename)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("# Agent infrastructure")) {
		t.Fatalf("existing comment lost: %s", data)
	}
	var old, updated check.Model
	if err := yaml.Unmarshal([]byte(original), &old); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, &updated); err != nil {
		t.Fatal(err)
	}
	oldServices, services := check.Object(old["services"]), check.Object(updated["services"])
	if !reflect.DeepEqual(oldServices["app"], services["app"]) {
		t.Fatalf("another service changed: %s", data)
	}
	service := check.Object(services["agents-clis"])
	volumes := check.List(service["volumes"])
	if len(volumes) != 2 || volumes[0] != "${CODE}:/workspace" {
		t.Fatalf("existing volumes were not preserved: %s", data)
	}
	mount := check.Object(volumes[1])
	if mount["source"] != a.Config.Helper.Shared || mount["target"] != agentTransportPath ||
		mount["type"] != "bind" || mount["read_only"] != false {
		t.Fatalf("unexpected mount: %s", data)
	}
	if !reflect.DeepEqual(service["environment"], []any{"EXISTING=value", "STACKBRIDGE_EXCHANGE_INBOX=" + agentTransportPath}) {
		t.Fatalf("unexpected environment: %s", data)
	}
	if info, err := os.Stat(filename); err != nil || info.Mode().Perm() != 0644 {
		t.Fatalf("file mode was not preserved: %v (%v)", info, err)
	}
	output.Reset()
	if err := a.ConfigureAgentMount(t.Context(), filename, strings.NewReader("agents-clis\n"), &output); err != nil ||
		!strings.Contains(output.String(), "already has the StackBridge mount") {
		t.Fatalf("idempotent setup failed: %s (%v)", &output, err)
	}
	if current, err := os.ReadFile(filename); err != nil || !bytes.Equal(current, data) {
		t.Fatalf("repeated setup rewrote the file: %s (%v)", current, err)
	}
	if err := a.ConfigureAgentMount(t.Context(), filepath.Join(project.Dir, "compose.yaml"), strings.NewReader("1\ns\n"), &output); err == nil ||
		!strings.Contains(err.Error(), "registered project example") {
		t.Fatalf("managed app Compose file not protected: %v", err)
	}
}

func TestConfigureAgentMountCancelKeepsTheFile(t *testing.T) {
	a, _ := testApp(t)
	filename := filepath.Join(t.TempDir(), "compose.yml")
	const original = "services:\n  agent:\n    image: alpine:3.22\n"
	testWrite(t, filename, original, 0600)
	if err := a.ConfigureAgentMount(t.Context(), filename, strings.NewReader("1\n\n"), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filename); err != nil || string(data) != original {
		t.Fatalf("canceled setup changed the file: %s (%v)", data, err)
	}
}

func TestAgentMountConflicts(t *testing.T) {
	for _, service := range []check.Model{
		{"volumes": []any{"data:/run/stackbridge:ro"}},
		{"volumes": []any{check.Model{"target": "/run/stackbridge"}}},
		{"tmpfs": []any{"/run/stackbridge:mode=755"}},
		{"environment": check.Model{"STACKBRIDGE_EXCHANGE_INBOX": "/elsewhere"}},
		{"environment": []any{"STACKBRIDGE_EXCHANGE_INBOX"}},
	} {
		if _, _, err := agentMountStatus(service, "/shared"); err == nil {
			t.Errorf("conflicting setup accepted: %#v", service)
		}
	}
}
