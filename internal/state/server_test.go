package state

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"
)

func TestServerLifecycle(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	info := ServerProcess{Root: t.TempDir(), Version: "0.1.0", DashboardPort: 8787}
	ctx, server, err := StartServer(t.Context(), dir, info)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	if _, duplicate, err := StartServer(t.Context(), dir, info); err == nil {
		duplicate.Close()
		t.Fatal("duplicate server acquired the lock")
	}
	if err := server.MarkReady(); err != nil {
		t.Fatal(err)
	}
	process, err := ServerStatus(dir)
	if err != nil || process.PID != os.Getpid() || process.ID == "" ||
		process.Root != info.Root || process.Version != info.Version || process.DashboardPort != info.DashboardPort || !process.Ready {
		t.Fatalf("server status: %+v (%v)", process, err)
	}
	servers, err := RunningServers()
	if err != nil || !slices.Contains(servers, process) {
		t.Fatalf("server discovery: %+v (%v)", servers, err)
	}
	if requested, err := process.RequestStop(); err != nil || !requested {
		t.Fatalf("stop request: %t (%v)", requested, err)
	}
	wait, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	select {
	case <-ctx.Done():
	case <-wait.Done():
		t.Fatal("server did not receive stop request")
	}
	server.Close()
	if stopped, err := ServerStatus(dir); err != nil || stopped.ID != "" {
		t.Fatalf("stopped server: %+v (%v)", stopped, err)
	}

	ctx, replacement, err := StartServer(t.Context(), dir, info)
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()
	if requested, err := process.RequestStop(); err != nil || requested {
		t.Fatalf("stop request for a replaced server: %t (%v)", requested, err)
	}
	select {
	case <-ctx.Done():
		t.Fatal("stale stop request canceled the replacement server")
	case <-time.After(2 * serverPoll):
	}
}
