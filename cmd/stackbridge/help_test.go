package main

import (
	"bytes"
	"strings"
	"testing"

	"stackbridge"
	"stackbridge/internal/protocol"
)

func TestAgentHelpNeedsNoConfiguration(t *testing.T) {
	t.Setenv("STACKBRIDGE_ROOT", "invalid-relative-path")
	t.Setenv(protocol.ExchangeInboxEnv, "")
	for _, args := range [][]string{nil, {"--help"}, {"--version"}, {"request", "--help"}, {"agent-help"}, {"setup", "--help"}, {"paths", "--help"}} {
		var output bytes.Buffer
		if code, err := run(t.Context(), args, nil, &output); code != 0 || err != nil {
			t.Fatalf("%v: exit %d: %v", args, code, err)
		}
		switch {
		case len(args) == 1 && args[0] == "--version":
			if output.String() != "stackbridge "+version+"\n" {
				t.Fatalf("incorrect version output: %s", &output)
			}
		case len(args) == 0 || args[0] == "--help":
			start := strings.Index(output.String(), "stackbridge request <project> <action>")
			host := strings.Index(output.String(), "Host commands")
			if start < 0 || host <= start || !strings.Contains(output.String(), "stackbridge agent-help") {
				t.Fatalf("agent workflow not prominent in CLI help:\n%s", &output)
			}
		case args[0] == "request":
			if !strings.Contains(output.String(), "Usage: stackbridge request") ||
				!strings.Contains(output.String(), stackbridge.AgentGuide()) {
				t.Fatalf("request help missing built-in guide:\n%s", &output)
			}
		case args[0] == "agent-help":
			if output.String() != stackbridge.AgentGuide() || !strings.Contains(output.String(), "needs_approval") {
				t.Fatalf("incorrect agent guide:\n%s", &output)
			}
		case args[0] == "setup":
			if !strings.Contains(output.String(), "Options:") || !strings.Contains(output.String(), "--discover") ||
				!strings.Contains(output.String(), "--apply") {
				t.Fatalf("setup options missing from help:\n%s", &output)
			}
		}
	}
}
