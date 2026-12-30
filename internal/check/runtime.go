package check

import (
	"fmt"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
)

func (v *Validator) mounts(service string, s, named Model) {
	for i, entry := range List(s["volumes"]) {
		mount := Object(entry)
		if mount == nil {
			parts := strings.Split(Text(entry), ":")
			if len(parts) < 2 || len(parts) > 3 {
				v.refuse(service, "volume-syntax", Text(entry))
				continue
			}
			kind := "volume"
			if strings.HasPrefix(parts[0], ".") || strings.HasPrefix(parts[0], "/") || strings.HasPrefix(parts[0], "~") {
				kind = "bind"
			}
			mount = Model{"type": kind, "source": parts[0], "target": parts[1]}
			if len(parts) == 3 {
				for _, opt := range strings.Split(parts[2], ",") {
					switch opt {
					case "ro":
						mount["read_only"] = true
					case "rw":
					case "z", "Z":
						if kind == "bind" {
							mount["bind"] = Model{"selinux": opt}
						} else {
							v.refuse(service, "volume-option", opt)
						}
					default:
						v.refuse(service, "volume-option", opt)
					}
				}
			}
			List(s["volumes"])[i] = mount
		}
		v.keys(service, mount, "type source target read_only bind volume tmpfs consistency")
		source := Text(mount["source"])
		target := Text(mount["target"])
		if !validMountTarget(target) {
			v.refuse(service, "mount-target", target)
		}
		switch Text(mount["type"]) {
		case "bind":
			resolved, ro := v.bindPath(service, source, target, mount["read_only"] == true)
			if strings.ContainsAny(resolved, ":,\n\r\x00") {
				v.refuse(service, "mount-source", source)
			}
			mount["source"] = resolved
			options := Object(mount["bind"])
			if options == nil {
				options = Model{}
				mount["bind"] = options
			}
			v.keys(service, options, "create_host_path selinux propagation")
			if prop := Text(options["propagation"]); prop != "" && prop != "private" && prop != "rprivate" {
				v.refuse(service, "bind-propagation", prop)
			}
			if label := Text(options["selinux"]); label != "" && label != "z" && label != "Z" {
				v.refuse(service, "bind-selinux", label)
			}
			if ro {
				mount["read_only"] = true
				delete(options, "selinux")
			}
			options["create_host_path"] = false
		case "volume":
			if _, found := named[source]; !found {
				v.refuse(service, "undeclared-volume", source)
			}
			options := Object(mount["volume"])
			v.keys(service, options, "nocopy subpath")
			if subpath := Text(options["subpath"]); subpath != "" &&
				(path.IsAbs(subpath) || path.Clean(subpath) != subpath || subpath == ".." ||
					strings.HasPrefix(subpath, "../") || strings.ContainsAny(subpath, ",\r\n\x00")) {
				v.refuse(service, "volume-subpath", subpath)
			}
		case "tmpfs":
			options := Object(mount["tmpfs"])
			v.keys(service, options, "size mode")
			if size, exists := options["size"]; exists && Memory(Text(size)) <= 0 {
				v.refuse(service, "tmpfs-options", "invalid size")
			}
			if mode, exists := options["mode"]; exists {
				n, err := strconv.ParseUint(Text(mode), 10, 12)
				if err != nil || n > 0777 {
					v.refuse(service, "tmpfs-options", "invalid mode")
				}
			}
			if source != "" {
				v.refuse(service, "volume-source", source)
			}
		default:
			v.refuse(service, "volume-type", Text(mount["type"]))
		}
	}
}

func (v *Validator) ports(service string, s Model) {
	for i, entry := range List(s["ports"]) {
		port := Object(entry)
		if port == nil {
			value, protocol, _ := strings.Cut(Text(entry), "/")
			if protocol == "" {
				protocol = "tcp"
			}
			host, published, target := "", "", value
			if last := strings.LastIndex(value, ":"); last >= 0 {
				published, target = value[:last], value[last+1:]
				if previous := strings.LastIndex(published, ":"); previous >= 0 {
					host, published = strings.Trim(published[:previous], "[]"), published[previous+1:]
				}
			}
			port = Model{"target": target, "protocol": protocol}
			if published != "" {
				port["published"] = published
			}
			if host != "" {
				port["host_ip"] = host
			}
			List(s["ports"])[i] = port
		}
		v.keys(service, port, "name app_protocol host_ip target published protocol mode")
		ip, published := Text(port["host_ip"]), Text(port["published"])
		target, transport := Text(port["target"]), Text(port["protocol"])
		if !PortAllowed(v.Project, service, ip, published, target, transport, false) {
			entry := portEntry(ip, published, target, transport)
			if entry == "" {
				v.refuse(service, "port-not-localhost", fmt.Sprintf("host IP %q for port %s", ip, target))
			} else {
				v.refuse(service, "port-not-localhost", entry)
				v.offer(Exception{Field: "published_ports", Service: service, Value: entry})
			}
		}
		for _, field := range []string{"target", "published"} {
			value := Text(port[field])
			if field == "published" && value == "" {
				continue
			}
			for _, number := range strings.Split(value, "-") {
				n, err := strconv.Atoi(number)
				if err != nil || n < 1 || n > 65535 {
					v.refuse(service, "invalid-port", value)
					break
				}
			}
		}
		if mode := Text(port["mode"]); mode != "" && mode != "host" && mode != "ingress" {
			v.refuse(service, "invalid-port-mode", mode)
		}
		if protocol := Text(port["protocol"]); protocol != "" && !slices.Contains([]string{"tcp", "udp", "sctp"}, protocol) {
			v.refuse(service, "invalid-port-protocol", protocol)
		}
	}
}

func (v *Validator) limits(service string, s Model) {
	cpu, memory := v.Project.Limits.CPUs, Memory(v.Project.Limits.Memory)
	deploy := Object(s["deploy"])
	v.keys(service, deploy, "resources replicas restart_policy")
	resources := Object(deploy["resources"])
	v.keys(service, resources, "limits reservations")
	if reservations := Object(resources["reservations"]); reservations != nil {
		v.keys(service, reservations, "cpus memory")
	}
	limits := Object(resources["limits"])
	v.keys(service, limits, "cpus memory pids")
	for _, value := range []any{s["cpus"], limits["cpus"]} {
		if v, err := strconv.ParseFloat(Text(value), 64); err == nil && v > 0 && !math.IsInf(v, 0) {
			cpu = min(cpu, v)
		}
	}
	for _, value := range []any{s["mem_limit"], limits["memory"]} {
		if v := Memory(Text(value)); v > 0 {
			memory = min(memory, v)
		}
	}
	if deploy == nil {
		deploy = Model{}
		s["deploy"] = deploy
	}
	if resources == nil {
		resources = Model{}
		deploy["resources"] = resources
	}
	if limits == nil {
		limits = Model{}
		resources["limits"] = limits
	}
	s["cpus"] = cpu
	s["mem_limit"] = memory
	s["memswap_limit"] = memory
	limits["cpus"] = strconv.FormatFloat(cpu, 'f', -1, 64)
	limits["memory"] = strconv.FormatInt(memory, 10)
}
