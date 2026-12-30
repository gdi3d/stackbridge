package helper

import (
	"fmt"
	"slices"
	"strings"

	"stackbridge/internal/check"
	"stackbridge/internal/engine"
	"stackbridge/internal/protocol"
)

func oneShotServices(services check.Model) []string {
	var names []string
	for _, service := range services {
		for name, dependency := range check.Object(check.Object(service)["depends_on"]) {
			if check.Object(dependency)["condition"] == "service_completed_successfully" && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	slices.Sort(names)
	return names
}

func containerSummary(containers []engine.Container, oneShots []string) string {
	if len(containers) == 0 {
		return "No containers found"
	}
	var running, completed, cleanExits, stopped int
	for _, container := range containers {
		health := container.Health()
		switch {
		case health["status"] == "running":
			running++
		case (health["status"] == "exited" || health["status"] == "stopped") && health["exit_code"] == float64(0) && health["oom_killed"] != true:
			if slices.Contains(oneShots, container.Service) {
				completed++
			} else {
				cleanExits++
			}
		default:
			stopped++
		}
	}
	parts := []string{fmt.Sprintf("%d running", running)}
	if completed > 0 {
		parts = append(parts, fmt.Sprintf("%d completed", completed))
	}
	if cleanExits > 0 {
		parts = append(parts, fmt.Sprintf("%d exited cleanly", cleanExits))
	}
	if stopped > 0 {
		parts = append(parts, fmt.Sprintf("%d not running", stopped))
	}
	return strings.Join(parts, " · ")
}

func healthSummary(rows []check.Model) string {
	if len(rows) == 0 {
		return "No containers found"
	}
	var healthy, unhealthy, starting int
	for _, row := range rows {
		switch row["health"] {
		case "healthy":
			healthy++
		case "unhealthy":
			unhealthy++
		case "starting":
			starting++
		}
	}
	if healthy+unhealthy+starting == 0 {
		return "No health check results"
	}
	parts := []string{fmt.Sprintf("%d healthy", healthy)}
	if unhealthy > 0 {
		parts = append(parts, fmt.Sprintf("%d unhealthy", unhealthy))
	}
	if starting > 0 {
		parts = append(parts, fmt.Sprintf("%d starting", starting))
	}
	return strings.Join(parts, " · ")
}

func humanOutcomeSummary(result protocol.Result) string {
	if result.Status != "ok" {
		return ""
	}
	if result.ActivitySummary != "" {
		return result.ActivitySummary
	}
	switch result.Action {
	case "health":
		if rows, ok := result.Data.([]check.Model); ok {
			return healthSummary(rows)
		}
	case "logs", "build-logs":
		if output := strings.TrimRight(result.Output, "\n"); output != "" {
			lines := strings.Count(output, "\n") + 1
			if lines == 1 {
				return "1 line returned"
			}
			return fmt.Sprintf("%d lines returned", lines)
		}
		return "No log lines returned"
	case "down":
		return "Stack stopped"
	}
	return ""
}
