package check

import (
	"fmt"
	"net"
	"net/netip"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"stackbridge/internal/config"
	"stackbridge/internal/protocol"
)

// Exception describes an exact allowlist entry that can be reviewed during init.
// Service is set for entries that are scoped to one service.
type Exception struct {
	Field, Value, Service string
}

func (e Exception) Danger() bool {
	return e.Field == "bind_mounts" || e.Field == "published_ports"
}

func bindEntry(source, target string, readOnly bool) string {
	mode := "rw"
	if readOnly {
		mode = "ro"
	}
	return source + ":" + target + ":" + mode
}

func validMountTarget(target string) bool {
	return path.IsAbs(target) && path.Clean(target) == target && target != "/" &&
		protocol.Clean(target) == target && !strings.ContainsAny(target, ":,")
}

func BindPath(project config.Project, service, source, target string, readOnly bool) (string, bool, string) {
	absolute := source
	if !filepath.IsAbs(absolute) {
		absolute = filepath.Join(project.Dir, absolute)
	}
	entry := bindEntry(filepath.Clean(absolute), target, readOnly)
	approved := validMountTarget(target) && slices.Contains(project.Allow.BindMounts[service], entry)
	return resolvePath(project, source, true, approved)
}

func (v *Validator) bindPath(service, source, target string, readOnly bool) (string, bool) {
	resolved, forceReadOnly, rule := BindPath(v.Project, service, source, target, readOnly)
	if rule == "" {
		return resolved, forceReadOnly
	}
	switch rule {
	case "invalid-path":
		rule = "mount-invalid-path"
	case "outside-project":
		v.refuse(service, "mount-outside-project", fmt.Sprintf("%s (project: %q)", bindEntry(resolved, target, readOnly), v.Project.Dir))
		// Check the source before offering an exception, including the socket,
		// symlink and private-path checks that also apply to an approved mount.
		if v.exceptions != nil && resolved != "/" && validMountTarget(target) &&
			protocol.Clean(resolved) == resolved && !strings.ContainsAny(resolved, ":,") {
			if _, _, candidateRule := resolvePath(v.Project, resolved, true, true); candidateRule == "" {
				v.offer(Exception{Field: "bind_mounts", Service: service, Value: bindEntry(resolved, target, readOnly)})
			}
		}
		return resolved, false
	}
	v.refuse(service, rule, fmt.Sprintf("mount %q (project: %q)", source, v.Project.Dir))
	return resolved, false
}

func portEntry(ip, published, target, transport string) string {
	if transport == "" {
		transport = "tcp"
	}
	if !slices.Contains([]string{"tcp", "udp", "sctp"}, transport) {
		return ""
	}
	for _, value := range []string{published, target} {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != value {
			return ""
		}
	}
	if ip == "" {
		ip = "*"
	} else if addr, err := netip.ParseAddr(ip); err == nil && addr.Zone() == "" {
		ip = addr.String()
	} else {
		return ""
	}
	return net.JoinHostPort(ip, published) + ":" + target + "/" + transport
}

func PortAllowed(project config.Project, service, ip, published, target, transport string, actual bool) bool {
	if project.Ports != "localhost-only" || ip == "127.0.0.1" || ip == "::1" {
		return true
	}
	exceptions := project.Allow.PublishedPorts[service]
	entry := portEntry(ip, published, target, transport)
	if entry != "" && slices.Contains(exceptions, entry) {
		return true
	}
	// A provider may expand an unspecified address into separate IPv4 and
	// IPv6 wildcard bindings in its inspect output.
	if actual && (ip == "0.0.0.0" || ip == "::") {
		entry = portEntry("", published, target, transport)
		return entry != "" && slices.Contains(exceptions, entry)
	}
	return false
}

func ReviewExceptions(project config.Project, model Model, profiles []string) ([]protocol.Refusal, map[protocol.Refusal]Exception) {
	v := Validator{Project: project, exceptions: make(map[protocol.Refusal]Exception)}
	v.validate(model, profiles)
	return v.Refusals, v.exceptions
}

func (v *Validator) offer(exception Exception) {
	if v.exceptions != nil {
		v.exceptions[v.Refusals[len(v.Refusals)-1]] = exception
	}
}

func (v *Validator) tmpfs(service string, mounts []string) {
	for _, mount := range mounts {
		if _, options, present := strings.Cut(mount, ":"); !present || options == "" {
			continue
		}
		supported := supportedTmpfsOptions(mount)
		if supported && slices.Contains(v.Project.Allow.Tmpfs[service], mount) {
			continue
		}
		v.refuse(service, "tmpfs-options", mount)
		if supported {
			v.offer(Exception{Field: "tmpfs", Service: service, Value: mount})
		}
	}
}

func supportedTmpfsOptions(mount string) bool {
	target, options, found := strings.Cut(mount, ":")
	if !found || !path.IsAbs(target) || path.Clean(target) != target || target == "/" ||
		protocol.Clean(target) != target || strings.Contains(target, ",") {
		return false
	}
	seen := map[string]bool{}
	for _, option := range strings.Split(options, ",") {
		key := option
		switch option {
		case "ro", "rw":
			key = "access"
		case "nosuid", "nodev", "noexec":
		default:
			mode, ok := strings.CutPrefix(option, "mode=")
			n, err := strconv.ParseUint(mode, 8, 12)
			if !ok || err != nil || n > 01777 || len(mode) > 4 {
				return false
			}
			key = "mode"
		}
		if seen[key] {
			return false
		}
		seen[key] = true
	}
	return seen["nosuid"] && seen["nodev"]
}
