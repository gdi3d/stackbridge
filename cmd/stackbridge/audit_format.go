package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"stackbridge/internal/activity"
	"stackbridge/internal/protocol"
)

func formatAudit(event map[string]any, verbose bool, out io.Writer) string {
	name, _ := event["event"].(string)
	project, _ := event["project"].(string)
	stamp, _ := event["time"].(string)
	if date, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
		stamp = date.Local().Format(time.DateTime)
	}
	if project == "" {
		project = "host"
	}
	action, _ := event["action"].(string)
	id, _ := event["id"].(string)
	label, detail, tone := "", "", "36"
	switch name {
	case "request":
		label, detail = "Request", action
		args, _ := event["args"].(map[string]any)
		for _, key := range slices.Sorted(maps.Keys(args)) {
			value, _ := json.Marshal(args[key])
			detail += fmt.Sprintf("  %s=%s", key, value)
		}
		if id != "" {
			detail += "  (" + id + ")"
		}
	case "progress":
		label = "Progress"
		detail, _ = event["step"].(string)
	case "result":
		status, _ := event["status"].(string)
		switch status {
		case "ok":
			label, tone = "OK", "32"
		case "needs_approval":
			label, tone = "Needs approval", "33"
		default:
			label, tone = status, "31"
		}
		detail = action
		if ms, ok := event["duration_ms"].(float64); ok {
			detail += " in " + (time.Duration(ms) * time.Millisecond).String()
		}
		if running, ok := event["running"].(float64); ok {
			detail += fmt.Sprintf(" · %g running · %v not running", running, event["other"])
		}
	case "refusal":
		label, tone = "Refused", "31"
		entries, _ := event["refusals"].([]any)
		var details []string
		for _, entry := range entries {
			fields, _ := entry.(map[string]any)
			rule, _ := fields["rule"].(string)
			if rule != "" && !slices.Contains(details, rule) {
				details = append(details, rule)
			}
		}
		detail = strings.Join(details, ", ")
	case "proposal-created":
		label, tone = "Review", "33"
		detail = fmt.Sprintf("%v · %v", event["kind"], event["proposal_id"])
	case "review-decision":
		label = "Review decision"
		detail = fmt.Sprintf("%v · %v", event["decision"], event["proposal_id"])
	case "startup":
		label, tone = "Listening", "32"
		detail = fmt.Sprintf("%v · %v", event["engine"], event["provider"])
	case "command-start", "command":
		if !verbose {
			return ""
		}
		label = "Exec"
		args, _ := event["argv"].([]any)
		var argv []string
		for _, arg := range args {
			if value, ok := arg.(string); ok {
				argv = append(argv, fmt.Sprintf("%q", value))
			}
		}
		detail = strings.Join(argv, " ")
		if name == "command" {
			detail += fmt.Sprintf(" · exit %v · %vms", event["exit_code"], event["duration_ms"])
		}
	default:
		if !verbose {
			return ""
		}
		label = name
		data, _ := json.Marshal(event)
		detail = string(data)
	}
	return fmt.Sprintf("%s  %s  %s", protocol.Clean(stamp), activity.Paint(out, fmt.Sprintf("%-14s", label), tone),
		protocol.Clean(project+" · "+detail))
}
