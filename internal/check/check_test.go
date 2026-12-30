package check

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"stackbridge/internal/config"
)

func TestRefusals(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	for _, file := range []string{"Dockerfile", "safe"} {
		if err := os.WriteFile(filepath.Join(root, file), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		"inside-link": filepath.Join(root, "safe"), "outside-link": outside, "outside-dir": outside,
	} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "file"), []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(root, "fixture.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	p := config.Project{Name: "example", Dir: root, Ports: "localhost-only", Services: []string{"app"},
		Images: []string{"alpine:3*", "build:local", "registry.example/img:*@sha256:*"},
		Limits: config.Limits{CPUs: 2, Memory: "512m"}, Allow: config.Allow{Mounts: []string{socket}}}
	mount := func(path string) Model {
		return Model{"volumes": []any{Model{"type": "bind", "source": path, "target": "/work"}}}
	}
	tests := []struct {
		name, rule   string
		service, top Model
	}{
		{"home", "mount-invalid-path", mount("~/"), nil},
		{"root", "mount-outside-project", mount("/"), nil},
		{"etc", "mount-outside-project", mount("/etc"), nil},
		{"parent", "mount-outside-project", mount("../"), nil},
		{"outside", "mount-outside-project", mount(outside), nil},
		{"outside symlink", "symlink-path", mount("outside-link"), nil},
		{"parent symlink", "symlink-path", mount("outside-dir/file"), nil},
		{"inside symlink", "symlink-path", mount("inside-link"), nil},
		{"missing mount", "missing-path", mount("missing"), nil},
		{"docker socket", "engine-socket", mount("/var/run/docker.sock"), nil},
		{"exception socket", "engine-socket", mount(socket), nil},
		{"volume opts", "driver_opts", nil, Model{"volumes": Model{"data": Model{"driver_opts": Model{"type": "none", "o": "bind", "device": outside}}}}},
		{"external volume", "external-volumes", nil, Model{"volumes": Model{"data": Model{"external": true}}}},
		{"external network", "external-networks", nil, Model{"networks": Model{"data": Model{"external": true}}}},
		{"privileged", "privileged", Model{"privileged": true}, nil},
		{"host network", "network_mode", Model{"network_mode": "host"}, nil},
		{"host pid", "pid", Model{"pid": "host"}, nil},
		{"host ipc", "ipc", Model{"ipc": "host"}, nil},
		{"host uts", "uts", Model{"uts": "host"}, nil},
		{"host userns", "userns_mode", Model{"userns_mode": "host"}, nil},
		{"host cgroup", "cgroup", Model{"cgroup": "host"}, nil},
		{"capability", "cap_add", Model{"cap_add": []any{"SYS_ADMIN"}}, nil},
		{"devices", "devices", Model{"devices": []any{"/dev/null"}}, nil},
		{"seccomp", "security_opt", Model{"security_opt": []any{"seccomp=unconfined"}}, nil},
		{"podman extension", "x-podman", Model{"x-podman.test": []any{"fixture"}}, nil},
		{"unknown key", "unknown-key", Model{"future_host_feature": true}, nil},
		{"env file", "env-file-outside-project", Model{"env_file": []any{outside + "/file"}}, nil},
		{"secret file", "secrets-file-outside-project", nil, Model{"secrets": Model{"src": Model{"file": outside + "/file"}}}},
		{"config file", "configs-file-outside-project", nil, Model{"configs": Model{"src": Model{"file": outside + "/file"}}}},
		{"build context", "build-context-outside-project", Model{"build": Model{"context": outside}}, nil},
		{"additional context", "additional-context-outside-project", Model{"build": Model{"additional_contexts": Model{"test": outside}}}, nil},
		{"dockerfile", "dockerfile-outside-project", Model{"build": Model{"dockerfile": outside + "/file"}}, nil},
		{"git context", "build-remote-context", Model{"build": "git@github.com:example/example.git"}, nil},
		{"URL context", "build-remote-context", Model{"build": "https://example.invalid/build/"}, nil},
		{"build ssh", "build-ssh", Model{"build": Model{"ssh": []any{"default"}}}, nil},
		{"build network", "build-network", Model{"build": Model{"network": "host"}}, nil},
		{"empty IP", "port-not-localhost", Model{"ports": []any{"5432:5432"}}, nil},
		{"wildcard IP", "port-not-localhost", Model{"ports": []any{"0.0.0.0:5432:5432"}}, nil},
		{"LAN IP", "port-not-localhost", Model{"ports": []any{"192.168.1.2:5432:5432"}}, nil},
		{"unknown service", "unknown-service", nil, Model{"services": Model{"new": Model{"image": "alpine:3"}}}},
		{"unknown image", "unknown-image", Model{"image": "other:1"}, nil},
		{"latest image", "unknown-image", Model{"image": "alpine:latest"}, nil},
		{"untagged image", "unknown-image", Model{"image": "alpine"}, nil},
		{"foreign name", "container_name", Model{"container_name": "other-app"}, nil},
		{"spoofed label", "reserved-label", Model{"labels": []any{"io.podman.compose.project=fake"}}, nil},
		{"spoofed annotation", "reserved-label", Model{"annotations": Model{"com.docker.compose.project": "fake"}}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			service := Model{"image": "alpine:3"}
			for key, value := range tc.service {
				service[key] = value
			}
			model := Model{"name": p.Name, "services": Model{"app": service}}
			for key, value := range tc.top {
				model[key] = value
			}
			refusals := Validate(p, model, nil)
			for _, refusal := range refusals {
				if refusal.Rule == tc.rule {
					return
				}
			}
			t.Fatalf("expected refusal %q, got %+v", tc.rule, refusals)
		})
	}
	for _, image := range []string{"alpine:3.19", "docker.io/library/alpine:3.20", "registry.example/img:v1@sha256:0123456789"} {
		value := Image(image)
		if !slices.ContainsFunc(p.Images, func(pattern string) bool { return Matches(pattern, value) }) {
			t.Errorf("should match %s (%s)", image, value)
		}
	}
}

func TestLimitRewriting(t *testing.T) {
	service := Model{"image": "alpine:3", "cpus": 1.5, "mem_limit": "4g",
		"deploy": Model{"resources": Model{"limits": Model{"cpus": "1.25", "memory": "128m"}}}}
	p := config.Project{Name: "example", Services: []string{"app"}, Images: []string{"alpine:3"}, Limits: config.Limits{CPUs: 2, Memory: "256m"}}
	if refusals := Validate(p, Model{"name": p.Name, "services": Model{"app": service}}, nil); len(refusals) > 0 {
		t.Fatal(refusals)
	}
	if service["cpus"] != 1.25 || service["mem_limit"] != int64(128<<20) {
		t.Fatalf("limits: %#v", service)
	}
}

func TestManagedResourceNames(t *testing.T) {
	for _, tt := range []struct {
		name, kind string
		resources  Model
		refused    bool
	}{
		{"default name", "volumes", Model{"claude-data": Model{"name": "ai-clis_claude-data"}}, false},
		{"dashed volume", "volumes", Model{"claude-data": Model{"name": "ai-clis-claude-data"}}, false},
		{"dashed network", "networks", Model{"shared": Model{"name": "ai-clis-shared"}}, false},
		{"network suffix", "networks", Model{"shared": Model{"name": "ai-clis-shared-net"}}, false},
		{"foreign name", "volumes", Model{"claude-data": Model{"name": "other-claude-data"}}, true},
		{"prefix alone", "networks", Model{"shared": Model{"name": "ai-clis-unrelated"}}, true},
		{"duplicate name", "networks", Model{
			"shared":     Model{"name": "ai-clis-shared-net"},
			"shared-net": Model{"name": "ai-clis-shared-net"},
		}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			validator := Validator{Project: config.Project{Name: "ai-clis"}}
			validator.resources(tt.kind, tt.resources)
			if got := len(validator.Refusals) > 0; got != tt.refused {
				t.Fatalf("refusals: %+v", validator.Refusals)
			}
		})
	}
}
