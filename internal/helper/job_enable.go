package helper

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"stackbridge/internal/check"
	"stackbridge/internal/compose"
	"stackbridge/internal/config"
	"stackbridge/internal/protocol"
	"stackbridge/internal/state"
)

func jobFingerprint(dir string, job config.Job) string {
	// All fields have fixed JSON representations; the enabled flag is omitted.
	data, _ := json.Marshal(struct {
		Dir string
		Job config.Job
	}{dir, job})
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func (a App) requestJobEnable(ctx context.Context, p config.Project, request protocol.Request, name string, job config.Job, result *protocol.Result) {
	if !validService(p, job.Service) {
		refuse(result, "unknown-service", job.Service)
		return
	}
	fingerprint := jobFingerprint(p.Dir, job)
	proposals, err := a.proposals()
	if err != nil {
		failed(result, ctx, compose.Output{}, err)
		return
	}
	count := 0
	for _, proposal := range proposals {
		if proposal.Request.Project != p.Name || !pending(proposal) {
			continue
		}
		count++
		if proposal.Args.Name == name && proposal.EnableJob == fingerprint {
			refuse(result, "job-review-pending", "Ask the developer to review the existing proposal, then retry.")
			result.Proposal = map[string]string{"id": proposal.ID, "kind": "enable-job", "name": name}
			return
		}
	}
	if count >= 20 {
		refuse(result, "proposal-limit", "at most 20 pending proposals per project")
		return
	}
	proposal := Proposal{ID: "p-" + protocol.RandomID(), Request: request, Args: ProposalArgs{Kind: "enable-job", Name: name},
		Created: time.Now().UTC(), EnableJob: fingerprint}
	if err := a.recordProposal(proposal, result); err != nil {
		failed(result, ctx, compose.Output{}, err)
		return
	}
	result.Output = "The registered job is disabled. Ask the developer to approve enabling it, then retry."
	a.activity.line(reviewWarning, "Needs approval", fmt.Sprintf("%s · enable job %s (%s)", p.Name, name, proposal.ID))
}

func (a App) promptJobEnable(scanner *bufio.Scanner, output io.Writer, proposal Proposal) error {
	if err := a.displayJobEnable(output, proposal); errors.Is(err, errJobChanged) {
		fmt.Fprintf(output, "\nJob %s/%s changed since it was requested. Ask the agent to retry.\n", proposal.Request.Project, proposal.Args.Name)
		return nil
	} else if err != nil {
		return err
	}
	style := terminalReviewStyle(output)
	for {
		if err := style.prompt(output, reviewOption{"a", "Enable (do not run)", reviewPositive},
			reviewOption{"r", "Reject", reviewNegative}, reviewOption{"l", "Review later", reviewAccent}); err != nil {
			return err
		}
		if !scanner.Scan() {
			if err := scanner.Err(); err != nil {
				return err
			}
			return io.EOF
		}
		switch strings.ToLower(strings.TrimSpace(scanner.Text())) {
		case "a", "approve", "enable":
			return a.decide(proposal.ID, "always")
		case "r", "reject":
			return a.decide(proposal.ID, "deny")
		case "", "l", "later":
			return nil
		default:
			fmt.Fprintln(output, "Enter a, r, or l.")
		}
	}
}

func (a App) displayJobEnable(output io.Writer, proposal Proposal) error {
	project, err := a.Config.Project(proposal.Request.Project)
	if err != nil {
		return err
	}
	name := proposal.Args.Name
	job, ok := project.Jobs[name]
	if !ok || job.IsEnabled() || jobFingerprint(project.Dir, job) != proposal.EnableJob || !validService(project, job.Service) {
		return errJobChanged
	}
	style := terminalReviewStyle(output)
	fmt.Fprintln(output, "\n"+style.paint(reviewAccent, fmt.Sprintf("StackBridge: Enable job %s/%s (%s)", project.Name, name, proposal.ID)))
	fmt.Fprintf(output, "  Service: %s\n  Command: %s\n", job.Service, tomlStrings(job.Command))
	if job.User != "" || job.Workdir != "" || len(job.Env) > 0 || job.Timeout != "" {
		fmt.Fprintf(output, "  User: %q  Workdir: %q  Timeout: %q  Environment keys: %s\n",
			job.User, job.Workdir, job.Timeout, tomlStrings(sortedKeys(job.Env)))
	}
	for _, warning := range Warnings(ProposalArgs{Kind: "job", Job: job}, project) {
		fmt.Fprintln(output, " ", style.paint(reviewWarning, "Warning:"), protocol.Clean(warning))
	}
	return nil
}

var (
	falseAssignment = regexp.MustCompile(`=[ \t]*(false)\b`)
	errJobChanged   = errors.New("job changed after it was requested")
)

func enableJobFlag(path, dir, name, fingerprint string) error {
	if err := config.Secure(path, false); err != nil {
		return err
	}
	original, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var typed struct{ Jobs map[string]config.Job }
	if _, err := toml.Decode(string(original), &typed); err != nil {
		return err
	}
	job, ok := typed.Jobs[name]
	if !ok {
		return os.ErrNotExist
	}
	if job.IsEnabled() || jobFingerprint(dir, job) != fingerprint {
		return errJobChanged
	}

	// Find the flag by its semantic effect, so formatting, comments, other
	// false flags, and occurrences in strings are left byte-for-byte intact.
	var expected map[string]any
	if _, err := toml.Decode(string(original), &expected); err != nil {
		return err
	}
	entry := check.Object(check.Object(expected["jobs"])[name])
	if entry["enabled"] != false {
		return errors.New("the job must have an explicit enabled = false flag")
	}
	entry["enabled"] = true
	for _, match := range falseAssignment.FindAllSubmatchIndex(original, -1) {
		start, end := match[2], match[3]
		updated := make([]byte, 0, len(original)-1)
		updated = append(updated, original[:start]...)
		updated = append(updated, "true"...)
		updated = append(updated, original[end:]...)
		var actual map[string]any
		if _, err := toml.Decode(string(updated), &actual); err == nil && reflect.DeepEqual(expected, actual) {
			return state.AtomicUpdate(path, original, updated)
		}
	}
	return errors.New("could not update the job flag without changing other settings")
}

func (a App) applyJobEnable(ctx context.Context, p config.Project, proposal Proposal, result *protocol.Result) {
	name := proposal.Args.Name
	job, ok := p.Jobs[name]
	if proposal.Decision != "always" || !ok || job.IsEnabled() ||
		jobFingerprint(p.Dir, job) != proposal.EnableJob || !validService(p, job.Service) {
		refuse(result, "job-review-stale", "the registered job changed; retry the request")
		return
	}
	path := a.Config.ProjectPath(p.Name)
	err := enableJobFlag(path, p.Dir, name, proposal.EnableJob)
	if errors.Is(err, os.ErrNotExist) {
		path = a.Config.ApprovedPath(p.Name)
		err = enableJobFlag(path, p.Dir, name, proposal.EnableJob)
	}
	if errors.Is(err, errJobChanged) || errors.Is(err, state.ErrFileChanged) || errors.Is(err, os.ErrNotExist) {
		refuse(result, "job-review-stale", "the job or its TOML file changed; retry the request")
		return
	}
	if err != nil {
		failed(result, ctx, compose.Output{}, err)
		return
	}
	if err := a.Engine.Audit.Log("job-enabled", p.Name, map[string]any{
		"job": name, "service": job.Service, "proposal_id": proposal.ID, "file": path,
	}); err != nil {
		failed(result, ctx, compose.Output{}, err)
		return
	}
	result.Output = "Job enabled. Retry the request to run it."
}
