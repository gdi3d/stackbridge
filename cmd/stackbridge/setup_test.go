package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"stackbridge/internal/config"
)

func TestSetupConfigFirstRun(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	root := filepath.Join(home, "runtime")

	cfg, err := config.Load(root)
	if !os.IsNotExist(err) || cfg.Dir != filepath.Join(root, "config") {
		t.Fatalf("first load: %s (%v)", cfg.Dir, err)
	}
	if created, err := setupConfig(cfg, "auto"); err != nil || !created {
		t.Fatalf("bootstrap: created=%t (%v)", created, err)
	}
	cfg, err = config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Helper.Shared != filepath.Join(home, "stackbridge-exchange-inbox") || cfg.Helper.Engine != "auto" || len(cfg.Helper.Compose) != 0 {
		t.Fatalf("unexpected defaults: %+v", cfg.Helper)
	}
	settings := filepath.Join(cfg.Dir, "config.toml")
	if data, err := os.ReadFile(settings); err != nil || !bytes.Contains(data, []byte("exchange_inbox = ")) {
		t.Fatalf("generated config is missing exchange_inbox: %s (%v)", data, err)
	}
	custom := "[helper]\nexchange_inbox = \"~/custom-inbox\"\nengine = \"docker\"\n"
	if err := os.WriteFile(settings, []byte(custom), 0600); err != nil {
		t.Fatal(err)
	}
	if created, err := setupConfig(cfg, "auto"); err != nil || created {
		t.Fatalf("existing config: created=%t (%v)", created, err)
	}
	if data, err := os.ReadFile(settings); err != nil || string(data) != custom {
		t.Fatalf("existing config changed: %q (%v)", data, err)
	}
}

func TestSetupCreatesChecksAndRepairsHostConfig(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	root := filepath.Join(home, "runtime")
	t.Setenv("STACKBRIDGE_ROOT", root)
	podman := filepath.Join(home, "podman")
	if err := os.WriteFile(podman, []byte(`#!/bin/sh
case "$*" in
    'compose version') printf 'podman-compose version 1.5.0\n' ;;
    info) exit 0 ;;
    *) exit 99 ;;
esac
`), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", home)
	var output bytes.Buffer
	if code, err := run(t.Context(), []string{"setup", "--discover"}, nil, &output); code != 1 || err == nil ||
		!strings.Contains(err.Error(), "stackbridge setup") {
		t.Fatalf("missing-config check: %d (%v)", code, err)
	}
	call := func(args ...string) {
		t.Helper()
		if code, err := run(t.Context(), append([]string{"setup"}, args...), nil, &output); code != 0 || err != nil {
			t.Fatalf("%v: %d (%v)\n%s", args, code, err, &output)
		}
	}
	if code, err := run(t.Context(), []string{"setup", "--engine", "podman"}, nil, &output); code != 0 || err != nil {
		t.Fatalf("initial setup: %d (%v)\n%s", code, err, &output)
	}
	cfg, err := config.Load(root)
	if err != nil || cfg.Helper.Engine != "podman" {
		t.Fatalf("first run settings: %+v (%v)", cfg.Helper, err)
	}
	for _, name := range []string{"requests", "results"} {
		if dir, err := os.Stat(filepath.Join(cfg.Helper.Shared, name)); err != nil || !dir.IsDir() {
			t.Fatalf("missing shared %s directory: %v", name, err)
		}
	}
	if entries, err := os.ReadDir(cfg.ProjectsDir()); err != nil || len(entries) != 0 {
		t.Fatalf("initial setup must not register projects: %v (%v)", entries, err)
	}
	call()

	path := filepath.Join(cfg.Dir, "config.toml")
	broken := []byte("[helper]\nengine = 'podman'\ncompose = ['missing-compose']\nmax_queue = 14\n")
	if err := os.WriteFile(path, broken, 0600); err != nil {
		t.Fatal(err)
	}
	call("--discover")
	if current, err := os.ReadFile(path); err != nil || !bytes.Equal(current, broken) {
		t.Fatalf("discovery changed config: %s (%v)", current, err)
	}
	call("--apply")
	cfg, err = config.Load(root)
	if err != nil || cfg.Helper.MaxQueue != 14 || !slices.Equal(cfg.Helper.Compose, []string{podman, "compose"}) {
		t.Fatalf("repair settings: %+v (%v)", cfg.Helper, err)
	}
}

func TestHostCommandsRequireRoot(t *testing.T) {
	t.Setenv("STACKBRIDGE_ROOT", "")
	for _, command := range []string{"paths", "setup", "serve", "version"} {
		var output bytes.Buffer
		if code, err := run(t.Context(), []string{command}, nil, &output); code != 1 || err != config.ErrRootRequired {
			t.Errorf("%s without a root: %d (%v)\n%s", command, code, err, &output)
		}
	}
}

func TestPathsReportsOverridesWithoutCreatingDirectories(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	root := filepath.Join(home, "runtime")
	t.Setenv("STACKBRIDGE_ROOT", root)
	var output bytes.Buffer
	dir := filepath.Join(root, "config")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(configPath, []byte("[helper]\nexchange_inbox = '~/transport'\nstate_dir = '~/private-state'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if code, err := run(t.Context(), []string{"paths"}, nil, &output); code != 0 || err != nil {
		t.Fatalf("configured paths: %d (%v)", code, err)
	}
	for _, path := range []string{filepath.Join(home, "transport"), filepath.Join(home, "private-state")} {
		if !strings.Contains(output.String(), path) {
			t.Errorf("missing configured path %s:\n%s", path, &output)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("paths created %s: %v", path, err)
		}
	}
}

func TestFixedHostRoot(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "stackbridge", ".stackbridge")
	exchange := filepath.Join(base, "stackbridge-exchange-inbox")
	t.Setenv("HOME", "")
	t.Setenv("STACKBRIDGE_ROOT", "invalid-relative-path")

	var output bytes.Buffer
	if code, err := run(t.Context(), []string{"paths", "--root", root}, nil, &output); code != 0 || err != nil {
		t.Fatalf("paths --root: %d (%v)", code, err)
	}
	for _, path := range []string{
		filepath.Join(root, "config", "config.toml"),
		filepath.Join(root, "config", "projects"),
		filepath.Join(root, "config", "approvals"),
		filepath.Join(root, "state", "reviews"),
		filepath.Join(root, "state", "compose-snapshots"),
		filepath.Join(exchange, "requests"),
		filepath.Join(exchange, "build-log-requests"),
		filepath.Join(exchange, "results"),
	} {
		if !strings.Contains(output.String(), path) {
			t.Errorf("missing %s:\n%s", path, &output)
		}
	}
	for _, dir := range []string{root, exchange} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("paths created %s: %v", dir, err)
		}
	}

	cfg, err := config.Load(root)
	if !os.IsNotExist(err) {
		t.Fatalf("first load: %v", err)
	}
	if created, err := setupConfig(cfg, "auto"); err != nil || !created {
		t.Fatalf("bootstrap: created=%t (%v)", created, err)
	}
	cfg, err = config.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{cfg.ProjectsDir(), cfg.ApprovalsDir(), cfg.Helper.State, exchange} {
		if info, err := os.Stat(path); err != nil || !info.IsDir() {
			t.Errorf("missing directory %s: %v", path, err)
		}
	}

	t.Setenv("STACKBRIDGE_ROOT", root)
	output.Reset()
	if code, err := run(t.Context(), []string{"paths"}, nil, &output); code != 0 || err != nil ||
		!strings.Contains(output.String(), filepath.Join(exchange, "results")) {
		t.Fatalf("paths with STACKBRIDGE_ROOT: %d (%v)\n%s", code, err, &output)
	}
}
