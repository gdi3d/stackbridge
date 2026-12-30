//go:build integration

package helper

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"stackbridge/internal/config"
	"stackbridge/internal/protocol"
)

func withRealEngines(t *testing.T, run func(*testing.T, App, config.Project)) {
	t.Helper()
	requireEngines := os.Getenv("STACKBRIDGE_REQUIRE_ENGINES") == "1"
	testCases := []struct {
		name, engine, providerBinary string
	}{
		{"docker/docker-compose", "docker", ""},
		{"podman/podman-compose", "podman", "podman-compose"},
		{"podman/docker-compose", "podman", "docker-compose"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Each case gets its own project name, state directory and transport.
			t.Parallel()
			unavailable := func(format string, args ...any) {
				t.Helper()
				if requireEngines {
					t.Fatalf(format, args...)
				}
				t.Skipf(format, args...)
			}
			path, err := exec.LookPath(tc.engine)
			if err != nil {
				unavailable("%s executable not installed", tc.engine)
			}
			preflight, cancel := context.WithTimeout(t.Context(), time.Minute)
			info := []string{"info"}
			if tc.engine == "podman" {
				info = append(info, "--format", "{{.Host.Security.Rootless}}")
			}
			out, err := exec.CommandContext(preflight, path, info...).Output()
			cancel()
			if err != nil {
				unavailable("%s engine unavailable: %v", tc.engine, err)
			}
			if tc.engine == "podman" && strings.TrimSpace(string(out)) != "true" {
				unavailable("lifecycle needs rootless Podman: %q", out)
			}
			prefix := []string{path, "compose"}
			if tc.providerBinary != "" {
				provider, err := exec.LookPath(tc.providerBinary)
				if err != nil {
					unavailable("%s provider not installed", tc.providerBinary)
				}
				prefix = []string{"/usr/bin/env", "PODMAN_COMPOSE_PROVIDER=" + provider, path, "compose"}
			}
			a, p := testApp(t)
			t.Cleanup(func() {
				if t.Failed() {
					log, err := os.ReadFile(filepath.Join(a.Config.Helper.State, "audit.log"))
					if err == nil {
						t.Logf("helper audit after failure:\n%s", log)
					}
				}
			})
			a.Config.Helper.Engine, a.Config.Helper.Compose = tc.engine, prefix
			a.Config.Helper.MaxQueue = 50
			a.Config.Helper.Timeout = 5 * time.Minute
			a, err = New(t.Context(), a.Config)
			if err != nil {
				t.Fatal(err)
			}
			wantProvider := tc.providerBinary
			if wantProvider == "" {
				wantProvider = "docker-compose"
			}
			if a.Engine.Provider != wantProvider {
				t.Fatalf("provider selection: got %s, want %s", a.Engine.Provider, wantProvider)
			}
			t.Logf("running on %s using %s", a.Config.Helper.Engine, a.Engine.Provider)
			p.Name = "ch-" + protocol.RandomID()[:8]
			run(t, a, p)
		})
	}
}

func TestRealEngineLifecycle(t *testing.T) {
	withRealEngines(t, func(t *testing.T, a App, p config.Project) {
		for _, name := range []string{"compose.yaml", "Dockerfile", ".env"} {
			data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "demo", name))
			if err != nil {
				t.Fatal(err)
			}
			testWrite(t, filepath.Join(p.Dir, name), string(data), 0600)
		}
		if err := a.AddProject(t.Context(), p.Dir, p.Name, nil, nil, io.Discard); err != nil {
			t.Fatal(err)
		}
		registration := a.Config.ProjectPath(p.Name)
		if err := os.Rename(registration+".draft", registration); err != nil {
			t.Fatal(err)
		}
		p, err := a.Config.Project(p.Name)
		if err != nil {
			t.Fatal(err)
		}
		p.AllowReset = true
		p.Jobs = map[string]config.Job{
			"hello": {Service: "app", Command: []string{"echo", "job complete"}},
			"inherited": {Service: "app", Command: []string{
				"cat", "/data/marker.txt", "/proc/self/mountinfo",
			}},
			"limits": {Service: "app", Command: []string{
				"cat", "/sys/fs/cgroup/cpu.max", "/sys/fs/cgroup/memory.max",
			}},
		}
		file, err := os.OpenFile(registration, os.O_WRONLY|os.O_TRUNC, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if err := toml.NewEncoder(file).Encode(p); err != nil {
			file.Close()
			t.Fatal(err)
		}
		file.Close()
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			var result protocol.Result
			a.reset(ctx, p, &result)
		})
		ctx, stop := context.WithCancel(t.Context())
		serviceError := make(chan error, 1)
		go func() { serviceError <- a.Serve(ctx) }()
		t.Cleanup(func() {
			stop()
			<-serviceError
		})
		var root, requests, results *protocol.Dir
		root, err = protocol.Open(a.Config.Helper.Shared)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); {
			requests, err = root.Child("requests", false)
			if err == nil {
				results, err = root.Child("results", false)
				if err == nil {
					break
				}
				requests.Close()
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err != nil {
			t.Fatal(err)
		}
		defer requests.Close()
		defer results.Close()
		callExpected := func(action, args, expected string) protocol.Result {
			t.Helper()
			request := protocol.Request{ID: protocol.RandomID(), Project: p.Name, Action: action, Args: json.RawMessage(args)}
			name := request.ID + ".json"
			if err := requests.Write(name, request); err != nil {
				t.Fatal(err)
			}
			for end := time.Now().Add(5 * time.Minute); time.Now().Before(end); {
				data, err := results.Read(name, 16<<20)
				if err == nil {
					var result protocol.Result
					if err := json.Unmarshal(data, &result); err != nil {
						t.Fatal(err)
					}
					if result.Status != "pending" {
						if result.Status != expected {
							t.Fatalf("%s: %+v", action, result)
						}
						return result
					}
				}
				time.Sleep(50 * time.Millisecond)
			}
			t.Fatalf("timed out waiting for %s", action)
			return protocol.Result{}
		}
		call := func(action, args string) protocol.Result {
			t.Helper()
			return callExpected(action, args, "ok")
		}
		commit := strings.Repeat("a", 40)
		call("check", `{}`)
		call("up", fmt.Sprintf(`{"commit":%q,"build":true}`, commit))
		status, ok := call("status", `{}`).Data.([]any)
		if !ok || len(status) != 2 {
			t.Fatalf("expected two containers, got %+v", status)
		}
		for _, row := range status {
			service, ok := row.(map[string]any)
			if !ok || service["state"] != "running" {
				t.Fatalf("container not running: %+v", row)
			}
			if service["service"] == "app" {
				ports, _ := service["published_ports"].(map[string]any)
				bindings, _ := ports["8080/tcp"].([]any)
				if len(bindings) == 0 {
					t.Fatalf("app's loopback port was not published: %+v", service)
				}
			}
		}
		call("health", `{}`)
		call("stats", `{}`)
		call("logs", `{"service":"app","lines":50}`)
		if result := call("job", `{"name":"hello"}`); !strings.Contains(result.Output, "job complete") {
			t.Fatal("job output missing")
		}
		inherited := call("job", `{"name":"inherited"}`).Output
		if !strings.HasPrefix(inherited, "inherited-marker\n") {
			t.Fatalf("inherited mount did not expose data written by the source: %q", inherited)
		}
		readOnly := false
		for line := range strings.SplitSeq(inherited, "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 6 && fields[4] == "/data" {
				readOnly = slices.Contains(strings.Split(fields[5], ","), "ro")
				break
			}
		}
		if !readOnly {
			t.Fatal("inherited named volume was not mounted read-only")
		}
		t.Log("verified inherited data and read-only mount from volumes_from")
		if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err == nil {
			fields := strings.Fields(call("job", `{"name":"limits"}`).Output)
			if len(fields) != 3 || fields[0] == "max" || fields[0] != fields[1] || fields[2] != "134217728" {
				t.Fatalf("expected one CPU and 128 MiB enforced by the kernel, got %v", fields)
			}
			t.Logf("kernel limits: cpu.max=%s %s, memory.max=%s", fields[0], fields[1], fields[2])
		}
		call("restart", `{"service":"app"}`)
		call("rebuild", fmt.Sprintf(`{"service":"app","commit":%q}`, commit))
		call("down", `{}`)
		if volumes, err := a.Engine.Labelled(t.Context(), p, "volume"); err != nil || len(volumes) != 1 || volumes[0] != p.Name+"_data" {
			t.Fatalf("down should preserve the declared project volume: %v (%v)", volumes, err)
		}
		call("reset-data", fmt.Sprintf(`{"confirm":"reset-data:%s"}`, p.Name))
		if volumes, err := a.Engine.Labelled(t.Context(), p, "volume"); err != nil || len(volumes) != 0 {
			t.Fatalf("reset-data should remove the declared project volume: %v (%v)", volumes, err)
		}
		if status, ok := call("status", `{}`).Data.([]any); !ok || len(status) != 0 {
			t.Fatalf("expected teardown to remove both containers, got %+v", status)
		}
		composePath := filepath.Join(p.Dir, "compose.yaml")
		original, err := os.ReadFile(composePath)
		if err != nil {
			t.Fatal(err)
		}
		foreign := strings.Replace(string(original), "store:ro", "container:outside-project:ro", 1)
		testWrite(t, composePath, foreign, 0600)
		result := callExpected("check", `{}`, "refused")
		if !slices.ContainsFunc(result.Refusals, func(r protocol.Refusal) bool {
			return r.Service == "app" && r.Rule == "volumes_from"
		}) {
			t.Fatalf("expected volumes_from to refuse the foreign container reference: %+v", result.Refusals)
		}
		t.Log("verified foreign container references are refused")
	})
}

func TestRealEngineBuildsDisabled(t *testing.T) {
	withRealEngines(t, func(t *testing.T, a App, p config.Project) {
		p.Services = []string{"explicit", "implicit"}
		p.Images = []string{"build:local"}
		const baseImage = "docker.io/library/alpine:3.22"
		implicitImage := p.Name + "-implicit"
		if a.Engine.Provider == "podman-compose" {
			implicitImage = p.Name + "_implicit"
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		defer cancel()
		if _, err := a.Engine.Engine(ctx, p, "image", "inspect", baseImage); err != nil {
			if output, err := a.Engine.Engine(ctx, p, "pull", baseImage); err != nil {
				t.Fatalf("seed local image: %v: %s", err, output.Text)
			}
		}
		if output, err := a.Engine.Engine(ctx, p, "image", "tag", baseImage, implicitImage); err != nil {
			t.Fatalf("seed default project image: %v: %s", err, output.Text)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			if output, err := a.down(ctx, p); err != nil {
				t.Errorf("cleanup project: %v: %s", err, output.Text)
			}
			if output, err := a.Engine.Engine(ctx, p, "image", "rm", "--no-prune", implicitImage); err != nil {
				t.Errorf("remove test image tag: %v: %s", err, output.Text)
			}
		})
		testWrite(t, filepath.Join(p.Dir, "Dockerfile"), "FROM scratch\nRUN [\"/must-not-build\"]\n", 0600)
		testWrite(t, filepath.Join(p.Dir, "compose.yaml"), `services:
  explicit:
    image: docker.io/library/alpine:3.22
    build: .
    pull_policy: build
    command: ["sleep", "600"]
    stop_grace_period: 1s
  implicit:
    build: .
    pull_policy: build
    command: ["sleep", "600"]
    stop_grace_period: 1s
`, 0600)
		seedComposeBaseline(t, a, &p)
		commit := strings.Repeat("a", 40)
		result := protocol.Result{Status: "ok"}
		a.Action(ctx, p, protocol.Request{Action: "up", Args: json.RawMessage(fmt.Sprintf(`{"commit":%q,"build":false}`, commit))}, &result)
		if result.Status != "ok" {
			t.Fatalf("up using pre-existing images failed: %+v", result)
		}
		containers, err := a.Engine.Containers(ctx, p)
		if err != nil || len(containers) != 2 || !containers[0].Running() || !containers[1].Running() || containers[0].ImageID == "" ||
			containers[0].ImageID != containers[1].ImageID {
			t.Fatalf("expected both services to be running with the same cached image: %+v (%v)", containers, err)
		}
		t.Log("verified up reused both the explicit image and the provider's default local image without a build")
	})
}
