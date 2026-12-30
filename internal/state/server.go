package state

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"stackbridge/internal/config"
)

type ServerProcess struct {
	ID            string `json:"id"`
	PID           int    `json:"pid"`
	Root          string `json:"root"`
	Version       string `json:"version,omitempty"`
	DashboardPort int    `json:"dashboard_port,omitempty"`
	Ready         bool   `json:"ready"`
	stateDir      string
}

const serverPoll = 100 * time.Millisecond

type ServerLease struct {
	path    string
	entry   string
	process ServerProcess
	lock    *os.File
	cancel  context.CancelFunc
	done    <-chan struct{}
}

func (s *ServerLease) MarkReady() error {
	process := s.process
	process.Ready = true
	return JSON(s.path, process)
}

func (s *ServerLease) Close() {
	s.cancel()
	<-s.done
	os.Remove(s.entry)
	s.lock.Close()
}

func serverRegistry() string {
	// Use a common location even if the server and client have different TMPDIRs.
	return filepath.Join("/tmp", "stackbridge-servers-"+strconv.Itoa(os.Geteuid()))
}

// RunningServers discovers servers for this user without using a config root.
// The temporary registry only contains pointers to the authoritative state.
func RunningServers() ([]ServerProcess, error) {
	dir := serverRegistry()
	if err := config.Secure(dir, true); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var servers []ServerProcess
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		var stateDir string
		if err := Load(path, &stateDir); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		process, err := ServerStatus(stateDir)
		if err != nil {
			return nil, err
		}
		if process.ID == id {
			servers = append(servers, process)
		} else {
			os.Remove(path)
		}
	}
	return servers, nil
}

// StartServer holds the server lock until cleanup. Stop requests are scoped to
// this instance, so stale requests and reused PIDs cannot stop a later server.
func StartServer(parent context.Context, dir string, process ServerProcess) (context.Context, *ServerLease, error) {
	control, err := Lock(filepath.Join(dir, "serve-control.lock"), false)
	if err != nil {
		return nil, nil, err
	}
	defer control.Close()
	lock, err := Lock(filepath.Join(dir, "serve.lock"), true)
	if err != nil {
		return nil, nil, err
	}
	process.ID, process.PID, process.Ready = rand.Text(), os.Getpid(), false
	path := filepath.Join(dir, "serve-process.json")
	if err := JSON(path, process); err != nil {
		lock.Close()
		return nil, nil, err
	}
	entry := filepath.Join(serverRegistry(), process.ID+".json")
	if err := JSON(entry, dir); err != nil {
		lock.Close()
		return nil, nil, err
	}

	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(serverPoll)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				var id string
				if Load(filepath.Join(dir, "serve-stop.json"), &id) == nil && id == process.ID {
					cancel()
					return
				}
			}
		}
	}()
	return ctx, &ServerLease{path: path, entry: entry, process: process, lock: lock, cancel: cancel, done: done}, nil
}

// ServerStatus uses the server lock, rather than a PID file, to determine whether it is running.
func ServerStatus(dir string) (ServerProcess, error) {
	return serverStatus(dir, "")
}

// RequestStop asks this exact server to shut down, if it is still running.
func (s ServerProcess) RequestStop() (bool, error) {
	current, err := serverStatus(s.stateDir, s.ID)
	return current.ID == s.ID, err
}

func (s ServerProcess) IsRunning() (bool, error) {
	current, err := ServerStatus(s.stateDir)
	return current.ID == s.ID, err
}

func serverStatus(dir, stopID string) (ServerProcess, error) {
	var process ServerProcess
	if err := config.Secure(dir, true); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return process, nil
		}
		return process, err
	}
	path := filepath.Join(dir, "serve.lock")
	if _, err := os.Lstat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return process, nil
		}
		return process, err
	}
	control, err := Lock(filepath.Join(dir, "serve-control.lock"), false)
	if err != nil {
		return process, err
	}
	defer control.Close()
	lock, err := Lock(path, true)
	if err == nil {
		lock.Close()
		return process, nil
	}
	if !errors.Is(err, unix.EWOULDBLOCK) {
		return process, err
	}
	if err := Load(filepath.Join(dir, "serve-process.json"), &process); err != nil {
		return process, err
	}
	if process.ID == "" || process.PID <= 0 {
		return process, errors.New("invalid StackBridge server record")
	}
	process.stateDir = dir
	if stopID != "" && stopID == process.ID {
		return process, JSON(filepath.Join(dir, "serve-stop.json"), process.ID)
	}
	return process, nil
}
