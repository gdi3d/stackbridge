package helper

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"stackbridge/internal/check"
	"stackbridge/internal/protocol"
)

func TestStartAndStopOnlySelectedService(t *testing.T) {
	a, project := testApp(t)
	project.Services = append(project.Services, "worker")
	testWrite(t, filepath.Join(project.Dir, "compose.yaml"), `{
  "name":"example",
  "services":{
    "app":{"image":"alpine:3.22"},
    "worker":{"image":"alpine:3.22","depends_on":{"app":{"condition":"service_started"}}}
  }
}`, 0600)
	bin := t.TempDir()
	provider, engine := filepath.Join(bin, "compose"), filepath.Join(bin, "engine")
	testWrite(t, provider, `#!/bin/sh
while [ "$#" -gt 0 ]; do
  case "$1" in
    config) exec /bin/cat compose.yaml;;
    up)
      [ "$*" = "up -d --no-build --no-deps worker" ] || exit 99
      : > worker-running
      if [ -f fail-start ]; then exit 42; fi
      exit 0;;
    down) : > unexpected-down; exit 99;;
  esac
  shift
done
exit 99
`, 0700)
	testWrite(t, engine, `#!/bin/sh
case "$1 $2" in
  'ps -aq') printf '%s\n' aaaaaaaaaaaa bbbbbbbbbbbb;;
  'container inspect')
    running=false
    status=exited
    if [ -f worker-running ]; then running=true; status=running; fi
    printf '[%s,%s]\n' \
      '{"Id":"aaaaaaaaaaaa","Name":"/example-app-1","Config":{"Image":"alpine:3.22","Labels":{"com.docker.compose.project":"example","com.docker.compose.service":"app"}},"State":{"Status":"running","Running":true},"HostConfig":{"Privileged":false,"Memory":134217728,"NanoCpus":1000000000}}' \
      "{\"Id\":\"bbbbbbbbbbbb\",\"Name\":\"/example-worker-1\",\"Config\":{\"Image\":\"alpine:3.22\",\"Labels\":{\"com.docker.compose.project\":\"example\",\"com.docker.compose.service\":\"worker\"}},\"State\":{\"Status\":\"$status\",\"Running\":$running},\"HostConfig\":{\"Privileged\":false,\"Memory\":134217728,\"NanoCpus\":1000000000}}";;
  'stop bbbbbbbbbbbb'|'container rm')
    [ "$1" = stop ] || [ "$3 $4" = "-f bbbbbbbbbbbb" ] || { : > unexpected-target; exit 99; }
    printf '%s\n' "$*" >> mutations
    /bin/rm -f worker-running;;
  'network ls'|'volume ls') exit 0;;
  *) : > unexpected-target; exit 99;;
esac
`, 0700)
	a.Engine.Settings.Engine = engine
	a.Engine.Settings.Compose = []string{provider}
	seedComposeBaseline(t, a, &project)
	run := func(action, args string) protocol.Result {
		t.Helper()
		request := protocol.Request{ID: protocol.RandomID(), Project: project.Name, Action: action, Args: json.RawMessage(args)}
		result := newResult(request)
		result.Status = "ok"
		a.Action(t.Context(), project, request, &result)
		return result
	}
	start := fmt.Sprintf(`{"service":"worker","commit":%q}`, strings.Repeat("a", 40))
	stop := `{"service":"worker"}`
	if result := run("start", start); result.Status != "ok" {
		t.Fatalf("start failed: %+v", result)
	} else if rows, ok := result.Data.([]check.Model); !ok || len(rows) != 1 || rows[0]["service"] != "worker" || rows[0]["state"] != "running" {
		t.Fatalf("unexpected start result: %+v", result)
	}
	for range 2 {
		if result := run("stop", stop); result.Status != "ok" {
			t.Fatalf("stop failed: %+v", result)
		}
	}
	testWrite(t, filepath.Join(project.Dir, "fail-start"), "", 0600)
	if result := run("start", start); result.Status != "error" || result.ExitCode != 42 || len(result.Refusals) != 0 {
		t.Fatalf("expected a scoped cleanup after launch failure: %+v", result)
	}
	if data, err := os.ReadFile(filepath.Join(project.Dir, "mutations")); err != nil ||
		string(data) != "stop bbbbbbbbbbbb\nstop bbbbbbbbbbbb\n" {
		t.Fatalf("unexpected engine mutations: %q (%v)", data, err)
	}
	for _, file := range []string{"worker-running", "unexpected-down", "unexpected-target"} {
		if _, err := os.Stat(filepath.Join(project.Dir, file)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s should not exist: %v", file, err)
		}
	}
}
