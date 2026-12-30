package helper

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"golang.org/x/term"
	"stackbridge/internal/check"
	"stackbridge/internal/compose"
	"stackbridge/internal/config"
	"stackbridge/internal/protocol"
	"stackbridge/internal/state"
)

type ProposalArgs struct {
	Kind    string `json:"kind"`
	Name    string `json:"name,omitempty"`
	Pattern string `json:"pattern,omitempty"`
	config.Job
	RunNow bool `json:"run_now,omitempty"`
}

type Proposal struct {
	ID        string           `json:"id"`
	Request   protocol.Request `json:"request"`
	Args      ProposalArgs     `json:"proposal"`
	Created   time.Time        `json:"created_at"`
	Decision  string           `json:"decision,omitempty"`
	Reviewer  string           `json:"reviewer,omitempty"`
	DecidedAt time.Time        `json:"decided_at,omitempty"`
	Applying  bool             `json:"applying,omitempty"`
	Result    *protocol.Result `json:"result,omitempty"`
	Compose   *composeChange   `json:"compose_change,omitempty"`
	EnableJob string           `json:"enable_job,omitempty"`
}

type Grant struct {
	Proposal string
	Until    time.Time
	Args     ProposalArgs
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func (a App) proposalDir() string           { return a.Config.Helper.ReviewsDir() }
func (a App) proposalPath(id string) string { return filepath.Join(a.proposalDir(), id+".json") }

func (a App) proposals() ([]Proposal, error) {
	dir := a.proposalDir()
	if err := config.PrivateDir(dir); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var proposals []Proposal
	for _, entry := range entries {
		id, found := strings.CutSuffix(entry.Name(), ".json")
		if !found || !protocol.ID.MatchString(id) {
			continue
		}
		var proposal Proposal
		if err := state.Load(a.proposalPath(id), &proposal); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		proposals = append(proposals, proposal)
	}
	slices.SortFunc(proposals, func(a, b Proposal) int { return a.Created.Compare(b.Created) })
	return proposals, nil
}

func pending(p Proposal) bool {
	return p.Decision == "" && !p.Applying && p.Result == nil && time.Since(p.Created) < 24*time.Hour
}

func (a App) propose(ctx context.Context, p config.Project, request protocol.Request, result *protocol.Result) {
	var args ProposalArgs
	if err := protocol.Strict(request.Args, &args); err != nil {
		refuse(result, "invalid-proposal", err.Error())
		return
	}
	if err := validateProposal(p, args); err != nil {
		refuse(result, "invalid-proposal", err.Error())
		return
	}
	if args.Kind == "profile" {
		model, out, err := a.Engine.Render(ctx, p, []string{args.Name})
		if err != nil {
			failed(result, ctx, out, err)
			return
		}
		found := false
		for _, service := range check.Object(model["services"]) {
			found = found || slices.Contains(check.Strings(check.Object(service)["profiles"]), args.Name)
		}
		if !found {
			refuse(result, "unknown-profile", args.Name)
			return
		}
	}
	proposals, err := a.proposals()
	if err != nil {
		failed(result, ctx, compose.Output{}, err)
		return
	}
	count := 0
	for _, proposal := range proposals {
		if proposal.Request.Project == p.Name && pending(proposal) {
			count++
		}
	}
	if count >= 20 {
		refuse(result, "proposal-limit", "at most 20 pending proposals per project")
		return
	}
	proposal := Proposal{ID: "p-" + protocol.RandomID(), Request: request, Args: args, Created: time.Now().UTC()}
	if err := a.recordProposal(proposal, result); err != nil {
		failed(result, ctx, compose.Output{}, err)
	}
}

func (a App) recordProposal(proposal Proposal, result *protocol.Result) error {
	if err := state.JSON(a.proposalPath(proposal.ID), proposal); err != nil {
		return err
	}
	if err := a.Engine.Audit.Log("proposal-created", proposal.Request.Project, map[string]any{
		"id": proposal.Request.ID, "action": proposal.Request.Action, "proposal_id": proposal.ID, "kind": proposal.Args.Kind,
	}); err != nil {
		return err
	}
	result.Status = "needs_approval"
	result.Proposal = map[string]any{"id": proposal.ID, "args": proposal.Args}
	result.Output = "Ask the developer to run stackbridge review."
	return nil
}

func validateProposal(p config.Project, proposal ProposalArgs) error {
	if proposal.Kind != "job" && (proposal.RunNow || proposal.Service != "" || proposal.User != "" || proposal.Workdir != "" ||
		proposal.Timeout != "" || len(proposal.Command) != 0 || len(proposal.Env) != 0) {
		return errors.New("job fields are valid only for job proposals")
	}
	if proposal.Kind != "image" && proposal.Pattern != "" {
		return errors.New("pattern is valid only for image proposals")
	}
	switch proposal.Kind {
	case "job":
		if !validService(p, proposal.Service) || !protocol.Name.MatchString(proposal.Name) {
			return errors.New("job must name an allowed service and valid job")
		}
		if _, exists := p.Jobs[proposal.Name]; exists {
			return errors.New("job name already exists")
		}
		return proposal.Job.Validate()
	case "service", "profile":
		if !protocol.Name.MatchString(proposal.Name) {
			return errors.New("invalid name")
		}
	case "image":
		if proposal.Name != "" || !check.ValidPattern(proposal.Pattern) {
			return errors.New("invalid image reference or wildcard pattern")
		}
	default:
		return errors.New("proposal kind must be job, service, image, or profile")
	}
	return nil
}

var opaque = regexp.MustCompile(`^[A-Za-z0-9+/_-]{60,}={0,2}$`)

func Warnings(args ProposalArgs, p config.Project) []string {
	var warnings []string
	if args.Kind == "job" && len(args.Command) > 0 {
		cmd := filepath.Base(args.Command[0])
		if slices.Contains([]string{"sh", "bash", "zsh", "dash", "fish", "ksh", "ash", "eval"}, cmd) ||
			slices.ContainsFunc(args.Command[1:], func(arg string) bool { return arg == "-e" || arg == "-c" || arg == "--eval" }) {
			warnings = append(warnings, "shell or possible inline interpreter code")
		}
		if slices.Contains([]string{"curl", "wget", "nc", "netcat", "rm"}, cmd) {
			warnings = append(warnings, "network or destructive command: "+cmd)
		}
		for _, arg := range args.Command {
			if strings.ContainsAny(arg, "|;`>") || strings.Contains(arg, "&&") || strings.Contains(arg, "$(") {
				warnings = append(warnings, "shell metacharacters in argv")
			}
			if len(arg) > 240 || opaque.MatchString(arg) {
				warnings = append(warnings, "long or encoded-looking argument")
			}
		}
	}
	if args.Kind == "image" {
		image := check.Image(args.Pattern)
		registry, _, _ := strings.Cut(image, "/")
		if args.Pattern == "build:local" {
			warnings = append(warnings, "any validated local build in this project")
		} else if !slices.ContainsFunc(p.Images, func(image string) bool { return strings.HasPrefix(check.Image(image), registry+"/") }) {
			warnings = append(warnings, "new registry: "+registry)
		}
		if strings.Contains(args.Pattern, "*") {
			warnings = append(warnings, "wildcard image pattern; use an exact reference when possible")
		}
		if strings.HasSuffix(image, ":latest") {
			warnings = append(warnings, "latest or untagged image")
		}
	}
	return warnings
}

func reviewChoice(answer string, warnings bool) string {
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "o", "once":
		return "once"
	case "a":
		if !warnings {
			return "always"
		}
	case "always":
		return "always"
	case "d", "deny":
		return "deny"
	case "s", "skip":
		return "skip"
	case "q", "quit":
		return "quit"
	}
	return ""
}

func (a App) Review(input *os.File, output io.Writer) error {
	if !term.IsTerminal(int(input.Fd())) {
		return errors.New("review requires an interactive terminal on stdin")
	}
	proposals, err := a.proposals()
	if err != nil {
		return err
	}
	proposals = slices.DeleteFunc(proposals, func(p Proposal) bool { return !pending(p) })
	if len(proposals) == 0 {
		fmt.Fprintln(output, "No pending proposals.")
		return nil
	}
	scanner := bufio.NewScanner(input)
	style := terminalReviewStyle(output)
	for i, proposal := range proposals {
		if proposal.EnableJob != "" {
			if err := a.promptJobEnable(scanner, output, proposal); errors.Is(err, io.EOF) {
				return nil
			} else if err != nil {
				return err
			}
			continue
		}
		if proposal.Compose != nil {
			if err := a.promptComposeReview(scanner, output, proposal); errors.Is(err, io.EOF) {
				return nil
			} else if err != nil {
				return err
			}
			continue
		}
		p, err := a.Config.Project(proposal.Request.Project)
		if err != nil {
			fmt.Fprintln(output, protocol.Clean(err.Error()))
			continue
		}
		warnings := Warnings(proposal.Args, p)
		display, err := json.Marshal(proposal.Args)
		if err != nil {
			return err
		}
		title := fmt.Sprintf("[%d/%d] %s · %s · id %s · %s", i+1, len(proposals),
			p.Name, proposal.Args.Kind, proposal.ID, proposal.Created.Local().Format(time.RFC3339))
		fmt.Fprintf(output, "%s\n  %s\n  Agent-supplied reason: %q\n",
			style.paint(reviewAccent, title), protocol.Clean(string(display)), protocol.Clean(proposal.Request.Reason))
		if len(warnings) == 0 {
			fmt.Fprintln(output, "  ⚠ none")
		}
		for _, warning := range warnings {
			fmt.Fprintln(output, " ", style.paint(reviewWarning, "Warning:"), protocol.Clean(warning))
		}
		always := "a"
		if len(warnings) > 0 {
			always = "always"
		}
		for {
			if err := style.prompt(output, reviewOption{"o", "Once", reviewPositive}, reviewOption{always, "Always", reviewPositive},
				reviewOption{"d", "Deny", reviewNegative}, reviewOption{"s", "Skip", reviewAccent}, reviewOption{"q", "Quit", reviewAccent}); err != nil {
				return err
			}
			if !scanner.Scan() {
				return scanner.Err()
			}
			choice := reviewChoice(scanner.Text(), len(warnings) != 0)
			if choice == "" {
				fmt.Fprintln(output, "Enter a choice (type always in full when warnings are shown).")
				continue
			}
			if choice == "quit" {
				return nil
			}
			if choice != "skip" {
				if err := a.decide(proposal.ID, choice); err != nil {
					return err
				}
				fmt.Fprintln(output, "Decision recorded. The background helper will apply it.")
			}
			break
		}
	}
	return nil
}

func (a App) decide(id, choice string) error {
	reviewer := os.Getenv("USER")
	if reviewer == "" {
		reviewer = fmt.Sprint(os.Geteuid())
	}
	return a.recordDecision(id, choice, reviewer)
}

var ErrReviewClosed = errors.New("proposal already decided or expired")

func (a App) recordDecision(id, choice, reviewer string) error {
	lock, err := state.Lock(filepath.Join(a.proposalDir(), "decisions.lock"), false)
	if err != nil {
		return err
	}
	defer lock.Close()
	var current Proposal
	if err := state.Load(a.proposalPath(id), &current); err != nil {
		return err
	}
	if !pending(current) {
		return ErrReviewClosed
	}
	current.Decision, current.Reviewer, current.DecidedAt = choice, reviewer, time.Now().UTC()
	if err := a.Engine.Audit.Log("review-decision", current.Request.Project, map[string]any{
		"id": current.Request.ID, "action": current.Request.Action,
		"proposal_id": current.ID, "decision": choice, "reviewer": current.Reviewer,
	}); err != nil {
		return err
	}
	return state.JSON(a.proposalPath(id), current)
}

func (a App) applyDecision(ctx context.Context, proposal Proposal, result *protocol.Result) {
	p, err := a.Config.Project(proposal.Request.Project)
	if err != nil {
		refuse(result, "project-not-registered", err.Error())
		return
	}
	if proposal.Decision == "deny" {
		refuse(result, "denied-by-developer", "the developer declined the proposal")
		return
	}
	if proposal.Compose != nil {
		a.applyComposeApproval(ctx, p, proposal, result)
		return
	}
	if proposal.EnableJob != "" {
		a.applyJobEnable(ctx, p, proposal, result)
		return
	}
	if err := validateProposal(p, proposal.Args); err != nil {
		refuse(result, "invalid-proposal", err.Error())
		return
	}
	if proposal.Decision == "always" {
		if err := a.saveApproval(p, proposal); err != nil {
			failed(result, ctx, compose.Output{}, err)
			return
		}
	} else if proposal.Args.Kind != "job" {
		grant := Grant{Proposal: proposal.ID, Until: proposal.DecidedAt.Add(time.Hour), Args: proposal.Args}
		if err := state.JSON(filepath.Join(a.grantsDir(p.Name), proposal.ID+".json"), grant); err != nil {
			failed(result, ctx, compose.Output{}, err)
			return
		}
	}
	if proposal.Args.Kind == "job" && proposal.Args.RunNow {
		a.job(ctx, p, proposal.Args.Job, result)
	}
}

func addUnique(values []string, value string) []string {
	if slices.Contains(values, value) {
		return values
	}
	return append(values, value)
}

func (a App) saveApproval(p config.Project, proposal Proposal) error {
	approved, err := a.Config.Approvals(p.Name)
	if err != nil {
		return err
	}
	switch args := proposal.Args; args.Kind {
	case "job":
		if approved.Jobs == nil {
			approved.Jobs = map[string]config.Job{}
		}
		approved.Jobs[args.Name] = args.Job
	case "service":
		approved.Services = addUnique(approved.Services, args.Name)
	case "profile":
		approved.Profiles = addUnique(approved.Profiles, args.Name)
	case "image":
		approved.Images = addUnique(approved.Images, check.ApprovedPattern(args.Pattern))
	}
	return a.writeApproval(p.Name, approved, proposal)
}

func (a App) writeApproval(project string, approved config.Approved, proposal Proposal) error {
	path := a.Config.ApprovedPath(project)
	var buffer bytes.Buffer
	if old, err := os.ReadFile(path); err == nil {
		for line := range strings.SplitSeq(string(old), "\n") {
			if strings.HasPrefix(line, "# approved_at ") {
				fmt.Fprintln(&buffer, line)
			}
		}
	}
	fmt.Fprintf(&buffer, "# approved_at %s proposal %s kind %s entry %q\n", proposal.DecidedAt.Format(time.RFC3339), proposal.ID,
		proposal.Args.Kind, proposal.Args.Name+proposal.Args.Pattern)
	if err := toml.NewEncoder(&buffer).Encode(approved); err != nil {
		return err
	}
	return state.Atomic(path, buffer.Bytes())
}

func (a App) grantsDir(project string) string {
	return filepath.Join(a.Config.Helper.State, "grants", project)
}

func (a App) consumeGrants(p *config.Project) error {
	dir := a.grantsDir(p.Name)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		var grant Grant
		if err := state.Load(path, &grant); err != nil {
			return err
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		if time.Now().After(grant.Until) {
			continue
		}
		switch args := grant.Args; args.Kind {
		case "service":
			p.Services = addUnique(p.Services, args.Name)
		case "image":
			p.Images = addUnique(p.Images, check.ApprovedPattern(args.Pattern))
		case "profile":
			p.Profiles = addUnique(p.Profiles, args.Name)
		}
	}
	return nil
}
