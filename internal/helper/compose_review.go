package helper

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"stackbridge/internal/check"
	"stackbridge/internal/compose"
	"stackbridge/internal/config"
	"stackbridge/internal/protocol"
	"stackbridge/internal/state"
)

type composeChange struct {
	Before     string            `json:"before,omitempty"`
	After      string            `json:"after"`
	Profiles   []string          `json:"profiles,omitempty"`
	Files      []string          `json:"compose_files,omitempty"`
	Exceptions []check.Exception `json:"exceptions,omitempty"`
}

type composeSnapshot struct {
	Provider string
	Dir      string
	Profiles []string
	Model    check.Model
	// Omit the registered file order to preserve existing baseline digests.
	Files      []string          `json:"compose_files,omitempty"`
	Exceptions []check.Exception `json:"-"`
}

func (s composeSnapshot) encode() (string, []byte, error) {
	data, err := json.Marshal(s)
	return fmt.Sprintf("%x", sha256.Sum256(data)), data, err
}

func (a App) snapshotPath(project, digest string) string {
	return filepath.Join(a.Config.Helper.SnapshotsDir(), project, "reviews", digest+".json")
}

func alternateComposeFiles(registered, selected []string) []string {
	if selected == nil || slices.Equal(registered, selected) {
		return nil
	}
	return selected
}

func composeBaselineKey(profiles, files []string) string {
	if len(files) == 0 {
		return strings.Join(profiles, ",")
	}
	key, _ := json.Marshal([2][]string{files, profiles})
	return string(key)
}

func baseline(p config.Project, profiles, alternateFiles []string) string {
	if digest := p.ComposeBaselines[composeBaselineKey(profiles, alternateFiles)]; digest != "" {
		return digest
	}
	if len(profiles) == 0 && len(alternateFiles) == 0 {
		return p.ComposeBaseline
	}
	return ""
}

func (a App) prepareReview(ctx context.Context, p config.Project, profiles, files []string, result *protocol.Result) (composeSnapshot, bool) {
	profiles = slices.Clone(profiles)
	slices.Sort(profiles)
	profiles = slices.Compact(profiles)
	if len(profiles) == 0 {
		profiles = nil
	}
	for _, profile := range profiles {
		if !protocol.Name.MatchString(profile) {
			refuse(result, "unknown-profile", profile)
			return composeSnapshot{}, false
		}
	}
	alternateFiles := alternateComposeFiles(p.Files, files)
	if alternateFiles != nil {
		p.Files = alternateFiles
	}
	model, output, err := a.Engine.Render(ctx, p, profiles)
	if err != nil {
		failed(result, ctx, output, err)
		return composeSnapshot{}, false
	}
	p = composeReviewProject(p, model, profiles)
	p.Allow = config.MergeAllow(p.Allow, config.Allow{})
	var exceptions []check.Exception
	for {
		checked := check.CloneModel(model)
		refusals, offers := check.ReviewExceptions(p, checked, profiles)
		if len(refusals) == 0 {
			if err := compose.InlineEnvironment(p, checked); err != nil {
				refuse(result, "env-file", err.Error())
				return composeSnapshot{}, false
			}
			return composeSnapshot{Provider: a.Engine.Provider, Dir: p.Dir, Profiles: profiles, Model: checked, Files: alternateFiles, Exceptions: exceptions}, true
		}
		var additions []check.Exception
		for _, refusal := range refusals {
			exception, offered := offers[refusal]
			if !offered || slices.Contains(exceptions, exception) {
				result.Refusals, result.Status = refusals, "refused"
				return composeSnapshot{}, false
			}
			if !slices.Contains(additions, exception) {
				additions = append(additions, exception)
			}
		}
		p.Allow = applyComposeExceptions(p.Allow, additions)
		exceptions = append(exceptions, additions...)
	}
}

func applyComposeExceptions(allow config.Allow, exceptions []check.Exception) config.Allow {
	review := initReview{project: config.Project{Allow: allow}}
	for _, exception := range exceptions {
		list, _ := exceptionValues(&review.project.Allow, exception)
		review.applyException(exception, addUnique(list, exception.Value))
	}
	return review.project.Allow
}

func composeAdditions(p config.Project, model check.Model, profiles []string) config.Approved {
	services, images, _ := inventory(model)
	return config.Approved{
		Services: slices.DeleteFunc(services, func(name string) bool { return slices.Contains(p.Services, name) }),
		Images: slices.DeleteFunc(images, func(image string) bool {
			return slices.ContainsFunc(p.Images, func(pattern string) bool { return check.Matches(pattern, image) })
		}),
		Profiles: slices.DeleteFunc(slices.Clone(profiles), func(name string) bool { return slices.Contains(p.Profiles, name) }),
	}
}

func checkComposeAllowlist(p config.Project, snapshot composeSnapshot, result *protocol.Result) bool {
	add := composeAdditions(p, snapshot.Model, snapshot.Profiles)
	for _, name := range add.Services {
		refuse(result, "unknown-service", name)
	}
	for _, image := range add.Images {
		refuse(result, "unknown-image", image)
	}
	for _, profile := range add.Profiles {
		refuse(result, "unknown-profile", profile)
	}
	return len(result.Refusals) == 0
}

func composeReviewProject(p config.Project, model check.Model, profiles []string) config.Project {
	add := composeAdditions(p, model, profiles)
	p.Services = append(slices.Clone(p.Services), add.Services...)
	p.Images = append(slices.Clone(p.Images), add.Images...)
	p.Profiles = append(slices.Clone(p.Profiles), add.Profiles...)
	return p
}

func (a App) validateReview(p config.Project, profiles []string, model check.Model, result *protocol.Result) (composeSnapshot, bool) {
	p = composeReviewProject(p, model, profiles)
	result.Refusals = check.Validate(p, model, profiles)
	if len(result.Refusals) > 0 {
		result.Status = "refused"
		return composeSnapshot{}, false
	}
	if err := compose.InlineEnvironment(p, model); err != nil {
		refuse(result, "env-file", err.Error())
		return composeSnapshot{}, false
	}
	return composeSnapshot{Provider: a.Engine.Provider, Dir: p.Dir, Profiles: profiles, Model: model}, true
}

func (a App) requireComposeApproval(ctx context.Context, p config.Project, request protocol.Request, snapshot composeSnapshot, files []string, result *protocol.Result) bool {
	digest, data, err := snapshot.encode()
	if err != nil {
		failed(result, ctx, compose.Output{}, err)
		return false
	}
	before := baseline(p, snapshot.Profiles, snapshot.Files)
	if a.resumeDigest != "" && (digest != a.resumeDigest || len(snapshot.Exceptions) != 0) {
		refuse(result, "compose-review-stale", "the rendered configuration changed before execution; submit a new request to review it")
		return false
	}
	if digest == before && len(snapshot.Exceptions) == 0 {
		return true
	}
	proposals, err := a.proposals()
	if err != nil {
		failed(result, ctx, compose.Output{}, err)
		return false
	}
	count := 0
	for _, proposal := range proposals {
		if proposal.Request.Project != p.Name || !pending(proposal) {
			continue
		}
		count++
		if change := proposal.Compose; change != nil && change.Before == before && change.After == digest {
			refuse(result, "compose-review-pending", "A request is already waiting for review. Do not resubmit it.")
			result.Proposal = map[string]string{"id": proposal.ID, "kind": "compose"}
			return false
		}
	}
	if count >= 20 {
		refuse(result, "proposal-limit", "at most 20 pending proposals per project")
		return false
	}
	if err = state.Atomic(a.snapshotPath(p.Name, digest), data); err != nil {
		failed(result, ctx, compose.Output{}, err)
		return false
	}
	proposal := Proposal{ID: "p-" + protocol.RandomID(), Request: request, Args: ProposalArgs{Kind: "compose"},
		Created: time.Now().UTC(), Compose: &composeChange{Before: before, After: digest, Profiles: snapshot.Profiles, Files: files, Exceptions: snapshot.Exceptions}}
	if err := a.recordProposal(proposal, result); err != nil {
		failed(result, ctx, compose.Output{}, err)
		return false
	}
	result.Output = "Compose configuration needs approval in the serve terminal or stackbridge review. The original request continues after approval."
	result.Proposal = map[string]any{"id": proposal.ID, "kind": "compose"}
	return false
}

func (a App) applyComposeApproval(ctx context.Context, p config.Project, proposal Proposal, result *protocol.Result) {
	change := proposal.Compose
	if !validateRequestedComposeFiles(p.Files, change.Files, result) {
		return
	}
	if baseline(p, change.Profiles, alternateComposeFiles(p.Files, change.Files)) != change.Before {
		refuse(result, "compose-review-stale", "the approved baseline changed; retry the request")
		return
	}
	probe, cancel := context.WithTimeout(ctx, a.Config.Helper.Timeout)
	snapshot, ok := a.prepareReview(probe, p, change.Profiles, change.Files, result)
	cancel()
	if !ok {
		return
	}
	digest, _, err := snapshot.encode()
	if err != nil {
		failed(result, ctx, compose.Output{}, err)
		return
	}
	if digest != change.After || !slices.Equal(snapshot.Exceptions, change.Exceptions) {
		refuse(result, "compose-review-stale", "the rendered configuration changed after review; retry the request")
		return
	}
	approved, err := a.Config.Approvals(p.Name)
	if err != nil {
		failed(result, ctx, compose.Output{}, err)
		return
	}
	add := composeAdditions(p, snapshot.Model, change.Profiles)
	approved.Services = append(approved.Services, add.Services...)
	approved.Images = append(approved.Images, add.Images...)
	approved.Profiles = append(approved.Profiles, add.Profiles...)
	if approved.ComposeBaselines == nil {
		approved.ComposeBaselines = make(map[string]string)
	}
	approved.ComposeBaselines[composeBaselineKey(snapshot.Profiles, snapshot.Files)] = digest
	if len(change.Exceptions) > 0 {
		if approved.Allow == nil {
			approved.Allow = &config.Allow{}
		}
		permissions := applyComposeExceptions(*approved.Allow, change.Exceptions)
		approved.Allow = &permissions
	}
	if err := a.writeApproval(p.Name, approved, proposal); err != nil {
		failed(result, ctx, compose.Output{}, err)
		return
	}
	p, err = a.Config.Project(p.Name)
	if err != nil {
		failed(result, ctx, compose.Output{}, err)
		return
	}
	a.resumeDigest = digest
	a.phase(proposal.Request, "Compose approved; continuing "+proposal.Request.Action)
	a.Action(ctx, p, proposal.Request, result)
}

func reviewField(field string, value any) string {
	if value == nil {
		return "not set"
	}
	switch field {
	case "ports":
		var bindings []string
		for _, item := range check.List(value) {
			port := check.Object(item)
			if port == nil {
				bindings = append(bindings, check.Text(item))
				continue
			}
			ip, published, transport := check.Text(port["host_ip"]), check.Text(port["published"]), check.Text(port["protocol"])
			if ip == "" {
				ip = "*"
			}
			if published == "" {
				published = "auto"
			}
			if transport == "" {
				transport = "tcp"
			}
			bindings = append(bindings, fmt.Sprintf("%s:%s → %s/%s", ip, published, check.Text(port["target"]), transport))
		}
		if len(bindings) == 0 {
			return "none"
		}
		return strings.Join(bindings, ", ")
	case "mem_limit", "memswap_limit":
		if n := check.Memory(check.Text(value)); n >= 1<<20 {
			return fmt.Sprintf("%.3g MiB", float64(n)/(1<<20))
		}
	}
	return check.Text(value)
}

func composeReviewHeading(previous, current composeSnapshot, hasBaseline bool) string {
	if !hasBaseline {
		return "Request to approve Compose configuration"
	}
	old, updated := check.Object(previous.Model["services"]), check.Object(current.Model["services"])
	var added, removed, modified []string
	for name, service := range updated {
		if before, found := old[name]; !found {
			added = append(added, name)
		} else if !reflect.DeepEqual(before, service) {
			modified = append(modified, name)
		}
	}
	for name := range old {
		if _, found := updated[name]; !found {
			removed = append(removed, name)
		}
	}
	var changes []string
	for _, change := range []struct {
		verb, singular string
		names          []string
	}{
		{"add", "a new service", added},
		{"remove", "a service", removed},
		{"modify", "a service", modified},
	} {
		switch len(change.names) {
		case 0:
		case 1:
			changes = append(changes, change.verb+" "+change.singular+": "+protocol.Clean(change.names[0]))
		default:
			changes = append(changes, fmt.Sprintf("%s %d services", change.verb, len(change.names)))
		}
	}
	if len(changes) == 0 {
		return "Request to approve Compose changes"
	}
	return "Request to " + strings.Join(changes, "; ")
}

func (a App) displayComposeReview(output io.Writer, proposal Proposal, detailed bool) error {
	project, change := proposal.Request.Project, proposal.Compose
	var current, previous composeSnapshot
	if err := state.Load(a.snapshotPath(project, change.After), &current); err != nil {
		return err
	}
	if change.Before != "" {
		if err := state.Load(a.snapshotPath(project, change.Before), &previous); err != nil {
			return err
		}
	}
	style := terminalReviewStyle(output)
	heading := composeReviewHeading(previous, current, change.Before != "")
	fmt.Fprintln(output, "\n"+style.paint(reviewWarning, "⚠ "+heading+" · "+protocol.Clean(project)))
	fmt.Fprintf(output, "  Requested action: %s (%s)\n", protocol.Clean(proposal.Request.Action), proposal.Request.ID)
	if len(change.Files) > 0 {
		fmt.Fprintln(output, "  Compose files (in merge order):", protocol.Clean(strings.Join(change.Files, ", ")))
	}
	if len(change.Profiles) > 0 {
		fmt.Fprintln(output, "  Profiles:", strings.Join(change.Profiles, ", "))
	}
	if change.Before == "" {
		fmt.Fprintln(output, "  No approved baseline for this Compose selection.")
	}
	// Report changed fields without printing interpolated environment values,
	// command arguments, or other potentially sensitive configuration.
	hasOtherChanges := false
	for _, kind := range []string{"services", "networks", "volumes", "secrets", "configs"} {
		old, new := check.Object(previous.Model[kind]), check.Object(current.Model[kind])
		for _, name := range check.Keys(old) {
			if _, found := new[name]; !found {
				fmt.Fprintf(output, "  - %s.%s\n", kind, protocol.Clean(name))
			}
		}
		for _, name := range check.Keys(new) {
			prior, found := old[name]
			if !found {
				fmt.Fprintf(output, "  + %s.%s\n", kind, protocol.Clean(name))
			}
			fields := check.Object(new[name])
			before := check.Object(prior)
			for _, field := range check.Keys(fields) {
				showValue := slices.Contains([]string{"image", "ports", "cpus", "mem_limit", "memswap_limit"}, field)
				left, _ := json.Marshal(before[field])
				right, _ := json.Marshal(fields[field])
				if bytes.Equal(left, right) {
					continue
				}
				if !found {
					if showValue {
						fmt.Fprintf(output, "    %s: %s\n", field, protocol.Clean(reviewField(field, fields[field])))
					}
				} else if showValue {
					fmt.Fprintf(output, "  ~ %s.%s.%s: %s → %s\n", kind, protocol.Clean(name), field,
						protocol.Clean(reviewField(field, before[field])), protocol.Clean(reviewField(field, fields[field])))
				} else if detailed {
					fmt.Fprintf(output, "  ~ %s.%s.%s changed\n", kind, protocol.Clean(name), protocol.Clean(field))
				} else {
					hasOtherChanges = true
				}
			}
			for _, field := range check.Keys(before) {
				if _, exists := fields[field]; !exists {
					if detailed || field == "image" || field == "ports" {
						fmt.Fprintf(output, "  - %s.%s.%s\n", kind, protocol.Clean(name), protocol.Clean(field))
					} else {
						hasOtherChanges = true
					}
				}
			}
		}
	}
	if hasOtherChanges {
		fmt.Fprintln(output, "  Other settings also changed. Press d to see the changed fields.")
	}
	for _, exception := range change.Exceptions {
		label, tone := "Permission", reviewWarning
		if exception.Danger() {
			label, tone = "⚠ DANGER", reviewNegative
		}
		_, consequence := exceptionValues(&config.Allow{}, exception)
		fmt.Fprintf(output, "  %s: %s · %s · %s\n", style.paint(tone, label),
			protocol.Clean(exception.Service), protocol.Clean(exception.Field), protocol.Clean(exception.Value))
		if consequence != "" {
			fmt.Fprintln(output, "    "+consequence)
		}
	}
	fmt.Fprintln(output, "  Sensitive values are omitted. Inspect the Compose files for full details.")
	return nil
}

func (a App) promptComposeReview(scanner *bufio.Scanner, output io.Writer, proposal Proposal) error {
	if err := a.displayComposeReview(output, proposal, false); err != nil {
		return err
	}
	style := terminalReviewStyle(output)
	for {
		if err := style.prompt(output, reviewOption{"a", "Approve and continue", reviewPositive},
			reviewOption{"r", "Reject", reviewNegative}, reviewOption{"d", "Show detailed changes", reviewAccent},
			reviewOption{"l", "Review later", reviewAccent}); err != nil {
			return err
		}
		if !scanner.Scan() {
			if err := scanner.Err(); err != nil {
				return err
			}
			return io.EOF
		}
		switch strings.ToLower(strings.TrimSpace(scanner.Text())) {
		case "a", "approve":
			for _, exception := range proposal.Compose.Exceptions {
				label := "Allow permission"
				if exception.Danger() {
					label = "⚠ DANGER — accept risk and allow"
				}
				fmt.Fprintf(output, "\n  %s · %s · %s\n", protocol.Clean(exception.Service), protocol.Clean(exception.Field), protocol.Clean(exception.Value))
				for {
					if err := style.prompt(output, reviewOption{"a", label, reviewWarning},
						reviewOption{"r", "Reject request", reviewNegative}, reviewOption{"l", "Review later (default)", reviewAccent}); err != nil {
						return err
					}
					if !scanner.Scan() {
						if err := scanner.Err(); err != nil {
							return err
						}
						return io.EOF
					}
					switch strings.ToLower(strings.TrimSpace(scanner.Text())) {
					case "a", "approve":
					case "r", "reject":
						return a.decide(proposal.ID, "deny")
					case "", "l", "later":
						return nil
					default:
						fmt.Fprintln(output, "Enter a, r, or l.")
						continue
					}
					break
				}
			}
			if err := a.decide(proposal.ID, "always"); err != nil {
				return err
			}
			fmt.Fprintln(output, "Approval recorded. StackBridge will recheck the configuration and continue the original request.")
			return nil
		case "r", "reject":
			if err := a.decide(proposal.ID, "deny"); err != nil {
				return err
			}
			fmt.Fprintln(output, "Rejection recorded.")
			return nil
		case "l", "later", "":
			fmt.Fprintln(output, "Review later with stackbridge review.")
			return nil
		case "d", "details":
			if err := a.displayComposeReview(output, proposal, true); err != nil {
				return err
			}
		default:
			fmt.Fprintln(output, "Enter a, r, d, or l.")
		}
	}
}

func (a App) watchTerminalReviews(ctx context.Context, input io.Reader, output io.Writer) {
	scanner := bufio.NewScanner(input)
	seen := map[string]bool{}
	ticker := time.NewTicker(a.Config.Helper.Poll)
	defer ticker.Stop()
	for ctx.Err() == nil {
		proposals, err := a.proposals()
		if err != nil {
			fmt.Fprintln(output, "stackbridge:", protocol.Clean(err.Error()))
			return
		}
		for _, proposal := range proposals {
			if ctx.Err() != nil {
				return
			}
			if (proposal.Compose == nil && proposal.EnableJob == "") || !pending(proposal) || seen[proposal.ID] {
				continue
			}
			seen[proposal.ID] = true
			var err error
			if proposal.EnableJob != "" {
				err = a.promptJobEnable(scanner, output, proposal)
			} else {
				err = a.promptComposeReview(scanner, output, proposal)
			}
			if errors.Is(err, io.EOF) {
				return
			} else if err != nil {
				fmt.Fprintln(output, "stackbridge:", protocol.Clean(err.Error()))
			}
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}
