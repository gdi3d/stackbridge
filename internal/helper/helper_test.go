package helper

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"stackbridge/internal/check"
	"stackbridge/internal/compose"
	"stackbridge/internal/config"
	"stackbridge/internal/engine"
	"stackbridge/internal/protocol"
	"stackbridge/internal/state"
)

func testWrite(t *testing.T, path, contents string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), mode); err != nil {
		t.Fatal(err)
	}
}

func testApp(t *testing.T) (App, config.Project) {
	t.Helper()
	private, cwd := t.TempDir(), t.TempDir()
	cfg := config.Config{
		Dir: filepath.Join(private, "config"),
		Helper: config.Settings{Shared: t.TempDir(), State: private, MaxOutput: 1 << 20, MaxRequest: 4096,
			MaxQueue: 1, Poll: 10 * time.Millisecond, TTL: time.Hour, Timeout: 5 * time.Second},
		Defaults: config.Defaults{Limits: config.Limits{CPUs: 1, Memory: "128m"}, Ports: "localhost-only", LogLines: 100},
	}
	p := config.Project{Name: "example", Dir: cwd, Files: []string{"compose.yaml"}, Services: []string{"app"}, Images: []string{"alpine:3*"},
		Limits: cfg.Defaults.Limits, Ports: cfg.Defaults.Ports, Jobs: map[string]config.Job{}}
	testWrite(t, cfg.ProjectPath("example"), fmt.Sprintf("dir = %q\ncompose_files = ['compose.yaml']\nservices = ['app']\nimages = ['alpine:3*']\n", cwd), 0600)
	if err := config.PrivateDir(cfg.ApprovalsDir()); err != nil {
		t.Fatal(err)
	}
	testWrite(t, filepath.Join(cwd, "compose.yaml"), `{"name":"example","services":{"app":{"image":"alpine:3.22"}}}`, 0600)
	testWrite(t, filepath.Join(cwd, ".git", "HEAD"), strings.Repeat("a", 40)+"\n", 0600)
	return App{Config: cfg, Engine: engine.Engine{Runner: compose.Runner{Settings: cfg.Helper, Provider: "docker-compose", Audit: state.Audit(private)}}}, p
}

func seedComposeBaseline(t *testing.T, a App, p *config.Project) {
	t.Helper()
	var result protocol.Result
	snapshot, ok := a.prepareReview(t.Context(), *p, nil, nil, &result)
	if !ok {
		t.Fatalf("prepare baseline: %+v", result)
	}
	var err error
	p.ComposeBaseline, _, err = snapshot.encode()
	if err != nil {
		t.Fatal(err)
	}
}

func TestAddProjectRegistrationChoice(t *testing.T) {
	tests := []struct {
		name, answer, extension string
	}{
		{"approve", "a\n", ".toml"},
		{"reject", "r\n", ""},
		{"draft", "d\n", ".toml.draft"},
		{"view-then-draft", "v\nd\n", ".toml.draft"},
		{"default", "invalid\n\n", ".toml.draft"},
		{"eof", "", ".toml.draft"},
		{"noninteractive", "", ".toml.draft"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, p := testApp(t)
			provider := filepath.Join(t.TempDir(), "compose")
			testWrite(t, provider, "#!/bin/sh\ncat compose.yaml\n", 0700)
			a.Engine.Settings.Compose = []string{provider}
			var input io.Reader
			if tt.name != "noninteractive" {
				input = strings.NewReader(tt.answer)
			}
			var output bytes.Buffer
			if err := a.AddProject(t.Context(), p.Dir, "new-project", nil, input, &output); err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(output.String(), fmt.Sprintf("Warning: checkout %s is already registered as [\"example\"].\n", p.Dir)) {
				t.Fatalf("expected the duplicate checkout warning before registration review:\n%s", &output)
			}
			const services = `services = ["app"]`
			if strings.Contains(output.String(), services) != (tt.name == "view-then-draft") {
				t.Fatalf("unexpected TOML preview: %s", &output)
			}
			if input != nil && !strings.Contains(output.String(), "StackBridge · Review project new-project") {
				t.Fatalf("missing interactive summary: %s", &output)
			}
			if strings.Contains(output.String(), "Which service runs the LLM?") {
				t.Fatalf("mount setup must be selected explicitly:\n%s", &output)
			}
			base := filepath.Join(a.Config.ProjectsDir(), "new-project")
			for _, ext := range []string{".toml", ".toml.draft"} {
				data, err := os.ReadFile(base + ext)
				if ext == tt.extension {
					if err != nil || !bytes.Contains(data, []byte(services)) {
						t.Fatalf("saved registration: %s (%v)", data, err)
					}
					if err := config.Secure(base+ext, false); err != nil {
						t.Fatal(err)
					}
				} else if !os.IsNotExist(err) {
					t.Fatalf("expected no %s file, got %v", ext, err)
				}
			}
			existing := a.Config.ProjectPath(p.Name)
			original, err := os.ReadFile(existing)
			if err != nil {
				t.Fatal(err)
			}
			output.Reset()
			if err := a.AddProject(t.Context(), p.Dir, p.Name, nil, strings.NewReader("a\n\n"), &output); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(output.String(), "[o] Overwrite") || !strings.Contains(output.String(), "Canceled") {
				t.Fatalf("missing overwrite confirmation or cancellation:\n%s", &output)
			}
			if current, err := os.ReadFile(existing); err != nil || !bytes.Equal(current, original) {
				t.Fatalf("existing registration changed: %s (%v)", current, err)
			}
		})
	}
}

func TestAddProjectConfirmsExistingFileReplacement(t *testing.T) {
	for _, tt := range []struct {
		name, saveChoice, suffix string
	}{
		{"registration", "a", ""},
		{"draft", "d", ".draft"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, p := testApp(t)
			provider := filepath.Join(t.TempDir(), "compose")
			testWrite(t, provider, "#!/bin/sh\ncat compose.yaml\n", 0700)
			a.Engine.Settings.Compose = []string{provider}
			path := a.Config.ProjectPath(p.Name) + tt.suffix
			original := []byte("# Previous settings\n")
			testWrite(t, path, string(original), 0600)
			if tt.suffix != "" {
				if err := a.AddProject(t.Context(), p.Dir, p.Name, nil, nil, io.Discard); err == nil {
					t.Fatal("non-interactive add-project replaced an existing draft")
				}
			}
			var output bytes.Buffer
			if err := a.AddProject(t.Context(), p.Dir, p.Name, nil, strings.NewReader(tt.saveChoice+"\no\n"), &output); err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(path); err != nil || !bytes.Contains(data, []byte(`services = ["app"]`)) || bytes.Equal(data, original) {
				t.Fatalf("registration was not replaced: %s (%v)", data, err)
			}
			if _, err := os.Stat(filepath.Join(a.Config.Helper.State, "registration-backups")); !os.IsNotExist(err) {
				t.Fatalf("overwrite created a backup: %v", err)
			}
			if !strings.Contains(output.String(), "[o] Overwrite") {
				t.Fatalf("missing confirmation:\n%s", &output)
			}
		})
	}
}

func TestAddProjectReviewsWarningsIndividually(t *testing.T) {
	a, p := testApp(t)
	provider := filepath.Join(t.TempDir(), "compose")
	testWrite(t, provider, "#!/bin/sh\ncat compose.yaml\n", 0700)
	a.Engine.Settings.Compose = []string{provider}
	const tmpfs = "/tmp:rw,nosuid,nodev,mode=1777"
	testWrite(t, filepath.Join(p.Dir, "compose.yaml"), fmt.Sprintf(`{"name":"new-project","services":{
		"app":{"image":"alpine:3.22","tmpfs":[%q]},
		"worker":{"image":"alpine:3.22","tmpfs":[%q]},
		"zzz":{"image":"alpine:3.22","privileged":true}
	}}`, tmpfs, tmpfs), 0600)
	var output bytes.Buffer
	if err := a.AddProject(t.Context(), p.Dir, "new-project", nil, strings.NewReader("w\na\nr\nv\na\n"), &output); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"Scope: service app only", "Scope: service worker only", "No guided exception", "Checks remaining: 2", "Full project TOML"} {
		if !strings.Contains(output.String(), text) {
			t.Fatalf("missing %q in review:\n%s", text, &output)
		}
	}
	project, err := a.Config.Project("new-project")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(project.Allow.Tmpfs["app"], []string{tmpfs}) || len(project.Allow.Tmpfs["worker"]) != 0 {
		t.Fatalf("unexpected tmpfs approvals: %+v", project.Allow.Tmpfs)
	}
	data, err := os.ReadFile(a.Config.ProjectPath("new-project"))
	if err != nil || strings.Contains(string(data), "tmpfs-options]: "+tmpfs+" (app)") ||
		!strings.Contains(string(data), "tmpfs-options]: "+tmpfs+" (worker)") {
		t.Fatalf("unexpected warnings in registration:\n%s\n%v", data, err)
	}
}

func TestAddProjectApprovesExactRiskyBindings(t *testing.T) {
	a, p := testApp(t)
	provider := filepath.Join(t.TempDir(), "compose")
	testWrite(t, provider, "#!/bin/sh\ncat compose.yaml\n", 0700)
	a.Engine.Settings.Compose = []string{provider}
	shared, err := config.Canonical(a.Config.Helper.Shared)
	if err != nil {
		t.Fatal(err)
	}
	mount := shared + ":/run/stackbridge:rw"
	testWrite(t, filepath.Join(p.Dir, "compose.yaml"), fmt.Sprintf(`{"name":"new-project","services":{
		"app":{"image":"alpine:3.22","volumes":[%q],"ports":["14321:14321","14322:14322"]},
		"worker":{"image":"alpine:3.22","volumes":[%q]}
	}}`, mount, mount), 0600)
	var output bytes.Buffer
	if err := a.AddProject(t.Context(), p.Dir, "new-project", nil, strings.NewReader("w\na\nr\na\ns\na\n"), &output); err != nil {
		t.Fatal(err)
	}
	if text := output.String(); strings.Count(text, "⚠ DANGER") != 4 ||
		!strings.Contains(text, "Accept risk and allow") || !strings.Contains(text, "Checks remaining: 2") {
		t.Fatalf("unexpected review:\n%s", text)
	}
	project, err := a.Config.Project("new-project")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(project.Allow.BindMounts["app"], []string{mount}) || len(project.Allow.BindMounts["worker"]) != 0 ||
		!slices.Equal(project.Allow.PublishedPorts["app"], []string{"*:14322:14322/tcp"}) {
		t.Fatalf("unexpected approved bindings: %+v", project.Allow)
	}
}

func TestProviderDetectionRespectsCommandTimeout(t *testing.T) {
	a, _ := testApp(t)
	provider := filepath.Join(t.TempDir(), "slow-provider")
	testWrite(t, provider, "#!/bin/sh\nsleep 2\nprintf 'podman-compose version 1.6.0\\n'\n", 0700)
	a.Config.Helper.Compose = []string{provider}
	a.Config.Helper.Timeout = 100 * time.Millisecond
	if _, err := New(t.Context(), a.Config); err == nil {
		t.Fatal("provider detection exceeded the configured command timeout")
	}
	audit, err := os.ReadFile(filepath.Join(a.Config.Helper.State, "audit.log"))
	if err != nil || !strings.Contains(string(audit), `"timeout":true`) {
		t.Fatalf("expected a recorded provider timeout, got %s (%v)", audit, err)
	}
}

func TestReviewRules(t *testing.T) {
	a, p := testApp(t)
	if clean := protocol.Clean("good\x1b[31m\r\x00\u009b\u202ebad"); clean != "good[31mbad" {
		t.Fatal(clean)
	}
	if reviewChoice("a", true) != "" || reviewChoice("always", true) != "always" || reviewChoice("a", false) != "always" {
		t.Fatal("warned approval did not require the full word")
	}
	for _, args := range [][]string{{"sh", "-c", "echo hi"}, {"python", "-c", "print(1)"}, {"rm", "fixture"}, {"curl", "example.invalid"},
		{"echo", "a; b"}, {"echo", strings.Repeat("a", 80)}, {"echo", strings.Repeat("hello!", 100)}} {
		if len(Warnings(ProposalArgs{Kind: "job", Job: config.Job{Command: args}}, p)) == 0 {
			t.Errorf("missing warning for %q", args)
		}
	}
	if len(Warnings(ProposalArgs{Kind: "image", Pattern: "new.invalid/app:latest"}, p)) < 2 {
		t.Fatal("expected registry and latest warnings")
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	if err := a.Review(reader, io.Discard); err == nil {
		t.Fatal("review must refuse a pipe")
	}
}

func TestServeQueueAndDecisions(t *testing.T) {
	a, _ := testApp(t)
	var activity bytes.Buffer
	a.activity = serveActivity{output: &activity, human: &serveBlocks{}}
	root, err := protocol.Open(a.Config.Helper.Shared)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	a.Transport = root
	requests, err := root.Child("requests", true)
	if err != nil {
		t.Fatal(err)
	}
	defer requests.Close()
	results, err := root.Child("results", true)
	if err != nil {
		t.Fatal(err)
	}
	defer results.Close()
	request := protocol.Request{ID: "request-01", Project: "example", Action: "propose", Args: json.RawMessage(`{"kind":"service","name":"worker"}`)}
	if err := requests.Write("request-01.json", request); err != nil {
		t.Fatal(err)
	}
	request.ID = "request-02"
	if err := requests.Write("request-02.json", request); err != nil {
		t.Fatal(err)
	}
	if err := a.scan(t.Context()); err != nil {
		t.Fatal(err)
	}
	get := func(id string) protocol.Result {
		var result protocol.Result
		data, err := results.Read(id+".json", 4096)
		if err != nil || json.Unmarshal(data, &result) != nil {
			t.Fatalf("read result %s: %v", id, err)
		}
		return result
	}
	if result := get("request-01"); result.Status != "needs_approval" {
		t.Fatalf("%+v", result)
	}
	if result := get("request-02"); result.Status != "refused" || result.Refusals[0].Rule != "queue-full" {
		t.Fatalf("%+v", result)
	}
	proposals, err := a.proposals()
	if err != nil || len(proposals) != 1 {
		t.Fatalf("proposals: %+v (%v)", proposals, err)
	}
	if err := a.decide(proposals[0].ID, "always"); err != nil {
		t.Fatal(err)
	}
	if result := get("request-01"); result.Status != "needs_approval" {
		t.Fatal("review wrote a shared result")
	}
	if err := a.scan(t.Context()); err != nil {
		t.Fatal(err)
	}
	if result := get("request-01"); result.Status != "ok" {
		t.Fatalf("%+v", result)
	}
	project, err := a.Config.Project("example")
	if err != nil || !slices.Contains(project.Services, "worker") {
		t.Fatalf("approval failed: %v", err)
	}
	for _, line := range []string{
		"→ example · propose",
		"                     Name: worker",
		"                     ⚠ Needs approval · ",
		"                     ✗ Refused · ",
		"— queue full",
		"↪ example · propose\n                     ✓ OK · ",
	} {
		if !strings.Contains(activity.String(), line) {
			t.Errorf("missing %q in activity:\n%s", line, &activity)
		}
	}
	for _, hidden := range []string{"\x1b", "request-01", "request-02", "stackbridge:"} {
		if strings.Contains(activity.String(), hidden) {
			t.Errorf("unexpected %q in human activity:\n%s", hidden, &activity)
		}
	}
}

func TestServeActivityInterleavesRequests(t *testing.T) {
	var output bytes.Buffer
	log := serveActivity{output: &output, human: &serveBlocks{}}
	at := time.Now()
	launch := protocol.Result{Project: "example", Action: "up", ID: "launch-request", Status: "ok", Started: at}
	done := at.Add(75 * time.Millisecond)
	launch.Finished = &done
	launch.ActivitySummary = "6 running · 1 completed"
	log.requestLine(launch.Project, launch.ID, launch.Action, at, true, "")
	log.requestLine("example", "logs-request", "build-logs", at, true, "")
	log.outcome("", protocol.Result{Project: "example", Action: "build-logs", ID: "logs-request", Status: "ok", Output: "one\ntwo\n"})
	log.outcome("", launch)

	blocks := strings.Split(strings.TrimSpace(output.String()), "\n\n")
	if len(blocks) != 3 || !strings.HasSuffix(blocks[0], "→ example · up") ||
		!strings.Contains(blocks[1], "→ example · build-logs\n                     ✓ OK — 2 lines returned") ||
		!strings.Contains(blocks[2], "↪ example · up\n                     ✓ OK · 75ms — 6 running · 1 completed") {
		t.Fatalf("interleaved activity:\n%s", &output)
	}

	output.Reset()
	log = serveActivity{output: &output, json: true}
	log.outcome("", launch)
	var event map[string]any
	if err := json.Unmarshal(output.Bytes(), &event); err != nil || event["event"] != "OK" ||
		event["message"] != "example up (launch-request) in 75ms" {
		t.Fatalf("unexpected JSON activity: %s (%v)", &output, err)
	}
}

func TestStatusActivityDistinguishesCompletedAndStoppedContainers(t *testing.T) {
	a, p := testApp(t)
	model := check.Model{"web": check.Model{"depends_on": check.Model{
		"render": check.Model{"condition": "service_completed_successfully"},
		"db":     check.Model{"condition": "service_healthy"},
	}}}
	if err := state.JSON(a.lastPath(p), checked{OneShots: oneShotServices(model)}); err != nil {
		t.Fatal(err)
	}
	enginePath := filepath.Join(t.TempDir(), "engine")
	testWrite(t, enginePath, `#!/bin/sh
case "$1" in
  ps) printf '%s\n' aaaaaaaaaaaa bbbbbbbbbbbb cccccccccccc dddddddddddd;;
  container) /bin/cat <<'JSON'
[
  {"Id":"aaaaaaaaaaaa","Config":{"Labels":{"com.docker.compose.project":"example","com.docker.compose.service":"web"}},"State":{"Status":"running","Health":{"Status":"healthy"}}},
  {"Id":"bbbbbbbbbbbb","Config":{"Labels":{"com.docker.compose.project":"example","com.docker.compose.service":"render"}},"State":{"Status":"exited","ExitCode":0}},
  {"Id":"cccccccccccc","Config":{"Labels":{"com.docker.compose.project":"example","com.docker.compose.service":"db"}},"State":{"Status":"exited","ExitCode":0}},
  {"Id":"dddddddddddd","Config":{"Labels":{"com.docker.compose.project":"example","com.docker.compose.service":"worker"}},"State":{"Status":"exited","ExitCode":1}}
]
JSON
  ;;
  *) exit 99;;
esac
`, 0700)
	a.Engine.Settings.Engine = enginePath
	result := protocol.Result{Action: "status", Status: "ok"}
	a.inspectAction(t.Context(), p, "status", "", logArgs{}, &result)
	if got := outcomeFields(result)["human_summary"]; got != "1 running · 1 completed · 1 exited cleanly · 1 not running" {
		t.Fatalf("status summary = %q; result: %+v", got, result)
	}
	if got := outcomeFields(result)["summary"]; got != "1 running · 3 not running" {
		t.Fatalf("structured status summary changed: %q", got)
	}
	result = protocol.Result{Action: "health", Status: "ok"}
	a.inspectAction(t.Context(), p, "health", "", logArgs{}, &result)
	if got := outcomeFields(result)["human_summary"]; got != "1 healthy" {
		t.Fatalf("health summary = %q; result: %+v", got, result)
	}
}

func TestLaunchUsesCheckedConfigAndRollsBack(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		unsafe, foreign, review bool
	}{
		{name: "safe"},
		{name: "unsafe mount", unsafe: true},
		{name: "foreign dashed volume", foreign: true},
		{name: "approved launch continues", review: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, p := testApp(t)
			testWrite(t, filepath.Join(p.Dir, "compose.yaml"), `{
  "name":"example",
  "services":{"app":{"image":"alpine:3.22"}},
  "volumes":{"data":{"name":"example-data"}},
  "networks":{"shared":{"name":"example-shared-net"}}
}`, 0600)
			if tc.foreign {
				testWrite(t, filepath.Join(p.Dir, "foreign-volume"), "", 0600)
			}
			id := strings.Repeat("a", 64)
			mount := p.Dir
			if tc.unsafe {
				mount = "/etc"
			}
			inspect := fmt.Sprintf(`[{"Id":%q,"Name":"/example-app-1","Config":{"Image":"alpine:3.22","Labels":{"com.docker.compose.project":"example","com.docker.compose.service":"app"}},"State":{"Running":true},"HostConfig":{"Privileged":false,"Memory":134217728,"NanoCpus":1000000000},"Mounts":[{"Type":"bind","Source":%q,"RW":true}]}]`, id, mount)
			enginePath, providerPath := filepath.Join(t.TempDir(), "engine"), filepath.Join(t.TempDir(), "provider")
			testWrite(t, enginePath, fmt.Sprintf(`#!/bin/sh
case "$1 $2" in
  'ps -aq')
    if [ -f running ]; then printf '%%s\n' '%s'; else printf 'changed after render\n' > compose.yaml; fi;;
  'container inspect') printf '%%s\n' '%s';;
  'container rm') : > removed; /bin/rm -f running;;
  'volume ls')
    if [ "$3" = --format ] || [ ! -f foreign-volume ]; then printf '%%s\n' example-data example_unrelated; fi;;
  'volume rm') printf '%%s\n' "$3" >> reset-volumes;;
  'network ls') exit 0;;
  'image ls') if [ -f labeled ]; then printf '%%s\n' '%s'; fi;;
  'image rm') [ "$3" = --no-prune ] || exit 98; printf '%%s\n' "$4" >> pruned;;
  *) exit 99;;
esac
`, id, inspect, id), 0700)
			testWrite(t, providerPath, `#!/bin/sh
while [ "$#" -gt 0 ]; do
 case "$1" in
   -f) file="$2"; shift;;
   config) /bin/cat "$file"; exit;;
   up) /bin/cp "$file" started.yaml; : > running; printf 'build completed\n'; exit;;
   down) : > down-called; exit;;
 esac
 shift
done
exit 99
`, 0700)
			a.Engine.Settings.Engine = enginePath
			a.Engine.Settings.Compose = []string{providerPath}
			if !tc.review {
				seedComposeBaseline(t, a, &p)
			}
			request := protocol.Request{ID: protocol.RandomID(), Action: "up", Project: p.Name,
				Args: json.RawMessage(fmt.Sprintf(`{"commit":%q}`, strings.Repeat("a", 40)))}
			result := newResult(request)
			result.Status = "ok"
			a.Action(context.Background(), p, request, &result)
			if tc.review {
				if result.Status != "needs_approval" {
					t.Fatalf("launch must wait for approval: %+v", result)
				}
				if _, err := os.Stat(filepath.Join(p.Dir, "started.yaml")); !os.IsNotExist(err) {
					t.Fatalf("launch ran before approval: %v", err)
				}
				proposals, err := a.proposals()
				if err != nil || len(proposals) != 1 {
					t.Fatalf("pending proposal: %+v (%v)", proposals, err)
				}
				if err := a.decide(proposals[0].ID, "always"); err != nil {
					t.Fatal(err)
				}
				root, err := protocol.Open(a.Config.Helper.Shared)
				if err != nil {
					t.Fatal(err)
				}
				defer root.Close()
				results, err := root.Child("results", true)
				if err != nil {
					t.Fatal(err)
				}
				defer results.Close()
				if err := a.processDecisions(t.Context(), results); err != nil {
					t.Fatal(err)
				}
				data, err := results.Read(request.ID+".json", 1<<20)
				if err != nil || json.Unmarshal(data, &result) != nil || result.Status != "ok" {
					t.Fatalf("approved launch did not finish on the original ID: %s (%v)", data, err)
				}
				var output bytes.Buffer
				if err := a.BuildLogs(t.Context(), p.Name, request.ID, 10, false, false, &output); err != nil ||
					!strings.Contains(output.String(), "build completed") {
					t.Fatalf("resumed build output not captured: %s (%v)", &output, err)
				}
			}
			if tc.foreign {
				if result.Status != "refused" || len(result.Refusals) != 1 || result.Refusals[0].Rule != "resource-ownership" {
					t.Fatalf("expected refusal for an unowned dashed volume: %+v", result)
				}
				if _, err := os.Stat(filepath.Join(p.Dir, "down-called")); !os.IsNotExist(err) {
					t.Fatalf("ownership refusal should leave the running stack alone: %v", err)
				}
				return
			}
			started, err := os.ReadFile(filepath.Join(p.Dir, "started.yaml"))
			if err != nil || !strings.Contains(string(started), "alpine:3.22") {
				t.Fatalf("did not use the checked model: %s (%v); result: %+v", started, err, result)
			}
			if tc.unsafe {
				if result.Status != "error" || !slices.ContainsFunc(result.Refusals, func(r protocol.Refusal) bool {
					return r.Rule == "actual-mount-outside-project"
				}) {
					t.Fatalf("expected refusal after start: %+v", result)
				}
				for _, marker := range []string{"down-called", "removed"} {
					if _, err := os.Stat(filepath.Join(p.Dir, marker)); err != nil {
						t.Fatalf("missing rollback marker %s: %v", marker, err)
					}
				}
			} else if result.Status != "ok" {
				t.Fatalf("unexpected start result %+v", result)
			} else {
				p.AllowReset = true
				result = protocol.Result{Status: "ok"}
				a.Action(t.Context(), p, protocol.Request{Action: "reset-data",
					Args: json.RawMessage(`{"confirm":"reset-data:example"}`)}, &result)
				data, err := os.ReadFile(filepath.Join(p.Dir, "reset-volumes"))
				if result.Status != "ok" || err != nil || string(data) != "example-data\n" {
					t.Fatalf("reset should remove only the declared dashed volume: %q, %v; result: %+v", data, err, result)
				}
			}
			result = protocol.Result{Status: "ok"}
			a.prune(t.Context(), p, &result)
			if !strings.Contains(result.Output, "cleanup skipped") {
				t.Fatalf("unlabeled result: %+v", result)
			}
			if _, err := os.Stat(filepath.Join(p.Dir, "pruned")); !os.IsNotExist(err) {
				t.Fatal("unlabeled cleanup attempted")
			}
			testWrite(t, filepath.Join(p.Dir, "labeled"), "", 0600)
			a.prune(t.Context(), p, &result)
			data, err := os.ReadFile(filepath.Join(p.Dir, "pruned"))
			if err != nil || strings.TrimSpace(string(data)) != id {
				t.Fatalf("labeled image wasn't removed: %q, %v", data, err)
			}
		})
	}
}

func TestLaunchWithBuildsDisabled(t *testing.T) {
	tests := []struct {
		name        string
		provider    string
		image       string
		cachedImage string
		action      string
		build       bool
		missing     bool
		wantRule    string
	}{
		{name: "explicit cached image", image: "example-app:dev", cachedImage: "example-app:dev", action: "up"},
		{name: "Docker Compose default", cachedImage: "example-app", action: "up"},
		{name: "podman-compose default", provider: "podman-compose", cachedImage: "example_app", action: "up"},
		{name: "missing cache", cachedImage: "example-app", action: "up", missing: true, wantRule: "local-image-unavailable"},
		{name: "explicit build", action: "up", build: true, wantRule: "build-not-authorized"},
		{name: "rebuild", action: "rebuild", wantRule: "build-not-authorized"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, p := testApp(t)
			p.Images = []string{"build:local"}
			model := "name: example\nservices:\n  app:\n    build: .\n    pull_policy: build\n"
			if tc.image != "" {
				model += fmt.Sprintf("    image: %q\n", tc.image)
			}
			jsonModel, err := compose.ParseModel([]byte(model))
			if err != nil {
				t.Fatal(err)
			}
			rendered, err := json.Marshal(jsonModel)
			if err != nil {
				t.Fatal(err)
			}
			testWrite(t, filepath.Join(p.Dir, "compose.yaml"), string(rendered), 0600)
			testWrite(t, filepath.Join(p.Dir, "Dockerfile"), "FROM scratch\n", 0600)
			testWrite(t, filepath.Join(p.Dir, "running"), "", 0600)
			if !tc.missing {
				testWrite(t, filepath.Join(p.Dir, "cache"), tc.cachedImage+"\n", 0600)
			}
			id := strings.Repeat("a", 64)
			enginePath, providerPath := filepath.Join(t.TempDir(), "engine"), filepath.Join(t.TempDir(), "provider")
			inspect := fmt.Sprintf(`[{"Id":%q,"Config":{"Labels":{"com.docker.compose.project":"example","com.docker.compose.service":"app"}},"State":{"Running":true},"HostConfig":{"Privileged":false,"Memory":134217728,"NanoCpus":1000000000}}]`, id)
			testWrite(t, enginePath, fmt.Sprintf(`#!/bin/sh
case "$1 $2" in
  'image inspect') printf '%%s\n' "$3" > inspected; [ -f cache ] && [ "$3" = "$(cat cache)" ];;
  'ps -aq') if [ -f running ]; then printf '%%s\n' '%s'; fi;;
  'ps -a'|'network ls') exit 0;;
  'container inspect') printf '%%s\n' '%s';;
  'container rm') : > removed; /bin/rm -f running;;
  *) exit 99;;
esac
`, id, inspect), 0700)
			testWrite(t, providerPath, `#!/bin/sh
while [ "$#" -gt 0 ]; do
 case "$1" in
   -f) file="$2"; shift;;
   config) /bin/cat "$file"; exit;;
   up)
     case " $* " in *" --no-build "*) ;; *) exit 99;; esac
     /bin/cp "$file" started.yaml
     : > running
     exit;;
 esac
 shift
done
exit 99
`, 0700)
			a.Engine.Settings.Engine = enginePath
			a.Engine.Settings.Compose = []string{providerPath}
			if tc.provider != "" {
				a.Engine.Provider = tc.provider
			}
			seedComposeBaseline(t, a, &p)
			args := fmt.Sprintf(`{"commit":%q,"build":%t}`, id[:40], tc.build)
			if tc.action == "rebuild" {
				args = fmt.Sprintf(`{"commit":%q,"service":"app"}`, id[:40])
			}
			result := protocol.Result{Status: "ok"}
			a.Action(t.Context(), p, protocol.Request{Action: tc.action, Args: json.RawMessage(args)}, &result)
			if tc.wantRule != "" {
				if result.Status != "refused" || len(result.Refusals) != 1 || result.Refusals[0].Rule != tc.wantRule {
					t.Fatalf("expected refusal %q, got %+v", tc.wantRule, result)
				}
				if _, err := os.Stat(filepath.Join(p.Dir, "removed")); !os.IsNotExist(err) {
					t.Fatalf("request changed the running stack (%v)", err)
				}
				if !tc.missing {
					if _, err := os.Stat(filepath.Join(p.Dir, "inspected")); !os.IsNotExist(err) {
						t.Fatalf("explicit build request reached the engine (%v)", err)
					}
				}
				return
			}
			if result.Status != "ok" {
				t.Fatalf("expected cached image to start, got %+v", result)
			}
			started, err := os.ReadFile(filepath.Join(p.Dir, "started.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			replay, err := compose.ParseModel(started)
			if err != nil {
				t.Fatal(err)
			}
			service := check.Object(check.Object(replay["services"])["app"])
			if service["image"] != tc.cachedImage || service["pull_policy"] != "never" || service["build"] != nil {
				t.Fatalf("expected a local image only, got %+v", service)
			}
		})
	}
}
