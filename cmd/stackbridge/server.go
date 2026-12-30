package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"stackbridge/internal/config"
	"stackbridge/internal/protocol"
	"stackbridge/internal/state"
)

const detachedServe = "__serve-detached"

func startDetached(ctx context.Context, cfg config.Config, opts *flag.FlagSet, out io.Writer) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	args := []string{detachedServe}
	opts.Visit(func(option *flag.Flag) {
		switch option.Name {
		case "d", "detach", "root":
		default:
			args = append(args, "--"+option.Name+"="+option.Value.String())
		}
	})
	args = append(args, "--root="+cfg.Root)

	path := filepath.Join(cfg.Helper.State, "serve.log")
	log, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return err
	}
	defer log.Close()
	if err := config.Secure(path, false); err != nil {
		return err
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	defer reader.Close()
	defer writer.Close()

	cmd := exec.Command(executable, args...)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.ExtraFiles = []*os.File{writer}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	startup, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := startup.Err(); err != nil {
		return err
	}
	interrupt := context.AfterFunc(startup, func() {
		reader.SetReadDeadline(time.Now())
	})
	defer interrupt()
	if err := cmd.Start(); err != nil {
		return err
	}
	writer.Close()
	var ready [1]byte
	if _, err := io.ReadFull(reader, ready[:]); err != nil {
		if !errors.Is(err, io.EOF) {
			cmd.Process.Kill()
		}
		waitErr := cmd.Wait()
		if startup.Err() != nil {
			return fmt.Errorf("waiting for StackBridge startup: %w; see %s", startup.Err(), path)
		}
		if waitErr != nil {
			return fmt.Errorf("StackBridge failed to start: %w; see %s", waitErr, path)
		}
		return fmt.Errorf("StackBridge exited before it was ready; see %s", path)
	}
	pid := cmd.Process.Pid
	if err := cmd.Process.Release(); err != nil {
		return err
	}
	fmt.Fprintf(out, "StackBridge running (PID %d).\nLog: %s\n", pid, protocol.Clean(path))
	return nil
}

func serverControl(ctx context.Context, root, command string, out io.Writer) error {
	servers, err := selectedServers(root)
	if err != nil {
		return err
	}
	stop := command == "stop"
	if len(servers) == 0 {
		fmt.Fprintln(out, "StackBridge is not running.")
		if root != "" && !stop {
			fmt.Fprintf(out, "Config root: %s\n", protocol.Clean(filepath.Clean(root)))
		}
		return nil
	}
	if !stop {
		for i, process := range servers {
			if i != 0 {
				fmt.Fprintln(out)
			}
			printServerStatus(out, process)
		}
		return nil
	}
	if len(servers) > 1 {
		return errors.New("multiple StackBridge servers are running; use stackbridge status to find their roots, then pass --root to stop one")
	}
	process := servers[0]
	if requested, err := process.RequestStop(); err != nil {
		return err
	} else if !requested {
		fmt.Fprintf(out, "StackBridge stopped (PID %d).\n", process.PID)
		return nil
	}
	wait, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-wait.Done():
			return fmt.Errorf("waiting for StackBridge (PID %d) to stop: %w", process.PID, wait.Err())
		case <-ticker.C:
			running, err := process.IsRunning()
			if err != nil {
				return err
			}
			if !running {
				fmt.Fprintf(out, "StackBridge stopped (PID %d).\n", process.PID)
				return nil
			}
		}
	}
}

func selectedServers(root string) ([]state.ServerProcess, error) {
	if root == "" {
		return state.RunningServers()
	}
	paths, err := config.Locations(root)
	if err != nil {
		return nil, err
	}
	process, err := state.ServerStatus(paths.State)
	if err != nil || process.ID == "" {
		return nil, err
	}
	return []state.ServerProcess{process}, nil
}

func printServerStatus(out io.Writer, process state.ServerProcess) {
	status := "starting"
	if process.Ready {
		status = "running"
	}
	fmt.Fprintf(out, "StackBridge is %s (PID %d).\n", status, process.PID)
	version := process.Version
	if version == "" {
		version = "unknown"
	}
	fmt.Fprintf(out, "Server version: %s\n", protocol.Clean(version))
	fmt.Fprintf(out, "Config root: %s\n", protocol.Clean(process.Root))
	switch {
	case process.DashboardPort == 0:
		fmt.Fprintln(out, "Web dashboard: disabled")
	case process.Ready:
		fmt.Fprintf(out, "Web dashboard: http://127.0.0.1:%d\n", process.DashboardPort)
	default:
		fmt.Fprintf(out, "Web dashboard: starting on port %d\n", process.DashboardPort)
	}
}
