// Package check validates and rewrites a rendered Compose model.
package check

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"stackbridge/internal/config"
	"stackbridge/internal/protocol"
)

type Model = map[string]any

func Object(value any) Model {
	object, _ := value.(map[string]any)
	return object
}

func List(value any) []any {
	list, _ := value.([]any)
	return list
}

func Text(value any) string {
	switch v := value.(type) {
	case string, int, int64, uint64, float64:
		return fmt.Sprint(v)
	default:
		return ""
	}
}

func Keys(value Model) []string { return slices.Sorted(maps.Keys(value)) }

// CloneModel keeps the original render intact for repeated validation.
func CloneModel(model Model) Model {
	cloned := make(Model, len(model))
	for key, item := range model {
		cloned[key] = cloneValue(item)
	}
	return cloned
}

func cloneValue(value any) any {
	switch value := value.(type) {
	case Model:
		return CloneModel(value)
	case []any:
		cloned := make([]any, len(value))
		for i, item := range value {
			cloned[i] = cloneValue(item)
		}
		return cloned
	default:
		return value
	}
}

func Memory(value string) int64 {
	memory, _ := config.Bytes(value)
	return memory
}

func Strings(value any) []string {
	var out []string
	for _, entry := range List(value) {
		out = append(out, Text(entry))
	}
	return out
}

var imageSyntax = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/-]*(?::[A-Za-z0-9_][A-Za-z0-9_.-]*)?(?:@[a-z0-9_+.:-]+)?$`)
var imagePatternSyntax = regexp.MustCompile(`^[A-Za-z0-9*][A-Za-z0-9._:/@+*-]*$`)

func Image(value string) string {
	if value == "" || value == "build:local" {
		return value
	}
	first, tail, hasSlash := strings.Cut(value, "/")
	if !hasSlash || (!strings.ContainsAny(first, ".:") && first != "localhost") {
		value = "docker.io/" + value
	}
	value = strings.Replace(value, "index.docker.io/", "docker.io/", 1)
	if rest, ok := strings.CutPrefix(value, "docker.io/"); ok && !strings.Contains(rest, "/") {
		value = "docker.io/library/" + rest
	}
	if hasSlash && tail == "" {
		return ""
	}
	if !strings.Contains(value[strings.LastIndex(value, "/")+1:], ":") && !strings.Contains(value, "@") {
		value += ":latest"
	}
	return value
}

func ValidImage(value string) bool {
	return value != "build:local" && imageSyntax.MatchString(value) && !strings.Contains(value, "//") &&
		!strings.Contains(value, "..") && !strings.HasSuffix(value, "/")
}

func ValidPattern(value string) bool {
	if value == "build:local" {
		return true
	}
	if strings.Contains(value, "*") {
		return len(value) <= 512 && imagePatternSyntax.MatchString(value) && !strings.Contains(value, "//")
	}
	return ValidImage(value)
}

func ApprovedPattern(value string) string {
	if strings.Contains(value, "*") {
		return value
	}
	return Image(value)
}

func Matches(pattern, value string) bool {
	if value == "build:local" || pattern == "build:local" {
		return pattern == value
	}
	if pattern != "*" && !strings.HasPrefix(pattern, "*") {
		hasWildcard := strings.Contains(pattern, "*")
		hasTag := strings.Contains(pattern[strings.LastIndex(pattern, "/")+1:], ":")
		pattern = Image(pattern)
		if hasWildcard && !hasTag && !strings.Contains(pattern, "@") {
			pattern = strings.TrimSuffix(pattern, ":latest")
		}
	}
	parts := strings.Split(pattern, "*")
	for i := range parts {
		parts[i] = regexp.QuoteMeta(parts[i])
	}
	matches, _ := regexp.MatchString("^"+strings.Join(parts, ".*")+"$", value)
	return matches
}

type Validator struct {
	Project    config.Project
	Refusals   []protocol.Refusal
	exceptions map[protocol.Refusal]Exception
}

func (v *Validator) refuse(service, rule, detail string) {
	v.Refusals = append(v.Refusals, protocol.Refusal{Rule: rule, Service: service, Detail: detail})
}

func (v *Validator) keys(service string, object Model, allowed string) {
	for _, key := range Keys(object) {
		switch {
		case strings.HasPrefix(strings.ToLower(key), "x-podman"):
			v.refuse(service, "x-podman", key)
		case !strings.HasPrefix(key, "x-") && !strings.Contains(" "+allowed+" ", " "+key+" "):
			v.refuse(service, "unknown-key", key)
		}
	}
}

// Path validates the shape and current target of a live project path. It
// cannot pin what the engine will later open (see the v1 threat model).
func Path(project config.Project, path string, bind bool) (string, bool, string) {
	return resolvePath(project, path, bind, false)
}

func resolvePath(project config.Project, path string, bind, approvedBind bool) (string, bool, string) {
	if path == "" || strings.HasPrefix(path, "~") || strings.ContainsRune(path, 0) {
		return "", false, "invalid-path"
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(project.Dir, path)
	}
	path = filepath.Clean(path)
	knownSocket := func(value string) bool {
		return slices.Contains([]string{"/var/run/docker.sock", "/run/docker.sock", "/run/podman/podman.sock",
			filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "podman", "podman.sock")}, value) ||
			strings.HasSuffix(value, "/docker.sock") || strings.HasSuffix(value, "/podman.sock")
	}
	if knownSocket(path) {
		return path, false, "engine-socket"
	}
	protected := func(source string) bool {
		return bind && slices.ContainsFunc(project.ProtectedPaths, func(private string) bool {
			return config.Within(private, source) || config.Within(source, private)
		})
	}
	if protected(path) {
		return path, false, "protected-path"
	}
	allowed := false
	for _, exception := range project.Allow.Mounts {
		resolved, err := config.Canonical(exception)
		if bind && err == nil && (exception == path || resolved == path) {
			allowed = true
			break
		}
	}
	if !config.Within(project.Dir, path) && !allowed && !approvedBind {
		return path, false, "outside-project"
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return path, false, "missing-path"
	}
	if knownSocket(resolved) {
		return path, false, "engine-socket"
	}
	if protected(resolved) {
		return path, false, "protected-path"
	}
	if resolved != path && !allowed {
		return path, false, "symlink-path"
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return path, false, "missing-path"
	}
	if info.Mode()&os.ModeSocket != 0 {
		return path, false, "engine-socket"
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return path, false, "special-file"
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); info.Mode().IsRegular() && (!ok || stat.Nlink != 1) {
		return path, false, "hardlink-path"
	}
	return resolved, allowed, ""
}

func (v *Validator) path(service, field, path string, bind bool) (string, bool) {
	resolved, readOnly, rule := Path(v.Project, path, bind)
	if rule != "" {
		if rule == "outside-project" || rule == "invalid-path" {
			rule = field + "-" + rule
		}
		v.refuse(service, rule, fmt.Sprintf("%s %q (project: %q)", field, path, v.Project.Dir))
	}
	return resolved, readOnly
}

func Validate(p config.Project, model Model, selected []string) []protocol.Refusal {
	v := Validator{Project: p}
	v.validate(model, selected)
	return v.Refusals
}

func (v *Validator) validate(model Model, selected []string) {
	p := v.Project
	v.keys("", model, "name services volumes networks secrets configs")
	if Text(model["name"]) != p.Name {
		v.refuse("", "project-name", "rendered project name must match "+p.Name)
	}
	for _, profile := range selected {
		if !slices.Contains(p.Profiles, profile) {
			v.refuse("", "unknown-profile", profile)
		}
	}
	for _, kind := range []string{"volumes", "networks", "secrets", "configs"} {
		if value, ok := model[kind]; ok && Object(value) == nil {
			v.refuse("", "invalid-model", kind+" must be a mapping")
		}
		v.resources(kind, Object(model[kind]))
	}
	services := Object(model["services"])
	if services == nil {
		v.refuse("", "invalid-model", "services must be a mapping")
	}
	for _, service := range Keys(services) {
		s := Object(services[service])
		if !protocol.Name.MatchString(service) || s == nil {
			v.refuse(service, "invalid-service", "expected a valid service name and mapping")
			continue
		}
		v.service(service, s, model, selected)
	}
	v.inheritVolumes(services)
	for _, profile := range selected {
		if profile == "*" {
			continue
		}
		found := false
		for _, service := range services {
			found = found || slices.Contains(Strings(Object(service)["profiles"]), profile)
		}
		if !found {
			v.refuse("", "profile-not-rendered", profile)
		}
	}
}

func (v *Validator) resources(kind string, entries Model) {
	externalByName := make(map[string]bool)
	for _, key := range Keys(entries) {
		item := Object(entries[key])
		if !protocol.Name.MatchString(key) {
			v.refuse("", "resource-name", kind+"."+key)
		}
		if item == nil && entries[key] != nil {
			v.refuse("", "invalid-model", kind+"."+key)
			continue
		}
		switch kind {
		case "volumes", "networks":
			v.keys("", item, "name external driver driver_opts ipam labels internal")
			if kind == "volumes" && item["internal"] != nil {
				v.refuse("", "unknown-key", "volumes.internal")
			}
			allowed, driver := v.Project.Allow.Volumes, "local"
			if kind == "networks" {
				allowed, driver = v.Project.Allow.Networks, "bridge"
			}
			name := Text(item["name"])
			value, declared := item["external"]
			external := value == true
			if declared && value != false {
				if !external || !slices.Contains(allowed, name) {
					v.refuse("", "external-"+kind, key)
					if external && protocol.Name.MatchString(name) {
						v.offer(Exception{Field: "external_" + kind, Value: name})
					}
				}
			} else {
				defaultName := v.Project.Name + "_" + key
				dashName := v.Project.Name + "-" + key
				if name == "" {
					name = defaultName
				}
				allowedNames := []string{defaultName, dashName}
				if kind == "networks" {
					allowedNames = append(allowedNames, dashName+"-net")
				}
				if !slices.Contains(allowedNames, name) {
					v.refuse("", "resource-name", fmt.Sprintf("%s.%s uses %q; expected %s",
						kind, key, name, strings.Join(allowedNames, ", ")))
				}
			}
			if name != "" {
				if previousExternal, exists := externalByName[name]; exists && (!external || !previousExternal) {
					v.refuse("", "resource-name", kind+"."+key+" shares an engine name with another resource")
				}
				externalByName[name] = external
			}
			if d := Text(item["driver"]); d != "" && d != driver {
				v.refuse("", "resource-driver", kind+"."+key)
			}
			for _, field := range []string{"driver_opts", "ipam"} {
				if value, exists := item[field]; exists && (Object(value) == nil || len(Object(value)) != 0) {
					v.refuse("", field, kind+"."+key)
				}
			}
			v.labels("", item["labels"])
		case "secrets", "configs":
			v.keys("", item, "name file environment content external")
			if external, exists := item["external"]; exists && external != false {
				v.refuse("", "external-"+kind, key)
			}
			if name := Text(item["name"]); name != "" && name != v.Project.Name+"_"+key {
				v.refuse("", "resource-name", kind+"."+key)
			}
			if path, ok := item["file"]; ok {
				item["file"], _ = v.path("", kind+"-file", Text(path), false)
			}
		}
	}
}

const serviceKeys = "image build command entrypoint environment env_file depends_on healthcheck restart ports expose volumes tmpfs working_dir user hostname domainname extra_hosts dns dns_search init stop_signal stop_grace_period deploy mem_limit memswap_limit mem_reservation cpus cpu_shares pids_limit shm_size ulimits read_only profiles pull_policy platform cap_drop stdin_open tty attach scale networks secrets configs labels annotations post_start pre_stop develop privileged network_mode pid ipc uts userns_mode cgroup cap_add devices device_cgroup_rules gpus security_opt sysctls runtime isolation volumes_from cgroup_parent oom_score_adj group_add container_name logging extends include"

func (v *Validator) service(name string, s, model Model, profiles []string) {
	v.keys(name, s, serviceKeys)
	if !slices.Contains(v.Project.Services, name) {
		v.refuse(name, "unknown-service", name)
	}
	if tags := Strings(s["profiles"]); len(tags) > 0 && !slices.Contains(profiles, "*") {
		if !slices.ContainsFunc(tags, func(tag string) bool { return slices.Contains(profiles, tag) }) {
			v.refuse(name, "unexpected-profile", strings.Join(tags, ", "))
		}
	}
	image := Text(s["image"])
	reference := Image(image)
	if build, exists := s["build"]; exists {
		reference = "build:local"
		v.build(name, s, build)
	}
	if !slices.ContainsFunc(v.Project.Images, func(pattern string) bool { return Matches(pattern, reference) }) {
		v.refuse(name, "unknown-image", reference)
	}
	if (image != "" && !ValidImage(image)) || reference == "" {
		v.refuse(name, "invalid-image", image)
	}
	for _, field := range strings.Fields("devices device_cgroup_rules gpus sysctls runtime isolation cgroup_parent group_add extends include") {
		if _, exists := s[field]; exists {
			v.refuse(name, field, field+" is not permitted")
		}
	}
	if value, exists := s["privileged"]; exists && value != false {
		v.refuse(name, "privileged", "privileged containers are prohibited")
	}
	for _, field := range []string{"network_mode", "pid", "ipc", "uts", "userns_mode", "cgroup"} {
		if value, exists := s[field]; exists {
			mode := Text(value)
			target, service := strings.CutPrefix(mode, "service:")
			allowed := service && target != name && Object(Object(model["services"])[target]) != nil
			allowed = allowed || mode == "private" && field != "network_mode"
			allowed = allowed || field == "network_mode" && (mode == "bridge" || mode == "none")
			if !allowed {
				v.refuse(name, field, mode)
			}
		}
	}
	for _, cap := range Strings(s["cap_add"]) {
		if !slices.Contains(v.Project.Allow.Caps, cap) {
			v.refuse(name, "cap_add", cap)
			if cap == "NET_BIND_SERVICE" || cap == "CAP_NET_BIND_SERVICE" {
				v.offer(Exception{Field: "cap_add", Value: cap})
			}
		}
	}
	for _, option := range Strings(s["security_opt"]) {
		if option != "no-new-privileges:true" && option != "no-new-privileges=true" {
			v.refuse(name, "security_opt", option)
		}
	}
	if score, _ := strconv.Atoi(Text(s["oom_score_adj"])); score < 0 {
		v.refuse(name, "oom_score_adj", "negative OOM adjustment")
	}
	if container := Text(s["container_name"]); container != "" &&
		!strings.HasPrefix(container, v.Project.Name+"-") && !strings.HasPrefix(container, v.Project.Name+"_") {
		v.refuse(name, "container_name", container)
	}
	if log, exists := s["logging"]; exists {
		object := Object(log)
		v.keys(name, object, "driver")
		if !slices.Contains([]string{"json-file", "journald", "k8s-file", "local", "none"}, Text(object["driver"])) {
			v.refuse(name, "logging-driver", Text(object["driver"]))
		}
	}
	v.labels(name, s["labels"])
	v.labels(name, s["annotations"])
	v.mounts(name, s, Object(model["volumes"]))
	v.ports(name, s)
	for _, kind := range []string{"networks", "secrets", "configs"} {
		items := Strings(s[kind])
		if kind == "networks" && Object(s[kind]) != nil {
			items = Keys(Object(s[kind]))
			for _, item := range items {
				v.keys(name, Object(Object(s[kind])[item]), "aliases ipv4_address ipv6_address link_local_ips priority gw_priority interface_name mac_address driver_opts")
				if Object(Object(s[kind])[item])["driver_opts"] != nil {
					v.refuse(name, "network-driver-opts", item)
				}
			}
		}
		for i, entry := range List(s[kind]) {
			if object := Object(entry); object != nil {
				v.keys(name, object, "source target uid gid mode")
				items[i] = Text(object["source"])
			}
		}
		for _, item := range items {
			if _, found := Object(model[kind])[item]; !found && !(kind == "networks" && item == "default") {
				v.refuse(name, "undeclared-"+kind, item)
			}
		}
	}
	for i, file := range List(s["env_file"]) {
		if object := Object(file); object != nil {
			v.keys(name, object, "path required format")
			object["path"], _ = v.path(name, "env-file", Text(object["path"]), false)
		} else {
			List(s["env_file"])[i], _ = v.path(name, "env-file", Text(file), false)
		}
	}
	for _, field := range []string{"post_start", "pre_stop"} {
		for _, hook := range List(s[field]) {
			v.keys(name, Object(hook), "command user working_dir environment privileged")
			if value, present := Object(hook)["privileged"]; present && value != false {
				v.refuse(name, "privileged-hook", field)
			}
		}
	}
	v.tmpfs(name, Strings(s["tmpfs"]))
	delete(s, "develop")
	v.limits(name, s)
}

func (v *Validator) labels(service string, value any) {
	keys := Keys(Object(value))
	for _, label := range Strings(value) {
		key, _, _ := strings.Cut(label, "=")
		keys = append(keys, key)
	}
	for _, key := range keys {
		for _, prefix := range []string{"com.docker.compose.", "io.podman.compose.", "io.podman."} {
			if strings.HasPrefix(strings.ToLower(key), prefix) {
				v.refuse(service, "reserved-label", key)
				break
			}
		}
	}
}

func (v *Validator) build(service string, s Model, value any) {
	build := Object(value)
	if build == nil {
		build = Model{"context": Text(value)}
		s["build"] = build
	}
	v.keys(service, build, "context dockerfile dockerfile_inline args target labels cache_from cache_to additional_contexts secrets tags platforms shm_size extra_hosts no_cache pull network privileged entitlements ssh")
	for _, key := range []string{"network", "privileged", "entitlements", "ssh", "cache_to"} {
		if value, ok := build[key]; ok && !(key == "privileged" && value == false) {
			v.refuse(service, "build-"+key, "unsupported build setting")
		}
	}
	for _, cache := range Strings(build["cache_from"]) {
		if !ValidImage(cache) {
			v.refuse(service, "build-cache_from", "only image references are permitted")
		}
	}
	v.labels(service, build["labels"])
	context := Text(build["context"])
	if context == "" {
		context = "."
	}
	if remoteContext(context) {
		v.refuse(service, "build-remote-context", context)
	} else {
		build["context"], _ = v.path(service, "build-context", context, false)
	}
	if dockerfile := Text(build["dockerfile"]); dockerfile != "" {
		if !filepath.IsAbs(dockerfile) {
			dockerfile = filepath.Join(Text(build["context"]), dockerfile)
		}
		build["dockerfile"], _ = v.path(service, "dockerfile", dockerfile, false)
	} else if build["dockerfile_inline"] == nil {
		dockerfile := filepath.Join(Text(build["context"]), "Dockerfile")
		if _, _, rule := Path(v.Project, dockerfile, false); rule == "missing-path" {
			containerfile := filepath.Join(Text(build["context"]), "Containerfile")
			if _, _, rule := Path(v.Project, containerfile, false); rule == "" {
				dockerfile = containerfile
			}
		}
		build["dockerfile"], _ = v.path(service, "dockerfile", dockerfile, false)
	}
	if extras := Object(build["additional_contexts"]); extras != nil {
		for _, key := range Keys(extras) {
			extras[key] = v.additional(service, Text(extras[key]))
		}
	}
	for i, item := range Strings(build["additional_contexts"]) {
		key, path, _ := strings.Cut(item, "=")
		List(build["additional_contexts"])[i] = key + "=" + v.additional(service, path)
	}
}

func remoteContext(path string) bool {
	return strings.Contains(path, "://") || strings.HasPrefix(path, "git@") ||
		strings.HasPrefix(path, "github.com/") || strings.Contains(path, ":")
}

func (v *Validator) additional(service, path string) string {
	if remoteContext(path) {
		v.refuse(service, "build-remote-context", path)
		return path
	}
	resolved, _ := v.path(service, "additional-context", path, false)
	return resolved
}
