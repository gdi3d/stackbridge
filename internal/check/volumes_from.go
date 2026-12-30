package check

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"stackbridge/internal/protocol"
)

type volumeSource struct {
	service  string
	readOnly bool
}

func (v *Validator) volumeSources(service string, value any, services Model) []volumeSource {
	entries := List(value)
	if entries == nil {
		v.refuse(service, "volumes_from", "expected a list of service names with optional :ro or :rw")
		return nil
	}
	var sources []volumeSource
	for _, entry := range entries {
		ref, _ := entry.(string)
		name, mode, hasMode := strings.Cut(ref, ":")
		switch {
		case name == "container" && hasMode:
			v.refuse(service, "volumes_from", fmt.Sprintf("container reference %q is not allowed; name a registered service", ref))
		case !protocol.Name.MatchString(name) || hasMode && mode != "ro" && mode != "rw":
			v.refuse(service, "volumes_from", fmt.Sprintf("invalid service reference %q; expected service[:ro|:rw]", ref))
		case name == service:
			v.refuse(service, "volumes_from", "a service cannot inherit its own mounts")
		case !slices.Contains(v.Project.Services, name) || Object(services[name]) == nil:
			v.refuse(service, "volumes_from", fmt.Sprintf("source %q must be an allowed service in the rendered project", name))
		default:
			sources = append(sources, volumeSource{name, mode == "ro"})
		}
	}
	return sources
}

// Lower service references to the mounts already checked on their source.
// In particular, replay must not resolve an engine container name, and must
// enforce :ro even when the provider ignores it.
func (v *Validator) inheritVolumes(services Model) {
	sources := map[string][]volumeSource{}
	names := Keys(services)
	for _, name := range names {
		if value, present := Object(services[name])["volumes_from"]; present {
			sources[name] = v.volumeSources(name, value, services)
		}
	}
	if len(sources) == 0 {
		return
	}

	// Compute effective mounts before changing any service. A later source
	// wins for a shared target; mounts explicitly set on the consumer win over
	// inherited ones. Track dependencies as well as inheritance for cycles.
	resolved := map[string][]any{}
	visiting := map[string]bool{}
	var visit func(string) []any
	visit = func(name string) []any {
		if mounts, found := resolved[name]; found {
			return mounts
		}
		if visiting[name] {
			v.refuse(name, "volumes_from", "cycle in the service dependency graph")
			return nil
		}
		visiting[name] = true
		service := Object(services[name])
		dependsOn := service["depends_on"]
		for _, dependency := range append(Keys(Object(dependsOn)), Strings(dependsOn)...) {
			if Object(services[dependency]) != nil {
				visit(dependency)
			}
		}
		mounts := map[string]any{}
		for _, source := range sources[name] {
			for _, entry := range visit(source.service) {
				mount := Object(entry)
				switch Text(mount["type"]) {
				case "bind", "volume":
					mounts[Text(mount["target"])] = inheritedMount(mount, source.readOnly)
				}
			}
		}
		for _, entry := range List(service["volumes"]) {
			mounts[Text(Object(entry)["target"])] = entry
		}
		effective := make([]any, 0, len(mounts))
		for _, target := range Keys(mounts) {
			effective = append(effective, mounts[target])
		}
		delete(visiting, name)
		resolved[name] = effective
		return effective
	}
	for _, name := range names {
		visit(name)
	}
	if len(v.Refusals) > 0 {
		return
	}

	for _, name := range names {
		from, present := sources[name]
		if !present {
			continue
		}
		service := Object(services[name])
		delete(service, "volumes_from")
		if len(from) == 0 {
			continue
		}
		if len(resolved[name]) > 0 {
			service["volumes"] = resolved[name]
			for _, entry := range resolved[name] {
				mount := Object(entry)
				if Text(mount["type"]) == "bind" {
					v.bindPath(name, Text(mount["source"]), Text(mount["target"]), mount["read_only"] == true)
				}
			}
		}
		dependencies := maps.Clone(Object(service["depends_on"]))
		if dependencies == nil {
			dependencies = Model{}
			for _, dependency := range Strings(service["depends_on"]) {
				dependencies[dependency] = Model{"condition": "service_started"}
			}
		}
		for _, source := range from {
			if _, found := dependencies[source.service]; !found {
				dependencies[source.service] = Model{"condition": "service_started"}
			}
		}
		service["depends_on"] = dependencies
	}
}

func inheritedMount(source Model, readOnly bool) Model {
	mount := maps.Clone(source)
	if readOnly {
		mount["read_only"] = true
	}
	if Text(source["type"]) == "volume" {
		options := maps.Clone(Object(source["volume"]))
		if options == nil {
			options = Model{}
		}
		options["nocopy"] = true
		mount["volume"] = options
	}
	return mount
}
