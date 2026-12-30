package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"stackbridge/internal/config"
	"stackbridge/internal/helper"
	"stackbridge/internal/protocol"
	"stackbridge/internal/state"
)

func setupConfig(cfg config.Config, engine string) (bool, error) {
	if err := config.PrivateDir(cfg.Root); err != nil {
		return false, err
	}
	if err := config.PrivateDir(cfg.Dir); err != nil {
		return false, err
	}
	path := filepath.Join(cfg.Dir, "config.toml")
	if _, err := os.Lstat(path); err == nil {
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}

	shared, err := config.Abs(cfg.Helper.Shared)
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(shared, 0700); err != nil {
		return false, fmt.Errorf("create shared folder: %w", err)
	}
	var document struct {
		Helper struct {
			Shared string `toml:"exchange_inbox"`
			Engine string `toml:"engine"`
		} `toml:"helper"`
	}
	document.Helper.Shared, document.Helper.Engine = cfg.Helper.Shared, engine
	var settings bytes.Buffer
	settings.WriteString("# exchange_inbox is the host folder for JSON messages.\n" +
		"# The agent container writes requests here; the host reads them and writes replies.\n")
	if err := toml.NewEncoder(&settings).Encode(document); err != nil {
		return false, err
	}
	if err := state.AtomicCreate(path, settings.Bytes()); err != nil {
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		return false, fmt.Errorf("create %s: %w", path, err)
	}
	return true, nil
}

func prepareHost(ctx context.Context, cfg config.Config, requestedEngine, executable string, discover, apply bool, out io.Writer) error {
	checkSaved := !discover && !apply && executable == ""
	if checkSaved && requestedEngine != "" && requestedEngine != cfg.Helper.Engine {
		return fmt.Errorf("host configuration already uses engine %q; use setup --engine %s --apply to change it",
			cfg.Helper.Engine, requestedEngine)
	}
	if err := setupCompose(ctx, cfg, requestedEngine, executable, apply, checkSaved, out); err != nil {
		if checkSaved {
			return fmt.Errorf("%w; use stackbridge setup --discover to look for another Compose command", err)
		}
		return err
	}
	if !checkSaved && !apply {
		return nil
	}
	root, err := protocol.Open(cfg.Helper.Shared)
	if err != nil {
		return fmt.Errorf("open shared folder: %w", err)
	}
	defer root.Close()
	for _, name := range []string{"requests", "results", protocol.BuildLogQueue} {
		dir, err := root.Child(name, true)
		if err != nil {
			return fmt.Errorf("prepare shared %s directory: %w", name, err)
		}
		if err := dir.Close(); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "Exchange inbox ready: %s\n\nNext: stackbridge add-project /path/to/checkout --name <project>\n", protocol.Clean(cfg.Helper.Shared))
	return nil
}

func setupCompose(ctx context.Context, cfg config.Config, requestedEngine, executable string, apply, checkSaved bool, out io.Writer) error {
	path := filepath.Join(cfg.Dir, "config.toml")
	if err := config.Secure(path, false); err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if apply {
		// Read the current settings after capturing the bytes that AtomicUpdate
		// will check, so a change during discovery isn't overwritten.
		cfg, err = config.Load(cfg.Root)
		if err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "Configured engine: %s\n", cfg.Helper.Engine)
	if len(cfg.Helper.Compose) > 0 {
		fmt.Fprintf(out, "Configured command: %s\n", protocol.Clean(strings.Join(cfg.Helper.Compose, " ")))
	}
	if !checkSaved {
		cfg.Helper.Compose = nil
		if requestedEngine != "" {
			cfg.Helper.Engine = requestedEngine
		}
	}
	if executable != "" {
		if !filepath.IsAbs(executable) {
			return errors.New("--executable must be an absolute path")
		}
		cfg.Helper.Compose = []string{executable}
		switch filepath.Base(executable) {
		case "docker-compose":
			if cfg.Helper.Engine == "auto" {
				cfg.Helper.Engine = "docker"
			}
		case "docker":
			cfg.Helper.Compose = append(cfg.Helper.Compose, "compose")
			if cfg.Helper.Engine == "auto" {
				cfg.Helper.Engine = "docker"
			}
		case "podman":
			cfg.Helper.Compose = append(cfg.Helper.Compose, "compose")
			cfg.Helper.Engine = "podman"
		default:
			return errors.New("--executable must point to docker-compose, docker, or podman")
		}
	}
	app, err := helper.New(ctx, cfg)
	if err != nil {
		return err
	}
	if executable != "" || checkSaved {
		probe, cancel := context.WithTimeout(ctx, min(time.Minute, cfg.Helper.Timeout))
		defer cancel()
		if err := app.Engine.Verify(probe); err != nil {
			return err
		}
	}
	command, err := app.Engine.ComposeCommand()
	if err != nil {
		return err
	}
	engine := app.Engine.Settings.Engine
	fmt.Fprintf(out, "Detected engine:    %s\nDetected command:   %s\nProvider:           %s\n", engine,
		protocol.Clean(strings.Join(command, " ")), app.Engine.Provider)
	if checkSaved {
		fmt.Fprintln(out, "\nSaved host configuration is usable.")
		return nil
	}
	if !apply {
		fmt.Fprintln(out, "\nRun again with --apply to save this selection. Saving rewrites TOML formatting and comments.")
		return nil
	}
	var document map[string]any
	if _, err := toml.Decode(string(data), &document); err != nil {
		return err
	}
	settings, ok := document["helper"].(map[string]any)
	if !ok {
		return errors.New("config.toml has no [helper] table")
	}
	var previous struct{ Helper config.Settings }
	if _, err := toml.Decode(string(data), &previous); err != nil {
		return err
	}
	if previous.Helper.Engine == engine && slices.Equal(previous.Helper.Compose, command) {
		fmt.Fprintln(out, "\nHost configuration already matches.")
		return nil
	}
	settings["engine"], settings["compose"] = engine, command
	var updated bytes.Buffer
	if err := toml.NewEncoder(&updated).Encode(document); err != nil {
		return err
	}
	if err := state.AtomicUpdate(path, data, updated.Bytes()); err != nil {
		return fmt.Errorf("save Compose settings: %w", err)
	}
	fmt.Fprintf(out, "\nSaved %s. Restart stackbridge serve to use the new settings.\n", protocol.Clean(path))
	return nil
}

func showPaths(root string, out io.Writer) error {
	paths, err := config.Locations(root)
	if err != nil {
		return err
	}
	if !paths.Configured {
		fmt.Fprintln(out, "Planned locations (host setup has not been run):")
	}
	for _, entry := range []struct{ label, path string }{
		{"Host config", filepath.Join(paths.Config, "config.toml")},
		{"Project configs", paths.Projects},
		{"Approvals", paths.Approvals},
		{"Private state", paths.State},
		{"Audit log", filepath.Join(paths.State, "audit.log")},
		{"Pending reviews", paths.Reviews},
		{"Compose snapshots", paths.Snapshots},
		{"Build logs", filepath.Join(paths.State, "build-logs")},
		{"Exchange inbox", paths.Shared},
		{"Incoming requests", filepath.Join(paths.Shared, "requests")},
		{"Build log requests", filepath.Join(paths.Shared, protocol.BuildLogQueue)},
		{"Outgoing results", filepath.Join(paths.Shared, "results")},
	} {
		fmt.Fprintf(out, "%-18s %s\n", entry.label+":", protocol.Clean(entry.path))
	}
	return nil
}
