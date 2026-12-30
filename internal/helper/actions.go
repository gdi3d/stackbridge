package helper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"stackbridge/internal/activity"
	"stackbridge/internal/check"
	"stackbridge/internal/compose"
	"stackbridge/internal/config"
	"stackbridge/internal/engine"
	"stackbridge/internal/gitref"
	"stackbridge/internal/protocol"
	"stackbridge/internal/state"
)

type App struct {
	Config       config.Config
	Engine       engine.Engine
	Transport    *protocol.Dir
	activity     serveActivity
	resumeDigest string
}

func New(ctx context.Context, cfg config.Config, additionalRoots ...string) (App, error) {
	projects, _, err := cfg.Projects()
	if err != nil {
		return App{}, err
	}
	roots := make([]string, 0, len(projects)+len(additionalRoots))
	for _, project := range projects {
		roots = append(roots, project.Dir)
	}
	for _, root := range additionalRoots {
		canonical, err := config.Canonical(root)
		if err != nil {
			return App{}, err
		}
		roots = append(roots, canonical)
	}
	// Podman can initialize its rootless runtime before the Compose provider
	// prints its version. Give it time on busy machines while keeping detection
	// bounded and respecting a shorter configured command timeout.
	ctx, cancel := context.WithTimeout(ctx, min(time.Minute, cfg.Helper.Timeout))
	defer cancel()
	runner, err := (compose.Runner{Settings: cfg.Helper, Audit: state.Audit(cfg.Helper.State), ProjectRoots: roots}).Detect(ctx)
	app := App{Config: cfg, Engine: engine.Engine{Runner: runner}}
	if err != nil {
		return app, err
	}
	app.Config.Helper = runner.Settings
	return app, runner.Audit.Log("config-load", "", map[string]any{
		"engine": runner.Settings.Engine, "provider": runner.Provider, "compose": runner.Settings.Compose,
	})
}

type launchArgs struct {
	Commit   string   `json:"commit"`
	Branch   string   `json:"branch"`
	Build    bool     `json:"build"`
	Profiles []string `json:"profiles"`
	Files    []string `json:"compose_files"`
}

type logArgs struct {
	Service    string `json:"service"`
	Lines      *int   `json:"lines"`
	Since      string `json:"since"`
	Timestamps bool   `json:"timestamps"`
}

func refuse(result *protocol.Result, rule, detail string) {
	result.Status = "refused"
	result.Refusals = append(result.Refusals, protocol.Refusal{Rule: rule, Detail: detail})
}

func failed(result *protocol.Result, ctx context.Context, output compose.Output, err error) {
	result.Status = "error"
	result.ExitCode = output.Code
	if output.Timeout || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		result.Status = "timeout"
	}
	if output.Text != "" {
		result.Output = output.Text
	} else if err != nil {
		result.Output = err.Error()
	}
}

func (a App) Action(ctx context.Context, p config.Project, request protocol.Request, result *protocol.Result) {
	timeout := a.Config.Helper.Timeout
	if request.Action == "up" {
		timeout = 20 * time.Minute
	}
	if request.Action != "job" {
		bounded, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		ctx = bounded
	}
	parse := func(target any) bool {
		if err := protocol.Strict(request.Args, target); err != nil {
			refuse(result, "invalid-args", err.Error())
			return false
		}
		return true
	}
	switch request.Action {
	case "up":
		var args launchArgs
		if parse(&args) {
			a.launch(ctx, p, request, args, "", result)
		}
	case "start", "rebuild":
		var args struct {
			Service string   `json:"service"`
			Commit  string   `json:"commit"`
			Files   []string `json:"compose_files"`
		}
		if parse(&args) {
			// A service name is passed as a positional Compose argument.
			if !protocol.Name.MatchString(args.Service) {
				refuse(result, "unknown-service", args.Service)
				return
			}
			a.launch(ctx, p, request, launchArgs{Commit: args.Commit, Build: request.Action == "rebuild", Files: args.Files}, args.Service, result)
		}
	case "check":
		var args struct {
			Profiles []string `json:"profiles"`
			Files    []string `json:"compose_files"`
		}
		if parse(&args) && validateRequestedComposeFiles(p.Files, args.Files, result) {
			var model check.Model
			var ok bool
			if protocol.ID.MatchString(request.ID) {
				var snapshot composeSnapshot
				snapshot, ok = a.prepareReview(ctx, p, args.Profiles, args.Files, result)
				ok = ok && a.requireComposeApproval(ctx, p, request, snapshot, args.Files, result)
				model = snapshot.Model
				if ok {
					ok = checkComposeAllowlist(p, snapshot, result)
				}
			} else {
				if args.Files != nil {
					p.Files = args.Files
				}
				model, ok = a.check(ctx, p, args.Profiles, result)
			}
			if ok {
				result.Data = check.Model{"services": check.Keys(check.Object(model["services"]))}
				result.Output = fmt.Sprintf("would start %d services", len(check.Object(model["services"])))
			}
		}
	case "down":
		if parse(&struct{}{}) {
			out, err := a.down(ctx, p)
			result.Output = out.Text
			if err != nil {
				failed(result, ctx, out, err)
			}
		}
	case "reset-data":
		var args struct {
			Confirm string `json:"confirm"`
		}
		if parse(&args) {
			if !p.AllowReset || args.Confirm != "reset-data:"+p.Name {
				refuse(result, "reset-not-authorized", "allow_reset_data and matching confirmation are required")
			} else {
				a.reset(ctx, p, result)
			}
		}
	case "prune":
		if parse(&struct{}{}) {
			a.prune(ctx, p, result)
		}
	case "status", "stats":
		if parse(&struct{}{}) {
			a.inspectAction(ctx, p, request.Action, "", logArgs{}, result)
		}
	case "health", "restart", "stop":
		var args struct {
			Service string `json:"service"`
		}
		if parse(&args) {
			if request.Action != "health" && args.Service == "" {
				refuse(result, "unknown-service", "service is required")
				return
			}
			a.inspectAction(ctx, p, request.Action, args.Service, logArgs{}, result)
		}
	case "logs":
		var args logArgs
		if parse(&args) {
			if args.Service == "" {
				refuse(result, "unknown-service", "service is required")
				return
			}
			a.inspectAction(ctx, p, request.Action, args.Service, args, result)
		}
	case "build-logs":
		var args struct {
			ID    string `json:"id"`
			Lines *int   `json:"lines"`
		}
		if !parse(&args) {
			return
		}
		lines := min(100, p.LogLines)
		if args.Lines != nil {
			lines = *args.Lines
		}
		if lines < 1 || lines > p.LogLines {
			refuse(result, "log-lines", fmt.Sprintf("lines must be between 1 and %d", p.LogLines))
			return
		}
		var output strings.Builder
		if err := a.BuildLogs(ctx, p.Name, args.ID, lines, false, false, &output); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				refuse(result, "no-build-log", "no captured build matches this request")
			} else {
				failed(result, ctx, compose.Output{}, err)
			}
			return
		}
		result.Output = output.String()
	case "job":
		var args struct {
			Name string `json:"name"`
		}
		if parse(&args) {
			job, ok := p.Jobs[args.Name]
			if !ok {
				refuse(result, "unknown-job", args.Name)
			} else if !job.IsEnabled() {
				a.requestJobEnable(ctx, p, request, args.Name, job, result)
			} else {
				a.job(ctx, p, job, result)
			}
		}
	case "propose":
		a.propose(ctx, p, request, result)
	default:
		refuse(result, "unknown-action", request.Action)
	}
}

func validService(p config.Project, name string) bool {
	return protocol.Name.MatchString(name) && slices.Contains(p.Services, name)
}

func (a App) check(ctx context.Context, p config.Project, profiles []string, result *protocol.Result) (check.Model, bool) {
	for _, profile := range profiles {
		if !protocol.Name.MatchString(profile) || !slices.Contains(p.Profiles, profile) {
			refuse(result, "unknown-profile", profile)
			if result.Proposal == nil && protocol.Name.MatchString(profile) {
				result.Proposal = ProposalArgs{Kind: "profile", Name: profile}
			}
		}
	}
	if result.Status == "refused" {
		return nil, false
	}
	model, output, err := a.Engine.Render(ctx, p, profiles)
	if err != nil {
		failed(result, ctx, output, err)
		return nil, false
	}
	result.Refusals = check.Validate(p, model, profiles)
	if len(result.Refusals) > 0 {
		result.Status = "refused"
		for _, refusal := range result.Refusals {
			switch refusal.Rule {
			case "unknown-service":
				result.Proposal = ProposalArgs{Kind: "service", Name: refusal.Service}
			case "unknown-image":
				if refusal.Detail != "" {
					result.Proposal = ProposalArgs{Kind: "image", Pattern: refusal.Detail}
				}
			}
			if result.Proposal != nil {
				break
			}
		}
		return nil, false
	}
	return model, true
}

type checked struct {
	Path     string
	Profiles []string
	Volumes  []string
	OneShots []string `json:",omitempty"`
}

func (a App) lastPath(p config.Project) string {
	return filepath.Join(a.Config.Helper.SnapshotsDir(), p.Name, "last.json")
}

func (a App) launch(ctx context.Context, p config.Project, request protocol.Request, args launchArgs, service string, result *protocol.Result) {
	if !validateRequestedComposeFiles(p.Files, args.Files, result) {
		return
	}
	if args.Build && !p.AllowBuild {
		refuse(result, "build-not-authorized", "allow_build is disabled")
		return
	}
	if !gitref.Hash.MatchString(args.Commit) {
		refuse(result, "invalid-commit", "a full 40- or 64-digit commit hash is required")
		return
	}
	head, err := (gitref.Reader{Project: p.Dir, Common: p.GitCommon}).Head()
	if err != nil || !strings.EqualFold(head.Commit, args.Commit) || args.Branch != "" && head.Branch != args.Branch {
		result.Data = head
		detail := "checked-out commit or branch does not match the request"
		if err != nil {
			detail = err.Error()
		}
		refuse(result, "commit-mismatch", detail)
		return
	}
	snapshot, ok := a.prepareReview(ctx, p, args.Profiles, args.Files, result)
	if !ok {
		return
	}
	model := snapshot.Model
	args.Profiles = snapshot.Profiles
	services := check.Object(model["services"])
	if len(services) == 0 || service != "" && services[service] == nil {
		refuse(result, "service-not-running", "no requested services in the rendered Compose file")
		return
	}
	if !a.requireComposeApproval(ctx, p, request, snapshot, args.Files, result) ||
		a.takeGrants(&p, result) != nil || !checkComposeAllowlist(p, snapshot, result) {
		return
	}
	a.phase(request, "Configuration validated")
	imageServices := services
	if service != "" {
		imageServices = check.Model{service: services[service]}
	}
	if !p.AllowBuild && !a.useLocalBuildImages(ctx, p, imageServices, result) {
		return
	}
	path, err := a.Engine.Freeze(p, model)
	if err != nil {
		failed(result, ctx, compose.Output{}, err)
		return
	}
	if err := a.Engine.CheckNames(ctx, p, model); err != nil {
		refuse(result, "resource-ownership", err.Error())
		return
	}
	a.phase(request, "Resource ownership checked")
	var beforeStart map[string]bool
	if request.Action == "start" {
		containers, err := a.Engine.Containers(ctx, p)
		if err != nil {
			failed(result, ctx, compose.Output{}, err)
			return
		}
		beforeStart = make(map[string]bool)
		for _, container := range containers {
			if container.Service == service {
				beforeStart[container.ID] = container.Running()
			}
		}
	}
	if service == "" {
		if output, err := a.down(ctx, p); err != nil {
			failed(result, ctx, output, err)
			return
		}
		a.phase(request, "Previous containers stopped")
	}
	argsUp := []string{"up", "-d"}
	if args.Build {
		argsUp = append(argsUp, "--build")
	} else if !p.AllowBuild || request.Action == "start" {
		argsUp = append(argsUp, "--no-build")
	}
	if service == "" {
		argsUp = append(argsUp, "--remove-orphans")
	} else {
		argsUp = append(argsUp, "--no-deps", service)
	}
	var volumes []string
	resources := check.Object(model["volumes"])
	for _, key := range check.Keys(resources) {
		item := check.Object(resources[key])
		if item["external"] != true {
			volumes = append(volumes, check.Text(item["name"]))
		}
	}
	current := checked{Path: path, Profiles: args.Profiles, Volumes: volumes, OneShots: oneShotServices(services)}
	var previous checked
	if service != "" && state.Load(a.lastPath(p), &previous) == nil {
		for _, volume := range previous.Volumes {
			if !slices.Contains(current.Volumes, volume) {
				current.Volumes = append(current.Volumes, volume)
			}
		}
		// A single-service launch must not replace the full stack's teardown file.
		current.Path, current.Profiles, current.OneShots = previous.Path, previous.Profiles, previous.OneShots
	}
	if err := state.JSON(a.lastPath(p), current); err != nil {
		failed(result, ctx, compose.Output{}, err)
		return
	}
	var capture *buildCapture
	var writer io.Writer
	if protocol.ID.MatchString(request.ID) {
		capture, err = a.startBuildLog(p, request, args.Commit, model)
		if err != nil {
			failed(result, ctx, compose.Output{}, err)
			return
		}
		writer = capture
	}
	if request.Action == "start" {
		a.phase(request, "Starting "+service+" (output in build-logs)")
	} else {
		a.phase(request, "Building images and starting services (output in build-logs)")
	}
	out, startErr := a.Engine.ReplayLogged(ctx, p, path, args.Profiles, argsUp, writer)
	if capture != nil {
		if err := capture.finish(out.Code); err != nil {
			a.activity.line(reviewWarning, "Build log", err.Error())
		}
		out.Text = tailText(string(capture.tail), 30)
	}
	if startErr != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.Config.Helper.Timeout)
		defer cancel()
		var cleanupErr error
		if beforeStart != nil {
			cleanupErr = a.rollbackServiceStart(cleanup, p, service, beforeStart)
		} else {
			cleanupErr = a.cleanupLaunch(cleanup, p, checked{Path: path, Profiles: args.Profiles}, service)
		}
		failed(result, ctx, out, startErr)
		if cleanupErr != nil {
			result.Refusals = append(result.Refusals, protocol.Refusal{Rule: "cleanup-failed", Detail: cleanupErr.Error()})
		}
		if capture != nil {
			tail := strings.TrimSpace(tailText(string(capture.tail), 12))
			if a.activity.human != nil {
				lines := []string{activity.Indent + "Compose failed"}
				for line := range strings.SplitSeq(tail, "\n") {
					if line != "" {
						lines = append(lines, activity.Indent+"  "+protocol.Clean(line))
					}
				}
				lines = append(lines, activity.Indent+"Build log: stackbridge build-logs "+p.Name)
				a.activity.requestLine(p.Name, request.ID, request.Action, time.Now(), false, strings.Join(lines, "\n"))
			} else {
				a.activity.line(reviewNegative, "Compose failed", fmt.Sprintf("%s · %s", p.Name, request.ID))
				for line := range strings.SplitSeq(tail, "\n") {
					if line != "" {
						a.activity.line(reviewNegative, "  ", line)
					}
				}
				a.activity.line(reviewAccent, "Build log", fmt.Sprintf("stackbridge build-logs %s --id %s", p.Name, request.ID))
			}
		}
		return
	}
	containers, inspectErr := a.Engine.Containers(ctx, p)
	var violations []protocol.Refusal
	if inspectErr != nil {
		violations = append(violations, protocol.Refusal{Rule: "actual-inspect", Detail: inspectErr.Error()})
	}
	for _, container := range containers {
		if service == "" || container.Service == service {
			violations = append(violations, container.Verify(p)...)
		}
	}
	for _, violation := range engine.VerifyNamespaces(containers) {
		if service == "" || violation.Service == service {
			violations = append(violations, violation)
		}
	}
	for name := range services {
		if (service == "" || service == name) && !slices.ContainsFunc(containers, func(c engine.Container) bool { return c.Service == name }) {
			violations = append(violations, protocol.Refusal{Rule: "actual-missing-service", Service: name, Detail: "no container found after start"})
		}
	}
	if len(violations) > 0 {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.Config.Helper.Timeout)
		defer cancel()
		cleanupErr := a.cleanupLaunch(cleanup, p, checked{Path: path, Profiles: args.Profiles}, service)
		auditErr := a.Engine.Audit.Log("post-start-violation", p.Name, map[string]any{"severity": "alert", "violations": violations, "cleanup_error": fmt.Sprint(cleanupErr)})
		result.Refusals = violations
		failed(result, ctx, out, errors.Join(errors.New("stack failed post-start verification"), cleanupErr, auditErr))
		if cleanupErr != nil {
			result.Refusals = append(result.Refusals, protocol.Refusal{Rule: "cleanup-failed", Detail: cleanupErr.Error()})
		}
		return
	}
	if request.Action == "start" {
		containers = slices.DeleteFunc(containers, func(c engine.Container) bool { return c.Service != service })
	}
	result.Output, result.Data = out.Text, statuses(containers)
	result.ActivitySummary = containerSummary(containers, current.OneShots)
}

// Check cached build images before stopping the stack, then disable building
// and pulling for the services that use them.
func (a App) useLocalBuildImages(ctx context.Context, p config.Project, services check.Model, result *protocol.Result) bool {
	separator := "-"
	if a.Engine.Provider == "podman-compose" ||
		slices.Contains(a.Engine.Settings.Compose, "--compatibility") ||
		slices.Contains(a.Engine.Settings.Compose, "--compatibility=true") {
		separator = "_"
	}
	for _, name := range check.Keys(services) {
		service := check.Object(services[name])
		if service["build"] == nil {
			continue
		}
		image := check.Text(service["image"])
		if image == "" {
			image = p.Name + separator + name
		}
		output, err := a.Engine.Engine(ctx, p, "image", "inspect", image)
		if err != nil {
			if ctx.Err() != nil {
				failed(result, ctx, compose.Output{Code: output.Code, Timeout: output.Timeout}, err)
				return false
			}
			result.Status = "refused"
			result.Refusals = append(result.Refusals, protocol.Refusal{
				Rule: "local-image-unavailable", Service: name,
				Detail: fmt.Sprintf("could not find local image %q; allow_build is disabled", image),
			})
			continue
		}
		service["image"] = image
		service["pull_policy"] = "never"
		delete(service, "build")
	}
	return result.Status != "refused"
}

func (a App) rollbackServiceStart(ctx context.Context, p config.Project, service string, before map[string]bool) error {
	containers, err := a.Engine.Containers(ctx, p)
	if err != nil {
		return err
	}
	for _, container := range engine.RemovalOrder(containers) {
		if container.Service != service {
			continue
		}
		wasRunning, existed := before[container.ID]
		switch {
		case !existed:
			_, removeErr := a.Engine.Engine(ctx, p, "container", "rm", "-f", container.ID)
			err = errors.Join(err, removeErr)
		case !wasRunning && container.Running():
			_, stopErr := a.Engine.Engine(ctx, p, "stop", container.ID)
			err = errors.Join(err, stopErr)
		}
	}
	return err
}

func (a App) cleanupLaunch(ctx context.Context, p config.Project, last checked, service string) error {
	if service != "" {
		var output string
		return a.removeContainers(ctx, p, service, &output)
	}
	_, err := a.cleanup(ctx, p, last)
	return err
}

func (a App) removeContainers(ctx context.Context, p config.Project, service string, output *string) error {
	containers, err := a.Engine.Containers(ctx, p)
	if err != nil {
		return err
	}
	for _, container := range engine.RemovalOrder(containers) {
		if service == "" || container.Service == service {
			out, removeErr := a.Engine.Engine(ctx, p, "container", "rm", "-f", container.ID)
			a.appendOutput(output, out.Text)
			err = errors.Join(err, removeErr)
		}
	}
	return err
}

func (a App) cleanup(ctx context.Context, p config.Project, last checked) (compose.Output, error) {
	var out compose.Output
	var downErr error
	if last.Path != "" && a.Engine.Provider != "podman-compose" {
		out, downErr = a.Engine.Replay(ctx, p, last.Path, last.Profiles, []string{"down"})
	}
	downErr = errors.Join(downErr, a.removeContainers(ctx, p, "", &out.Text))
	if a.Engine.Provider == "podman-compose" && downErr == nil {
		networks, err := a.Engine.Labelled(ctx, p, "network")
		if err != nil {
			return out, err
		}
		for _, network := range networks {
			if slices.Contains(p.Allow.Networks, network) {
				continue
			}
			output, err := a.Engine.Engine(ctx, p, "network", "rm", network)
			a.appendOutput(&out.Text, output.Text)
			if err != nil {
				downErr = errors.Join(downErr, err)
			}
		}
	}
	return out, downErr
}

func (a App) down(ctx context.Context, p config.Project) (compose.Output, error) {
	var last checked
	if err := state.Load(a.lastPath(p), &last); err != nil && !errors.Is(err, os.ErrNotExist) {
		return compose.Output{}, err
	}
	return a.cleanup(ctx, p, last)
}

func (a App) appendOutput(target *string, value string) {
	if value == "" || len(*target) >= a.Config.Helper.MaxOutput {
		return
	}
	if *target != "" {
		*target += "\n"
	}
	*target += value
	if len(*target) > a.Config.Helper.MaxOutput {
		const note = "\n[output truncated]"
		*target = (*target)[:a.Config.Helper.MaxOutput-len(note)] + note
	}
}

func statuses(containers []engine.Container) []check.Model {
	result := make([]check.Model, 0, len(containers))
	for _, container := range containers {
		result = append(result, container.Status())
	}
	return result
}

func (a App) inspectAction(ctx context.Context, p config.Project, action, service string, logs logArgs, result *protocol.Result) {
	if service != "" && !validService(p, service) {
		refuse(result, "unknown-service", service)
		return
	}
	containers, err := a.Engine.Containers(ctx, p)
	if err != nil {
		failed(result, ctx, compose.Output{}, err)
		return
	}
	if service != "" {
		containers = slices.DeleteFunc(containers, func(c engine.Container) bool { return c.Service != service })
		if len(containers) == 0 {
			refuse(result, "service-not-running", service+" has no containers")
			return
		}
	}
	switch action {
	case "status":
		result.Data = statuses(containers)
		var last checked
		_ = state.Load(a.lastPath(p), &last)
		result.ActivitySummary = containerSummary(containers, last.OneShots)
	case "health":
		data := make([]check.Model, 0, len(containers))
		for _, container := range containers {
			data = append(data, container.Health())
		}
		result.Data = data
	case "stats":
		args := []string{"stats", "--no-stream", "--format", "json"}
		for _, container := range containers {
			if container.Running() {
				args = append(args, container.ID)
			}
		}
		if len(args) == 4 {
			result.Data = []check.Model{}
			return
		}
		out, err := a.Engine.Engine(ctx, p, args...)
		var data []check.Model
		if err == nil && !out.Truncated {
			if json.Unmarshal([]byte(out.Stdout), &data) != nil {
				for line := range strings.SplitSeq(strings.TrimSpace(out.Stdout), "\n") {
					var item check.Model
					if err = json.Unmarshal([]byte(line), &item); err != nil {
						break
					}
					data = append(data, item)
				}
			}
		}
		if err != nil || out.Truncated {
			failed(result, ctx, compose.Output{Code: out.Code}, errors.New("unable to retrieve complete engine statistics"))
		} else {
			rows := make([]check.Model, 0, len(data))
			for _, row := range data {
				rows = append(rows, statsRow(row))
			}
			result.Data = rows
		}
	case "logs", "restart", "stop":
		args := []string{action}
		if action == "logs" {
			lines := min(200, p.LogLines)
			if logs.Lines != nil {
				lines = *logs.Lines
			}
			if lines < 1 || lines > p.LogLines {
				refuse(result, "log-lines", fmt.Sprintf("lines must be between 1 and %d", p.LogLines))
				return
			}
			args = append(args, "--tail", strconv.Itoa(lines))
			if logs.Since != "" {
				duration, durErr := time.ParseDuration(logs.Since)
				stamp, stampErr := time.Parse(time.RFC3339, logs.Since)
				if durErr == nil && duration >= 0 {
					stamp = time.Now().Add(-duration)
				} else if stampErr != nil {
					refuse(result, "log-since", "since must be a nonnegative duration or RFC 3339 time")
					return
				}
				args = append(args, "--since", stamp.Format(time.RFC3339Nano))
			}
			if logs.Timestamps {
				args = append(args, "--timestamps")
			}
		}
		for _, container := range containers {
			if action == "stop" && !container.Running() {
				switch container.Health()["status"] {
				case "running", "paused", "restarting", "stopping":
				default:
					continue
				}
			}
			out, err := a.Engine.Engine(ctx, p, append(args, container.ID)...)
			a.appendOutput(&result.Output, out.Text)
			if err != nil {
				output := result.Output
				failed(result, ctx, out, err)
				if output != "" {
					result.Output = output
				}
				return
			}
		}
		if action == "stop" {
			result.ActivitySummary = "Service " + service + " stopped"
		}
	}
}

func statsRow(row check.Model) check.Model {
	format := map[string][]string{
		"id": {"ID", "Container", "id"}, "name": {"Name", "name"}, "cpu_percent": {"CPUPerc", "cpu_percent"},
		"memory_use_limit": {"MemUsage", "mem_usage"}, "memory_percent": {"MemPerc", "mem_percent"},
		"network_io": {"NetIO", "net_io"}, "block_io": {"BlockIO", "block_io"}, "pids": {"PIDs", "pids"},
	}
	result := check.Model{}
	for name, keys := range format {
		for _, key := range keys {
			if value, ok := row[key]; ok {
				result[name] = value
				break
			}
		}
	}
	return result
}

func (a App) job(ctx context.Context, p config.Project, job config.Job, result *protocol.Result) {
	if !job.IsEnabled() {
		refuse(result, "job-disabled", "the job must be enabled before it can run")
		return
	}
	if !validService(p, job.Service) {
		refuse(result, "unknown-service", job.Service)
		return
	}
	timeout := a.Config.Helper.Timeout
	if job.Timeout != "" {
		timeout, _ = time.ParseDuration(job.Timeout)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	containers, err := a.Engine.Containers(ctx, p)
	if err != nil {
		failed(result, ctx, compose.Output{}, err)
		return
	}
	index := slices.IndexFunc(containers, func(c engine.Container) bool { return c.Running() && c.Service == job.Service })
	if index < 0 {
		refuse(result, "service-not-running", job.Service)
		return
	}
	args := []string{"exec"}
	if job.User != "" {
		args = append(args, "--user="+job.User)
	}
	if job.Workdir != "" {
		args = append(args, "--workdir="+job.Workdir)
	}
	for _, key := range sortedKeys(job.Env) {
		args = append(args, "--env="+key+"="+job.Env[key])
	}
	args = append(append(args, containers[index].ID), job.Command...)
	out, err := a.Engine.Engine(ctx, p, args...)
	result.Output = out.Text
	if err != nil {
		failed(result, ctx, out, err)
	}
}

func (a App) reset(ctx context.Context, p config.Project, result *protocol.Result) {
	var last checked
	if err := state.Load(a.lastPath(p), &last); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			failed(result, ctx, compose.Output{}, err)
			return
		}
		refuse(result, "no-checked-volumes", "no checked stack with declared named volumes")
		return
	}
	if out, err := a.cleanup(ctx, p, last); err != nil {
		failed(result, ctx, out, err)
		return
	}
	volumes, err := a.Engine.Labelled(ctx, p, "volume")
	if err != nil {
		failed(result, ctx, compose.Output{}, err)
		return
	}
	for _, volume := range volumes {
		if !slices.Contains(last.Volumes, volume) || slices.Contains(p.Allow.Volumes, volume) {
			continue
		}
		out, err := a.Engine.Engine(ctx, p, "volume", "rm", volume)
		a.appendOutput(&result.Output, out.Text)
		if err != nil {
			failed(result, ctx, out, err)
			return
		}
	}
}

func (a App) prune(ctx context.Context, p config.Project, result *protocol.Result) {
	images, err := a.Engine.Labelled(ctx, p, "image")
	if err != nil {
		failed(result, ctx, compose.Output{}, err)
		return
	}
	if len(images) == 0 {
		result.Output = "No identifiable project-owned dangling images; cleanup skipped."
		return
	}
	for _, image := range images {
		out, err := a.Engine.Engine(ctx, p, "image", "rm", "--no-prune", image)
		a.appendOutput(&result.Output, out.Text)
		if err != nil {
			failed(result, ctx, out, err)
			return
		}
	}
}
