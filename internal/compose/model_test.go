package compose

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"stackbridge/internal/check"
	"stackbridge/internal/config"
	"stackbridge/internal/state"
)

func TestProviderRenderAndReplay(t *testing.T) {
	for _, provider := range []struct {
		name, variable string
	}{
		{"docker-compose", "STACKBRIDGE_TEST_DOCKER_COMPOSE"},
		{"podman-compose", "STACKBRIDGE_TEST_PODMAN_COMPOSE"},
	} {
		t.Run(provider.name, func(t *testing.T) {
			path := os.Getenv(provider.variable)
			if path == "" {
				t.Skip("set " + provider.variable + " to an absolute provider executable")
			}
			root, private := t.TempDir(), t.TempDir()
			files := map[string]string{
				".env":           "COMPOSE_FILE=alternate.yaml\nCOMPOSE_PROJECT_NAME=wrong\nCOMPOSE_PROFILES=hidden\nNOTE=hello\n",
				"alternate.yaml": "services: {alternate: {image: alpine:3.22}}\n",
				"app.env":        "APP_HELLO=from-service-env\n",
				"compose.yaml": `services:
  app:
    image: alpine:3.22
    environment:
      NOTE: "${NOTE:-no}"
    env_file: [app.env]
    command: [echo, "$$HOME"]
    volumes: [".:/src:ro"]
    ports: ["127.0.0.1:8080:80"]
  hidden:
    image: alpine:3.22
    profiles: [hidden]
`,
			}
			for name, content := range files {
				if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			settings := config.Settings{State: private, Compose: []string{path}, MaxOutput: 1 << 20}
			runner, err := (Runner{Settings: settings, Audit: state.Audit(private)}).Detect(context.Background())
			if err != nil || runner.Provider != provider.name {
				t.Fatalf("provider: %s (%v)", runner.Provider, err)
			}
			p := config.Project{Name: "verified", Dir: root, Files: []string{"compose.yaml"}, Services: []string{"app"},
				Images: []string{"alpine:3*"}, Limits: config.Limits{CPUs: 1, Memory: "128m"}, Ports: "localhost-only"}
			model, _, err := runner.Render(context.Background(), p, nil)
			if err != nil {
				t.Fatal(err)
			}
			service := check.Object(check.Object(model["services"])["app"])
			if len(check.Object(model["services"])) != 1 || check.Text(model["name"]) != p.Name ||
				check.Object(service["environment"])["NOTE"] != "hello" {
				t.Fatalf("wrong project, services or env: %#v", model)
			}
			if refused := check.Validate(p, model, nil); len(refused) != 0 {
				t.Fatalf("initial check: %+v", refused)
			}
			checked, err := runner.Freeze(p, model)
			if err != nil {
				t.Fatal(err)
			}
			args := []string{"config"}
			if runner.Provider == "docker-compose" {
				args = append(args, "--format", "json")
			}
			out, err := runner.Replay(context.Background(), p, checked, nil, args)
			if err != nil {
				t.Fatalf("replay: %v\n%s", err, out.Text)
			}
			replay, err := ParseModel([]byte(out.Stdout))
			if err != nil {
				t.Fatal(err)
			}
			if runner.Provider == "docker-compose" {
				replay = dollars(replay, "$$", "$", false).(check.Model)
			}
			replayed := check.Object(check.Object(replay["services"])["app"])
			if note := check.Text(check.Object(replayed["environment"])["NOTE"]); note != "hello" {
				t.Fatal("unexpected replay environment", note)
			}
			if note := check.Text(check.Object(replayed["environment"])["APP_HELLO"]); note != "from-service-env" {
				t.Fatal("service env_file was not inlined", note)
			}
			before, after := check.Strings(service["command"]), check.Strings(replayed["command"])
			if strings.Join(before, " ") != strings.Join(after, " ") {
				t.Fatalf("replay changed command: %q → %q", before, after)
			}
			t.Log("provider rendered hostile .env safely and accepted the checked file")
		})
	}
}
