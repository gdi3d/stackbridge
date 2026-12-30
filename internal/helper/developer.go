package helper

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"stackbridge/internal/check"
	"stackbridge/internal/compose"
	"stackbridge/internal/config"
	"stackbridge/internal/protocol"
	"stackbridge/internal/state"
)

var badName = regexp.MustCompile(`[^a-z0-9_-]+`)

func discoverProfiles(p config.Project) []string {
	var profiles []string
	for _, file := range p.Files {
		data, err := protocol.ReadBelow(p.Dir, filepath.Clean(file), 4<<20)
		if err != nil {
			continue
		}
		model, err := compose.ParseModel(data)
		if err != nil {
			continue
		}
		for _, service := range check.Object(model["services"]) {
			for _, name := range check.Strings(check.Object(service)["profiles"]) {
				if protocol.Name.MatchString(name) {
					profiles = addUnique(profiles, name)
				}
			}
		}
	}
	slices.Sort(profiles)
	return profiles
}

func (a App) allProfiles(p config.Project) []string {
	if a.Engine.Provider == "docker-compose" {
		return []string{"*"}
	}
	return discoverProfiles(p)
}

// AddProject generates a project registration. A nil input saves a draft without prompting.
func (a App) AddProject(ctx context.Context, directory, name string, composeFiles []string, input io.Reader, output io.Writer) error {
	root, err := config.Canonical(directory)
	if err != nil {
		return err
	}
	if name == "" {
		name = strings.Trim(badName.ReplaceAllString(strings.ToLower(filepath.Base(root)), "-"), "-_")
		name = name[:min(63, len(name))]
	}
	if !protocol.Project.MatchString(name) {
		return errors.New("invalid project name; pass --name")
	}
	if config.Within(root, a.Config.Dir) || config.Within(root, a.Config.Helper.State) ||
		config.Within(a.Config.Dir, root) || config.Within(a.Config.Helper.State, root) {
		return errors.New("project overlaps the helper's private paths")
	}
	projects, _, err := a.Config.Projects()
	if err != nil {
		return err
	}
	var sameCheckout []string
	for _, registeredName := range sortedKeys(projects) {
		if registeredName != name && projects[registeredName].Dir == root {
			sameCheckout = append(sameCheckout, registeredName)
		}
	}
	if len(sameCheckout) > 0 {
		fmt.Fprintf(output, "Warning: checkout %s is already registered as %s.\n", protocol.Clean(root), tomlStrings(sameCheckout))
		fmt.Fprintln(output, "Separate registrations share checkout files but keep separate activity, build logs, and approvals. Their containers may compete for the same host ports.")
		fmt.Fprintln(output, "To use one registration with different Compose files, select them per request with --arg compose_files=<file>.")
	}
	p := config.Project{Name: name, Dir: root, AllowBuild: true, Profiles: []string{},
		LogLines: a.Config.Defaults.LogLines, Ports: "localhost-only", Limits: a.Config.Defaults.Limits}
	p.ProtectedPaths, err = a.Config.ProtectedPaths()
	if err != nil {
		return err
	}
	var scanner *bufio.Scanner
	if input != nil {
		scanner = bufio.NewScanner(input)
	}
	var discovered []string
	p.Files, discovered, err = selectComposeFiles(ctx, root, composeFiles, scanner, output)
	if err != nil {
		return err
	}
	if len(p.Files) == 0 {
		fmt.Fprintln(output, "Registration canceled. No registration was saved.")
		return nil
	}
	profiles := a.allProfiles(p)
	renderCtx, cancel := context.WithTimeout(ctx, a.Config.Helper.Timeout)
	defer cancel()
	model, _, err := a.Engine.Render(renderCtx, p, profiles)
	if err != nil {
		return err
	}
	p.Services, p.Images, p.Profiles = inventory(model)
	defaultModel, _, _ := a.Engine.Render(renderCtx, p, nil)
	review := initReview{project: p, volumes: check.Keys(check.Object(model["volumes"])), jobs: suggestJobs(p, check.Object(model["services"]))}
	if len(review.jobs) > 0 {
		approvals, err := a.Config.Approvals(name)
		if err != nil {
			return err
		}
		// An approved job already registered under this name remains in approvals.
		review.jobs = slices.DeleteFunc(review.jobs, func(job jobSuggestion) bool {
			_, exists := approvals.Jobs[job.name]
			return exists
		})
		review.project.Jobs = make(map[string]config.Job, len(review.jobs))
		for _, job := range review.jobs {
			review.project.Jobs[job.name] = config.Job{Enabled: new(bool), Service: job.service, Command: job.argv}
		}
	}
	for _, file := range discovered {
		if !slices.Contains(p.Files, file) {
			review.alternatives = append(review.alternatives, file)
		}
	}
	var snapshotData []byte
	refresh := func() error {
		checked := check.CloneModel(model)
		review.refusals, review.exceptions = check.ReviewExceptions(review.project, checked, review.project.Profiles)
		review.ports = publishedPorts(checked)
		review.project.ComposeBaseline, snapshotData = "", nil
		if defaultModel != nil {
			initial := protocol.Result{}
			if snapshot, ok := a.validateReview(review.project, nil, check.CloneModel(defaultModel), &initial); ok &&
				checkComposeAllowlist(review.project, snapshot, &initial) {
				digest, data, err := snapshot.encode()
				if err != nil {
					return err
				}
				review.project.ComposeBaseline, snapshotData = digest, data
			}
		}
		return review.prepareDraft()
	}
	if err := refresh(); err != nil {
		return err
	}

	approved := false
	if scanner != nil {
		choice, err := review.choose(ctx, scanner, output, refresh)
		if err != nil {
			return err
		}
		if choice == "reject" {
			fmt.Fprintln(output, "Registration rejected. No registration was saved.")
			return nil
		}
		approved = choice == "approve"
	} else {
		fmt.Fprintf(output, "Compose files: %s\nServices: %s\nImages: %s\nProfiles: %s\nNamed volumes: %s\nPorts: %s\nRefusals: %d; job suggestions: %d\n",
			protocol.Clean(strings.Join(p.Files, ", ")),
			protocol.Clean(strings.Join(p.Services, ", ")), protocol.Clean(strings.Join(p.Images, ", ")),
			protocol.Clean(strings.Join(p.Profiles, ", ")), protocol.Clean(strings.Join(review.volumes, ", ")),
			protocol.Clean(strings.Join(review.ports, ", ")), len(review.refusals), len(review.jobs))
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	path := a.Config.ProjectPath(name)
	if !approved {
		path += ".draft"
	}
	previous, err := existingInitFile(path)
	if err != nil {
		return err
	}
	if previous != nil {
		if scanner == nil {
			return fmt.Errorf("%s already exists; run stackbridge add-project in a terminal to review and replace it", path)
		}
		replace, err := confirmInitReplacement(ctx, scanner, output, path)
		if err != nil {
			return err
		}
		if !replace {
			fmt.Fprintln(output, "Canceled. The existing file was kept.")
			return nil
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(snapshotData) > 0 {
		if err := state.Atomic(a.snapshotPath(name, review.project.ComposeBaseline), snapshotData); err != nil {
			return err
		}
	}
	if previous != nil {
		if err := state.AtomicUpdate(path, previous, []byte(review.draft)); err != nil {
			return fmt.Errorf("replace %s: %w", path, err)
		}
	} else if err := state.AtomicCreate(path, []byte(review.draft)); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if approved {
		fmt.Fprintf(output, "Registered %s at %s.\n", name, protocol.Clean(path))
	} else {
		fmt.Fprintf(output, "Draft saved to %s. Review it, then rename it to %s.toml to enable.\n", protocol.Clean(path), name)
	}
	return nil
}

func existingInitFile(path string) ([]byte, error) {
	if err := config.Secure(path, false); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return os.ReadFile(path)
}

func (r *initReview) prepareDraft() error {
	var draft bytes.Buffer
	if err := toml.NewEncoder(&draft).Encode(r.project); err != nil {
		return err
	}
	for _, file := range r.alternatives {
		fmt.Fprintf(&draft, "# Alternative Compose file: %q\n", protocol.Clean(file))
	}
	for _, refusal := range r.refusals {
		fmt.Fprintf(&draft, "# WARNING [%s]: %s (%s)\n", refusal.Rule, protocol.Clean(refusal.Detail), protocol.Clean(refusal.Service))
		if exception, offered := r.exceptions[refusal]; offered && exception.Danger() {
			fmt.Fprintln(&draft, "# Run stackbridge add-project interactively and choose w to review this exception.")
			continue
		}
		switch refusal.Rule {
		case "mount-outside-project":
			fmt.Fprintln(&draft, "# allow.mounts = []  # Read-only exception; review the exact path.")
		case "engine-socket":
			fmt.Fprintln(&draft, "# Engine sockets cannot be allowed.")
		case "cap_add":
			fmt.Fprintf(&draft, "# allow.cap_add = [%q]  # Grants extra container privileges.\n", protocol.Clean(refusal.Detail))
		case "external-volumes", "external-networks":
			fmt.Fprintf(&draft, "# allow.%s = []  # Explicitly grants access to an existing engine resource.\n", strings.ReplaceAll(refusal.Rule, "-", "_"))
		default:
			fmt.Fprintln(&draft, "# Review the Compose configuration before enabling this project.")
		}
	}
	for _, job := range r.jobs {
		fmt.Fprintf(&draft, "# Job suggestion %q detected from %s.\n", job.name, job.marker)
	}
	r.draft = draft.String()
	return nil
}

func inventory(model check.Model) (services, images, profiles []string) {
	services, images, profiles = []string{}, []string{}, []string{}
	for _, name := range check.Keys(check.Object(model["services"])) {
		service := check.Object(check.Object(model["services"])[name])
		services = append(services, name)
		image := check.Image(check.Text(service["image"]))
		if _, exists := service["build"]; exists {
			image = "build:local"
		}
		if image != "" {
			images = addUnique(images, image)
		}
		for _, profile := range check.Strings(service["profiles"]) {
			profiles = addUnique(profiles, profile)
		}
	}
	slices.Sort(images)
	slices.Sort(profiles)
	return services, images, profiles
}

func publishedPorts(model check.Model) []string {
	var ports []string
	for _, service := range check.Keys(check.Object(model["services"])) {
		for _, raw := range check.List(check.Object(check.Object(model["services"])[service])["ports"]) {
			port := check.Object(raw)
			ports = append(ports, fmt.Sprintf("%s %s:%s → %s", service, check.Text(port["host_ip"]), check.Text(port["published"]), check.Text(port["target"])))
		}
	}
	return ports
}

type jobSuggestion struct {
	marker, name, service string
	argv                  []string
}

func suggestJobs(p config.Project, services check.Model) []jobSuggestion {
	markers := []struct {
		file, label string
		argv        []string
	}{
		{"alembic.ini", "alembic", []string{"alembic", "upgrade", "head"}},
		{"manage.py", "django", []string{"python", "manage.py", "migrate"}},
		{"prisma/schema.prisma", "prisma", []string{"npx", "prisma", "migrate", "deploy"}},
		{"bin/rails", "rails", []string{"bin/rails", "db:migrate"}},
	}
	var jobs []jobSuggestion
	for _, service := range check.Keys(services) {
		if !protocol.Name.MatchString(service) {
			continue
		}
		build := check.Object(check.Object(services[service])["build"])
		context := check.Text(build["context"])
		if build == nil || !config.Within(p.Dir, context) {
			continue
		}
		for _, marker := range markers {
			name := "migrate-" + marker.label + "-" + service
			if !protocol.Name.MatchString(name) {
				continue
			}
			rel, err := filepath.Rel(p.Dir, filepath.Join(context, marker.file))
			if err != nil {
				continue
			}
			if _, err := protocol.ReadBelow(p.Dir, rel, 1<<20); err != nil {
				continue
			}
			jobs = append(jobs, jobSuggestion{
				marker: marker.file, name: name, service: service, argv: marker.argv,
			})
		}
	}
	return jobs
}

func tomlStrings(values []string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = fmt.Sprintf("%q", protocol.Clean(value))
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func (a App) Diff(ctx context.Context, p config.Project, out io.Writer) error {
	profiles := a.allProfiles(p)
	model, _, err := a.Engine.Render(ctx, p, profiles)
	if err != nil {
		return err
	}
	services, images, actualProfiles := inventory(model)
	fmt.Fprintln(out, "Suggested project entries:")
	for _, entry := range []struct {
		key          string
		have, actual []string
	}{
		{"services", p.Services, services}, {"images", p.Images, images}, {"profiles", p.Profiles, actualProfiles},
	} {
		fmt.Fprintf(out, "%s = %s\n", entry.key, tomlStrings(entry.actual))
		matches := func(pattern, value string) bool { return pattern == value }
		if entry.key == "images" {
			matches = check.Matches
		}
		for _, value := range entry.actual {
			if !slices.ContainsFunc(entry.have, func(pattern string) bool { return matches(pattern, value) }) {
				fmt.Fprintf(out, "  # new %s: %q\n", entry.key, protocol.Clean(value))
			}
		}
		for _, pattern := range entry.have {
			if !slices.ContainsFunc(entry.actual, func(value string) bool { return matches(pattern, value) }) {
				fmt.Fprintf(out, "  # removed %s: %q\n", entry.key, protocol.Clean(pattern))
			}
		}
	}
	refusals := check.Validate(p, model, actualProfiles)
	fmt.Fprintf(out, "Published ports: %s\n", protocol.Clean(strings.Join(publishedPorts(model), ", ")))
	for _, refusal := range refusals {
		fmt.Fprintf(out, "%s %s: %s\n", refusal.Rule, protocol.Clean(refusal.Service), protocol.Clean(refusal.Detail))
	}
	return nil
}

func (a App) Projects(output io.Writer) error {
	projects, failures, err := a.Config.Projects()
	if err != nil {
		return err
	}
	proposals, err := a.proposals()
	if err != nil {
		return err
	}
	counts := map[string]int{}
	for _, proposal := range proposals {
		if pending(proposal) {
			counts[proposal.Request.Project]++
		}
	}
	for _, name := range sortedKeys(projects) {
		fmt.Fprintf(output, "%s\t%s\t%d pending\n", name, protocol.Clean(projects[name].Dir), counts[name])
	}
	for _, name := range sortedKeys(failures) {
		fmt.Fprintf(output, "%s\tload error: %s\t%d pending\n", protocol.Clean(name), protocol.Clean(failures[name]), counts[name])
	}
	return nil
}
