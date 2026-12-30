package stackbridge

import _ "embed"

//go:embed AGENT.md
var agentGuide string

// AgentGuide returns the same instructions shipped in AGENT.md.
func AgentGuide() string {
	return agentGuide
}
