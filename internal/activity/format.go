// Package activity formats human-readable request activity.
package activity

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/term"
	"stackbridge/internal/protocol"
)

const Indent = "                     "

func Text(event map[string]any, key string) string {
	text, _ := event[key].(string)
	return protocol.Clean(text)
}

func Time(event map[string]any) string {
	switch stamp := event["time"].(type) {
	case time.Time:
		return stamp.Local().Format(time.DateTime)
	case string:
		if date, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
			return date.Local().Format(time.DateTime)
		}
		return protocol.Clean(stamp)
	}
	return ""
}

func Subject(event map[string]any) string {
	project, action := Text(event, "project"), Text(event, "action")
	if project == "" {
		project = "host"
	}
	if action != "" {
		return fmt.Sprintf("%s · %.64s", project, action)
	}
	return project
}

func Heading(out io.Writer, event map[string]any, icon string) string {
	return Time(event) + "  " + Paint(out, icon, "36") + " " + Subject(event)
}

func Arguments(event map[string]any) string {
	args, _ := event["args"].(map[string]any)
	var lines []string
	for _, key := range slices.Sorted(maps.Keys(args)) {
		var detail string
		switch value := args[key].(type) {
		case string:
			detail = value
			if (key == "commit" || key == "id") && len(detail) > 12 {
				detail = detail[:12]
			}
		default:
			encoded, _ := json.Marshal(value)
			detail = string(encoded)
		}
		if name, size := utf8.DecodeRuneInString(key); size > 0 {
			label := string(unicode.ToUpper(name)) + protocol.Clean(key[size:])
			if key == "id" {
				label = "Launch ID"
			}
			lines = append(lines, Indent+label+": "+protocol.Clean(detail))
		}
	}
	for _, field := range []string{"engine", "compose"} {
		if value := Text(event, field); value != "" {
			lines = append(lines, Indent+strings.ToUpper(field[:1])+field[1:]+": "+value)
		}
	}
	return strings.Join(lines, "\n")
}

func Progress(out io.Writer, step string) string {
	return Paint(out, "↻", "36") + " " + protocol.Clean(step)
}

func Outcome(out io.Writer, event map[string]any, legacyRefusal string) string {
	label, tone := "✗ Error", "31"
	switch Text(event, "status") {
	case "ok":
		label, tone = "✓ OK", "32"
	case "needs_approval":
		label, tone = "⚠ Needs approval", "33"
	case "refused":
		label = "✗ Refused"
	case "timeout":
		label = "✗ Timed out"
	}
	text := Paint(out, label, tone)
	var duration time.Duration
	switch ms := event["duration_ms"].(type) {
	case int64:
		duration = time.Duration(ms) * time.Millisecond
	case float64:
		duration = time.Duration(ms) * time.Millisecond
	default:
		duration = -1
	}
	if duration >= 0 {
		if duration >= time.Minute {
			duration = duration.Round(time.Second)
		}
		text += " · " + duration.String()
	}
	summary := Text(event, "human_summary")
	if summary == "" {
		summary = Text(event, "summary")
	}
	if summary == "" {
		summary = legacyRefusal
	}
	if summary == "" {
		if running, ok := event["running"].(float64); ok {
			summary = fmt.Sprintf("%g running · %v not running", running, event["other"])
		}
	}
	if summary != "" {
		text += " — " + summary
	}
	return text
}

func Paint(out io.Writer, label, tone string) string {
	label = protocol.Clean(label)
	if terminal, ok := out.(*os.File); ok && term.IsTerminal(int(terminal.Fd())) && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb" {
		return "\x1b[1;" + tone + "m" + label + "\x1b[0m"
	}
	return label
}
