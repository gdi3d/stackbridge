package engine

import (
	"slices"
	"testing"

	"stackbridge/internal/check"
	"stackbridge/internal/config"
)

func TestRemovalOrder(t *testing.T) {
	containers := []Container{
		{ID: "source"},
		{ID: "independent"},
		{ID: "consumer", info: check.Model{"Dependencies": []any{"source", "not-in-project"}}},
		{ID: "child", info: check.Model{"Dependencies": []any{"consumer", "source"}}},
	}
	var ids []string
	for _, container := range RemovalOrder(containers) {
		ids = append(ids, container.ID)
	}
	if len(ids) != len(containers) || slices.Contains(ids, "not-in-project") {
		t.Fatalf("changed the set of project containers: %v", ids)
	}
	if !(slices.Index(ids, "child") < slices.Index(ids, "consumer") && slices.Index(ids, "consumer") < slices.Index(ids, "source")) {
		t.Fatalf("attempted to remove a source before its dependents: %v", ids)
	}
}

func TestVerifyApprovedBindings(t *testing.T) {
	source, err := config.Canonical(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project := config.Project{Dir: t.TempDir(), Ports: "localhost-only",
		Limits: config.Limits{CPUs: 1, Memory: "128m"},
		Allow: config.Allow{
			BindMounts:     map[string][]string{"app": {source + ":/run/stackbridge:rw"}},
			PublishedPorts: map[string][]string{"app": {"*:14321:14321/tcp"}},
		},
	}
	mount := check.Model{"Type": "bind", "Source": source, "Destination": "/run/stackbridge", "RW": true}
	binding := check.Model{"HostIp": "0.0.0.0", "HostPort": "14321"}
	container := Container{Service: "app", info: check.Model{
		"Mounts": []any{mount},
		"HostConfig": check.Model{"Privileged": false, "Memory": 134217728, "NanoCpus": 1000000000,
			"PortBindings": check.Model{"14321/tcp": []any{binding}}},
	}}
	if refusals := container.Verify(project); len(refusals) > 0 {
		t.Fatalf("approved bindings refused: %+v", refusals)
	}
	mount["Destination"] = "/another"
	binding["HostPort"] = "14322"
	if refusals := container.Verify(project); len(refusals) != 2 {
		t.Fatalf("changed mount destination and published port must be refused: %+v", refusals)
	}
	mount["Destination"] = "/run/stackbridge"
	binding["HostPort"] = "14321"
	container.Service = "worker"
	if refusals := container.Verify(project); len(refusals) != 2 {
		t.Fatalf("another service must not inherit the approvals: %+v", refusals)
	}
	container.Service = "app"
	project.ProtectedPaths = []string{source}
	if refusals := container.Verify(project); len(refusals) != 1 || refusals[0].Rule != "actual-mount-protected-path" {
		t.Fatalf("approved mount must not expose private paths: %+v", refusals)
	}
}
