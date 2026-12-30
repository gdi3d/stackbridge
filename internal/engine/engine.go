// Package engine exposes project-scoped engine lookups and inspect projections.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"stackbridge/internal/check"
	"stackbridge/internal/compose"
	"stackbridge/internal/config"
	"stackbridge/internal/protocol"
)

var objectID = regexp.MustCompile(`^(?:sha256:)?[0-9a-f]{12,64}$`)
var projectLabels = []string{"com.docker.compose.project", "io.podman.compose.project"}

func label(labels check.Model, suffix string) string {
	for _, prefix := range []string{"com.docker.compose.", "io.podman.compose."} {
		if value := check.Text(labels[prefix+suffix]); value != "" {
			return value
		}
	}
	return ""
}

func Owned(labels check.Model, project string) bool {
	match := false
	for _, key := range projectLabels {
		if value := check.Text(labels[key]); value != "" {
			if value != project {
				return false
			}
			match = true
		}
	}
	return match
}

type Engine struct{ compose.Runner }

type Container struct {
	ID, Name, Service, Image, ImageID string
	info                              check.Model
}

// RemovalOrder puts Podman dependents before their dependencies. Only the
// already selected project containers can appear in the result.
func RemovalOrder(containers []Container) []Container {
	byID := make(map[string]Container, len(containers))
	for _, container := range containers {
		byID[container.ID] = container
	}
	seen := make(map[string]bool, len(containers))
	order := make([]Container, 0, len(containers))
	var visit func(Container)
	visit = func(container Container) {
		if seen[container.ID] {
			return
		}
		seen[container.ID] = true
		for _, id := range check.Strings(container.info["Dependencies"]) {
			if dependency, found := byID[id]; found {
				visit(dependency)
			}
		}
		order = append(order, container)
	}
	for i := len(containers) - 1; i >= 0; i-- {
		visit(containers[i])
	}
	slices.Reverse(order)
	return order
}

func (e Engine) Containers(ctx context.Context, p config.Project) ([]Container, error) {
	var ids []string
	for _, key := range projectLabels {
		out, err := e.Engine(ctx, p, "ps", "-aq", "--no-trunc", "--filter", "label="+key+"="+p.Name)
		if err != nil || out.Truncated {
			return nil, fmt.Errorf("list project containers failed (exit %d)", out.Code)
		}
		for _, id := range strings.Fields(out.Stdout) {
			if !objectID.MatchString(id) {
				return nil, errors.New("invalid container identifier returned by engine")
			}
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	slices.Sort(ids)
	var containers []Container
	for offset := 0; offset < len(ids); offset += 64 {
		batch := ids[offset:min(offset+64, len(ids))]
		out, err := e.Inspect(ctx, p, append([]string{"container", "inspect"}, batch...)...)
		var infos []check.Model
		if err != nil || out.Truncated || json.Unmarshal([]byte(out.Stdout), &infos) != nil || len(infos) != len(batch) {
			return nil, errors.New("failed to inspect project containers")
		}
		for _, info := range infos {
			cfg := check.Object(info["Config"])
			labels := check.Object(cfg["Labels"])
			id := check.Text(info["Id"])
			if id == "" {
				id = check.Text(info["ID"])
			}
			if !slices.Contains(batch, id) || !Owned(labels, p.Name) {
				return nil, errors.New("engine returned an unexpected container or project label")
			}
			image := check.Text(cfg["Image"])
			if image == "" {
				image = check.Text(info["ImageName"])
			}
			containers = append(containers, Container{
				ID: id, Name: strings.TrimPrefix(check.Text(info["Name"]), "/"), Service: label(labels, "service"),
				Image: image, ImageID: check.Text(info["Image"]), info: info,
			})
		}
	}
	return containers, nil
}

func (c Container) Running() bool { return check.Object(c.info["State"])["Running"] == true }

func (c Container) Health() check.Model {
	state := check.Object(c.info["State"])
	health := check.Object(state["Health"])
	if health == nil {
		health = check.Object(state["Healthcheck"])
	}
	result := check.Model{"service": c.Service, "name": c.Name, "image": c.Image, "image_id": c.ImageID,
		"status": state["Status"], "exit_code": state["ExitCode"], "oom_killed": state["OOMKilled"],
		"started_at": state["StartedAt"], "finished_at": state["FinishedAt"], "restart_count": c.info["RestartCount"]}
	if health != nil {
		logs := check.List(health["Log"])
		var last []check.Model
		for _, value := range logs[max(0, len(logs)-5):] {
			log := check.Object(value)
			last = append(last, check.Model{"start": log["Start"], "end": log["End"], "exit_code": log["ExitCode"], "output": log["Output"]})
		}
		result["health"] = health["Status"]
		result["health_checks"] = last
	}
	return result
}

func (c Container) Status() check.Model {
	health := c.Health()
	status := check.Model{"service": c.Service, "name": c.Name, "image": c.Image, "state": health["status"],
		"health": health["health"], "restart_count": health["restart_count"], "published_ports": c.ports()}
	if started, err := time.Parse(time.RFC3339Nano, check.Text(health["started_at"])); err == nil && c.Running() && !started.IsZero() {
		status["uptime_seconds"] = int64(time.Since(started).Seconds())
	}
	return status
}

func (c Container) ports() check.Model {
	net := check.Object(c.info["NetworkSettings"])
	return check.Object(net["Ports"])
}

func number(value any) int64 {
	if v, ok := value.(float64); ok {
		return int64(v)
	}
	n, _ := strconv.ParseInt(check.Text(value), 10, 64)
	return n
}

func (c Container) Verify(p config.Project) []protocol.Refusal {
	var result []protocol.Refusal
	add := func(rule, detail string) {
		result = append(result, protocol.Refusal{Rule: rule, Service: c.Service, Detail: c.Name + ": " + detail})
	}
	host := check.Object(c.info["HostConfig"])
	if host == nil || host["Privileged"] != false {
		add("actual-privileged", "expected an unprivileged container")
	}
	for _, field := range []string{"NetworkMode", "PidMode", "IpcMode", "UTSMode", "UsernsMode", "CgroupnsMode", "CgroupMode"} {
		mode := check.Text(host[field])
		if mode == "host" {
			add("actual-host-namespace", field)
		}
	}
	for _, value := range check.List(c.info["Mounts"]) {
		mount := check.Object(value)
		if check.Text(mount["Type"]) != "bind" {
			continue
		}
		source := check.Text(mount["Source"])
		_, readOnly, rule := check.BindPath(p, c.Service, source, check.Text(mount["Destination"]), mount["RW"] == false)
		if rule != "" {
			add("actual-mount-"+rule, source)
		} else if readOnly && mount["RW"] != false {
			add("actual-mount-read-only", source)
		}
	}
	if p.Ports == "localhost-only" {
		for _, ports := range []check.Model{c.ports(), check.Object(host["PortBindings"])} {
			for port, bindings := range ports {
				target, transport, _ := strings.Cut(port, "/")
				for _, value := range check.List(bindings) {
					binding := check.Object(value)
					ip := check.Text(binding["HostIp"])
					if ip == "" {
						ip = check.Text(binding["HostIP"])
					}
					if !check.PortAllowed(p, c.Service, ip, check.Text(binding["HostPort"]), target, transport, true) {
						add("actual-port-not-localhost", ip+" for "+port)
					}
				}
			}
		}
	}
	mem := number(host["Memory"])
	if mem <= 0 || mem > check.Memory(p.Limits.Memory) {
		add("actual-memory-limit", fmt.Sprint(mem))
	}
	cpu := float64(number(host["NanoCpus"])) / 1e9
	if cpu == 0 {
		if period := number(host["CpuPeriod"]); period > 0 {
			cpu = float64(number(host["CpuQuota"])) / float64(period)
		}
	}
	if cpu <= 0 || cpu > p.Limits.CPUs+1e-8 {
		add("actual-cpu-limit", fmt.Sprint(cpu))
	}
	return result
}

func VerifyNamespaces(containers []Container) []protocol.Refusal {
	var results []protocol.Refusal
	for _, container := range containers {
		host := check.Object(container.info["HostConfig"])
		for _, field := range []string{"NetworkMode", "PidMode", "IpcMode", "UTSMode", "UsernsMode", "CgroupnsMode", "CgroupMode"} {
			mode := check.Text(host[field])
			if target, ok := strings.CutPrefix(mode, "container:"); ok && !slices.ContainsFunc(containers, func(c Container) bool {
				return target != "" && (c.Name == target || c.ID == target || objectID.MatchString(target) && strings.HasPrefix(c.ID, target))
			}) {
				results = append(results, protocol.Refusal{Rule: "actual-foreign-namespace", Service: container.Service, Detail: field})
			}
		}
	}
	return results
}

func (e Engine) Labelled(ctx context.Context, p config.Project, kind string) ([]string, error) {
	var items []string
	for _, key := range projectLabels {
		args := []string{kind, "ls", "--filter", "label=" + key + "=" + p.Name}
		if kind == "image" {
			args = append(args, "-q", "--no-trunc", "--filter", "dangling=true")
		} else {
			args = append(args, "--format", "{{.Name}}")
		}
		out, err := e.Engine(ctx, p, args...)
		if err != nil || out.Truncated {
			return nil, errors.New("could not list project " + kind + "s")
		}
		for _, item := range strings.Fields(out.Stdout) {
			if kind == "image" && !objectID.MatchString(item) || kind != "image" && !protocol.Name.MatchString(item) {
				return nil, errors.New("engine returned an invalid " + kind + " ID")
			}
			if !slices.Contains(items, item) {
				items = append(items, item)
			}
		}
	}
	slices.Sort(items)
	return items, nil
}

// CheckNames protects providers that address their resources by name. A
// matching prefix alone does not establish that a resource belongs to us.
func (e Engine) CheckNames(ctx context.Context, p config.Project, model check.Model) error {
	if e.Provider == "podman-compose" {
		containers, err := e.Containers(ctx, p)
		if err != nil {
			return err
		}
		out, err := e.Engine(ctx, p, "ps", "-a", "--format", "{{.Names}}")
		if err != nil || out.Truncated {
			return errors.New("could not check existing container names")
		}
		for _, name := range strings.Fields(out.Stdout) {
			if (strings.HasPrefix(name, p.Name+"_") || strings.HasPrefix(name, p.Name+"-")) &&
				!slices.ContainsFunc(containers, func(c Container) bool { return c.Name == name }) {
				return errors.New("a container name reserved for this project is already used by another stack")
			}
		}
	}
	for _, kind := range []string{"volume", "network"} {
		resources := check.Object(model[kind+"s"])
		if len(resources) == 0 {
			continue
		}
		out, err := e.Engine(ctx, p, kind, "ls", "--format", "{{.Name}}")
		if err != nil || out.Truncated {
			return errors.New("could not check existing " + kind + " names")
		}
		existing := strings.Fields(out.Stdout)
		owned, err := e.Labelled(ctx, p, kind)
		if err != nil {
			return err
		}
		for key, value := range resources {
			item := check.Object(value)
			if item["external"] == true {
				continue
			}
			name := check.Text(item["name"])
			if name == "" {
				name = p.Name + "_" + key
			}
			if slices.Contains(existing, name) && !slices.Contains(owned, name) {
				return fmt.Errorf("%s %q exists without the project label", kind, name)
			}
		}
	}
	return nil
}
