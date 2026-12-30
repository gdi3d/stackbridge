package check

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"stackbridge/internal/config"
	"stackbridge/internal/protocol"
)

func TestVolumesFromLowersCheckedServiceMounts(t *testing.T) {
	p := config.Project{
		Name: "example", Dir: t.TempDir(), Services: []string{"consumer", "middle", "source", "other"},
		Images: []string{"alpine:3"}, Limits: config.Limits{CPUs: 1, Memory: "128m"},
	}
	file := filepath.Join(p.Dir, "source.txt")
	if err := os.WriteFile(file, []byte("inside the project"), 0600); err != nil {
		t.Fatal(err)
	}
	exception := filepath.Join(t.TempDir(), "approved.txt")
	if err := os.WriteFile(exception, []byte("explicit read-only exception"), 0600); err != nil {
		t.Fatal(err)
	}
	p.Allow.Mounts = []string{exception}
	source := Model{"image": "alpine:3", "volumes": []any{"data:/data", "./source.txt:/file:ro", "data:/overridden", "data:/last"}}
	middle := Model{"image": "alpine:3", "volumes_from": []any{"source:ro"}}
	other := Model{"image": "alpine:3", "volumes": []any{"other-data:/overridden", "other-data:/last", exception + ":/approved"}}
	consumer := Model{
		"image": "alpine:3", "volumes_from": []any{"middle:rw", "other"},
		"volumes": []any{"own-data:/overridden"},
		"depends_on": Model{
			"middle": Model{"condition": "service_healthy", "required": true},
		},
	}
	model := Model{
		"name": p.Name, "volumes": Model{"data": Model{}, "own-data": Model{}, "other-data": Model{}},
		"services": Model{"consumer": consumer, "middle": middle, "source": source, "other": other},
	}
	if refusals := Validate(p, model, nil); len(refusals) > 0 {
		t.Fatalf("same-project inheritance refused: %+v", refusals)
	}
	for _, service := range []Model{consumer, middle} {
		if _, exists := service["volumes_from"]; exists {
			t.Fatal("an unresolved container reference would be passed to Compose")
		}
	}
	mounts := map[string]Model{}
	for _, item := range List(consumer["volumes"]) {
		mount := Object(item)
		mounts[Text(mount["target"])] = mount
	}
	if fileMount := mounts["/file"]; fileMount["source"] != file || fileMount["read_only"] != true {
		t.Fatalf("inherited bind lost its checked source or read-only flag: %+v", fileMount)
	}
	if data := mounts["/data"]; data["source"] != "data" || data["read_only"] != true || Object(data["volume"])["nocopy"] != true {
		t.Fatalf("inherited named volume was not read-only/no-copy: %+v", data)
	}
	if override := mounts["/overridden"]; override["source"] != "own-data" || override["read_only"] == true {
		t.Fatalf("explicit consumer mount did not override inherited mounts: %+v", override)
	}
	if last := mounts["/last"]; last["source"] != "other-data" || last["read_only"] == true {
		t.Fatalf("later source did not override the earlier inherited mount: %+v", last)
	}
	if approved := mounts["/approved"]; approved["source"] != exception || approved["read_only"] != true {
		t.Fatalf("inheritance lost the safety exception's read-only rule: %+v", approved)
	}
	if original := Object(List(source["volumes"])[0]); original["read_only"] == true || Object(original["volume"])["nocopy"] == true {
		t.Fatalf("inheritance modified the donor's mount: %+v", original)
	}
	deps := Object(consumer["depends_on"])
	if Object(deps["middle"])["condition"] != "service_healthy" || Object(deps["other"])["condition"] != "service_started" {
		t.Fatalf("service dependencies were not preserved and added: %+v", deps)
	}
}

func TestVolumesFromRefusals(t *testing.T) {
	cases := []struct {
		name        string
		input       any
		donor       Model
		wantService string
		wantRule    string
	}{
		{"explicit foreign container", []any{"container:unrelated"}, nil, "consumer", "volumes_from"},
		{"explicit container with project-like name", []any{"container:example-donor-1:ro"}, nil, "consumer", "volumes_from"},
		{"foreign bare name", []any{"unrelated"}, nil, "consumer", "volumes_from"},
		{"inactive allowed donor", []any{"donor"}, nil, "consumer", "volumes_from"},
		{"unapproved rendered donor", []any{"other"}, Model{"image": "alpine:3"}, "consumer", "volumes_from"},
		{"invalid mode", []any{"donor:z"}, Model{"image": "alpine:3"}, "consumer", "volumes_from"},
		{"empty mode", []any{"donor:"}, Model{"image": "alpine:3"}, "consumer", "volumes_from"},
		{"not a list", "donor", Model{"image": "alpine:3"}, "consumer", "volumes_from"},
		{"not a service string", []any{Model{"source": "donor"}}, Model{"image": "alpine:3"}, "consumer", "volumes_from"},
		{"self reference", []any{"consumer"}, nil, "consumer", "volumes_from"},
		{"inheritance cycle", []any{"donor"}, Model{"image": "alpine:3", "volumes_from": []any{"consumer"}}, "consumer", "volumes_from"},
		{"dependency cycle", []any{"donor"}, Model{"image": "alpine:3", "depends_on": []any{"consumer"}}, "consumer", "volumes_from"},
		{"unsafe donor mount", []any{"donor"}, Model{"image": "alpine:3", "volumes": []any{"/:/data"}}, "donor", "mount-outside-project"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := config.Project{
				Name: "example", Dir: t.TempDir(), Services: []string{"consumer", "donor"},
				Images: []string{"alpine:3"}, Limits: config.Limits{CPUs: 1, Memory: "128m"},
			}
			consumer := Model{"image": "alpine:3", "volumes_from": tc.input}
			services := Model{"consumer": consumer}
			if tc.donor != nil {
				services["donor"] = tc.donor
			}
			if tc.name == "unapproved rendered donor" {
				services["other"] = Model{"image": "alpine:3"}
			}
			refusals := Validate(p, Model{"name": p.Name, "services": services}, nil)
			if !slices.ContainsFunc(refusals, func(r protocol.Refusal) bool {
				return r.Service == tc.wantService && r.Rule == tc.wantRule
			}) {
				t.Fatalf("expected %s for %s, got %+v", tc.wantRule, tc.wantService, refusals)
			}
			if _, exists := consumer["volumes"]; exists {
				t.Fatal("unsafe references were translated into mounts")
			}
		})
	}
}
