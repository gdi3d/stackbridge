package helper

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"stackbridge/internal/protocol"
)

func TestComposeReviewDecision(t *testing.T) {
	a, p := testApp(t)
	provider := filepath.Join(t.TempDir(), "compose")
	testWrite(t, provider, "#!/bin/sh\ncase \" $* \" in *' config '*) cat compose.yaml;; *) touch unexpected-engine-action; exit 99;; esac\n", 0700)
	a.Engine.Settings.Compose = []string{provider}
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
	ctx := t.Context()
	setCompose := func(secret string) {
		testWrite(t, filepath.Join(p.Dir, "compose.yaml"),
			fmt.Sprintf(`{"name":"example","services":{"app":{"image":"alpine:3.22"},"worker":{"image":"busybox:1.37","environment":{"TOKEN":%q}}}}`, secret), 0600)
	}
	request := func(action string, args json.RawMessage) protocol.Result {
		t.Helper()
		project, err := a.Config.Project(p.Name)
		if err != nil {
			t.Fatal(err)
		}
		req := protocol.Request{ID: protocol.RandomID(), Action: action, Project: p.Name, Args: args}
		result := newResult(req)
		result.Status = "ok"
		a.Action(ctx, project, req, &result)
		return result
	}
	review := func(result protocol.Result, answer string, beforeApply func()) (protocol.Result, string) {
		t.Helper()
		if result.Status != "needs_approval" {
			t.Fatalf("expected approval: %+v", result)
		}
		proposals, err := a.proposals()
		if err != nil {
			t.Fatal(err)
		}
		proposal := proposals[len(proposals)-1]
		if proposal.Request.ID != result.ID || proposal.Compose == nil {
			t.Fatalf("unexpected proposal: %+v", proposal)
		}
		var output bytes.Buffer
		if err := a.promptComposeReview(bufio.NewScanner(strings.NewReader(answer+"\n")), &output, proposal); err != nil {
			t.Fatal(err)
		}
		beforeApply()
		if err := a.processDecisions(ctx, results); err != nil {
			t.Fatal(err)
		}
		data, err := results.Read(result.ID+".json", 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		var decision protocol.Result
		if err := json.Unmarshal(data, &decision); err != nil {
			t.Fatal(err)
		}
		return decision, output.String()
	}

	empty := json.RawMessage(`{}`)
	if result, _ := review(request("check", empty), "a", func() {}); result.Status != "ok" {
		t.Fatalf("first baseline: %+v", result)
	}

	setCompose("private-value")
	launch := json.RawMessage(fmt.Sprintf(`{"service":"worker","commit":%q}`, strings.Repeat("a", 40)))
	pending := request("start", launch)
	if duplicate := request("check", empty); duplicate.Status != "refused" || duplicate.Refusals[0].Rule != "compose-review-pending" {
		t.Fatalf("duplicate request: %+v", duplicate)
	}
	result, display := review(pending, "a", func() { setCompose("changed-again") })
	if result.Status != "refused" || result.Refusals[0].Rule != "compose-review-stale" {
		t.Fatalf("stale approval: %+v", result)
	}
	if !strings.Contains(display, "⚠ Request to add a new service: worker · example") ||
		!strings.Contains(display, "+ services.worker") || strings.Contains(display, "private-value") {
		t.Fatalf("incorrect review display: %s", display)
	}
	if result, _ := review(request("check", empty), "r", func() {}); result.Status != "refused" || result.Refusals[0].Rule != "denied-by-developer" {
		t.Fatalf("rejection: %+v", result)
	}
	if result, _ := review(request("check", empty), "a", func() {}); result.Status != "ok" {
		t.Fatalf("approval: %+v", result)
	}
	if result := request("check", empty); result.Status != "ok" {
		t.Fatalf("approved version should pass: %+v", result)
	}
	approved, err := a.Config.Approvals(p.Name)
	if err != nil || len(approved.Services) != 1 || approved.Services[0] != "worker" ||
		len(approved.Images) != 1 || approved.Images[0] != "docker.io/library/busybox:1.37" {
		t.Fatalf("stored approvals: %+v (%v)", approved, err)
	}
	if _, err := os.Stat(filepath.Join(p.Dir, "unexpected-engine-action")); !os.IsNotExist(err) {
		t.Fatalf("approval attempted a non-render command: %v", err)
	}
	testWrite(t, filepath.Join(p.Dir, "compose.yaml"),
		`{"name":"example","services":{"app":{"image":"alpine:3.22"}}}`, 0600)
	if result, display := review(request("check", empty), "a", func() {}); result.Status != "ok" ||
		!strings.Contains(display, "⚠ Request to remove a service: worker · example") ||
		!strings.Contains(display, "- services.worker") {
		t.Fatalf("service removal: %+v, %s", result, display)
	}
	testWrite(t, filepath.Join(p.Dir, "compose.yaml"),
		`{"name":"example","services":{"app":{"image":"alpine:3.22","ports":["14321:14321"]}}}`, 0600)
	if result, display := review(request("check", empty), "a\na", func() {}); result.Status != "ok" ||
		!strings.Contains(display, "⚠ DANGER") || !strings.Contains(display, "*:14321:14321/tcp") {
		t.Fatalf("scoped port exception not approved: %+v, %s", result, display)
	}
	p, err = a.Config.Project(p.Name)
	if err != nil || len(p.Allow.PublishedPorts["app"]) != 1 {
		t.Fatalf("stored port exception missing: %+v (%v)", p.Allow, err)
	}
	testWrite(t, filepath.Join(p.Dir, "compose.yaml"),
		`{"name":"example","services":{"app":{"image":"alpine:3.22","privileged":true}}}`, 0600)
	if result := request("check", empty); result.Status != "refused" {
		t.Fatalf("an unsupported permission must remain refused: %+v", result)
	}
}
