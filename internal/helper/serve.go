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
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"stackbridge/internal/activity"
	"stackbridge/internal/check"
	"stackbridge/internal/compose"
	"stackbridge/internal/config"
	"stackbridge/internal/protocol"
	"stackbridge/internal/state"
)

type journal struct {
	Request protocol.Request
	Result  protocol.Result
}

type serveActivity struct {
	output io.Writer
	style  reviewStyle
	json   bool
	human  *serveBlocks
}

// Both request queues share this cursor. A heading is reprinted when a
// concurrent request interrupts a block, so a line never appears under the
// wrong request.
type serveBlocks struct {
	mu      sync.Mutex
	current string
}

func (log serveActivity) requestLine(project, id, action string, at time.Time, start bool, body string) {
	log.human.mu.Lock()
	defer log.human.mu.Unlock()
	if start || log.human.current != id {
		icon := "↪"
		if start {
			icon = "→"
		}
		event := map[string]any{"project": project, "action": action, "time": at}
		fmt.Fprintln(log.output, "\n"+activity.Heading(log.output, event, icon))
	}
	if body != "" {
		fmt.Fprintln(log.output, body)
	}
	log.human.current = id
}

func (log serveActivity) line(tone, label, message string) {
	if log.output != nil {
		if log.human != nil {
			log.human.mu.Lock()
			defer log.human.mu.Unlock()
			log.human.current = ""
			fmt.Fprintf(log.output, "%s  %s · %s\n", time.Now().Format(time.DateTime),
				log.style.paint(tone, label), protocol.Clean(message))
			return
		}
		if log.json {
			_ = json.NewEncoder(log.output).Encode(map[string]any{"time": time.Now().UTC(), "event": strings.TrimSpace(label), "message": protocol.Clean(message)})
			return
		}
		event := strings.TrimPrefix(label, "Review: ")
		icon := ""
		switch event {
		case "Request":
			icon = "→"
		case "Progress":
			icon = "↻"
		case "OK", "Listening":
			icon = "✓"
		case "Needs approval":
			icon = "⚠"
		case "Refused", "Timed out", "Error":
			icon = "✗"
		}
		if icon != "" {
			label = strings.TrimSuffix(label, event) + icon + " " + event
		}
		fmt.Fprintf(log.output, "%s stackbridge: %s %s\n", time.Now().Format(time.DateTime),
			log.style.paint(tone, label), protocol.Clean(message))
	}
}

func requestSummary(result protocol.Result) string {
	if result.Project == "" || result.Action == "" {
		return result.ID
	}
	return fmt.Sprintf("%s %.64s (%s)", result.Project, result.Action, result.ID)
}

func requestArguments(request protocol.Request) map[string]any {
	var args map[string]any
	_ = json.Unmarshal(request.Args, &args)
	display := map[string]any{}
	for _, key := range []string{"commit", "branch", "service", "build", "profiles", "name", "lines", "id"} {
		if value, ok := args[key]; ok {
			raw, _ := json.Marshal(value)
			if len(raw) <= 160 {
				display[key] = value
			}
		}
	}
	return display
}

func (a App) phase(request protocol.Request, step string) {
	if log := a.activity; log.human != nil {
		log.requestLine(request.Project, request.ID, request.Action, time.Now(), false,
			activity.Indent+activity.Progress(log.output, step))
	} else {
		log.line(reviewAccent, "Progress", request.Project+" · "+step)
	}
	_ = a.Engine.Audit.Log("progress", request.Project, map[string]any{
		"id": request.ID, "action": request.Action, "step": step,
	})
}

func (log serveActivity) outcome(prefix string, result protocol.Result) {
	if log.human != nil {
		log.requestLine(result.Project, result.ID, result.Action, time.Now(), false,
			activity.Indent+activity.Outcome(log.output, outcomeFields(result), ""))
		return
	}
	label, tone := "Error", reviewNegative
	switch result.Status {
	case "ok":
		label, tone = "OK", reviewPositive
	case "needs_approval":
		label, tone = "Needs approval", reviewWarning
	case "refused":
		label = "Refused"
	case "timeout":
		label = "Timed out"
	}
	detail := requestSummary(result)
	if result.Finished != nil {
		detail += " in " + result.Finished.Sub(result.Started).Round(time.Millisecond).String()
	}
	if summary := outcomeSummary(result); summary != "" {
		detail += " — " + summary
	}
	log.line(tone, prefix+label, detail)
}

func outcomeSummary(result protocol.Result) string {
	var reasons []string
	for _, refusal := range result.Refusals {
		reason := strings.ReplaceAll(refusal.Rule, "-", " ")
		if refusal.Rule == "no-build-log" {
			reason = "No build logs captured yet"
		}
		if !slices.Contains(reasons, reason) {
			reasons = append(reasons, reason)
		}
	}
	if len(reasons) > 0 {
		return strings.Join(reasons, ", ")
	}
	if result.Status == "ok" {
		switch result.Action {
		case "check":
			if data, ok := result.Data.(check.Model); ok {
				if services, ok := data["services"].([]string); ok {
					return fmt.Sprintf("%d services validated", len(services))
				}
			}
		case "up", "rebuild", "status":
			if rows, ok := result.Data.([]check.Model); ok {
				running := 0
				for _, row := range rows {
					if row["state"] == "running" {
						running++
					}
				}
				if len(rows) == 0 {
					return "No containers found"
				}
				return fmt.Sprintf("%d running · %d not running", running, len(rows)-running)
			}
		}
	}
	return ""
}

func outcomeFields(result protocol.Result) map[string]any {
	fields := map[string]any{"id": result.ID, "action": result.Action, "status": result.Status, "exit_code": result.ExitCode}
	if result.Finished != nil {
		fields["duration_ms"] = result.Finished.Sub(result.Started).Milliseconds()
	}
	if summary := outcomeSummary(result); summary != "" {
		fields["summary"] = summary
	}
	if summary := humanOutcomeSummary(result); summary != "" {
		fields["human_summary"] = summary
	}
	return fields
}

func (a App) auditOutcome(result protocol.Result) {
	_ = a.Engine.Audit.Log("result", result.Project, outcomeFields(result))
}

func newResult(request protocol.Request) protocol.Result {
	return protocol.Result{ID: request.ID, Action: request.Action, Project: request.Project, Started: time.Now().UTC(), Status: "pending"}
}

func finish(result *protocol.Result) {
	now := time.Now().UTC()
	result.Finished = &now
}

func (a App) journalPath(id string) string {
	return filepath.Join(a.Config.Helper.State, "requests", id+".json")
}

func (a App) publish(results *protocol.Dir, request protocol.Request, result protocol.Result) error {
	if err := state.JSON(a.journalPath(request.ID), journal{Request: request, Result: result}); err != nil {
		return err
	}
	return results.Write(request.ID+".json", result)
}

func (a App) recover(results *protocol.Dir) error {
	path := filepath.Dir(a.journalPath("unused"))
	if err := config.PrivateDir(path); err != nil {
		return err
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		id, found := strings.CutSuffix(entry.Name(), ".json")
		if !found || !protocol.ID.MatchString(id) {
			continue
		}
		var record journal
		if err := state.Load(a.journalPath(id), &record); err != nil {
			return err
		}
		if record.Result.Status != "pending" {
			continue
		}
		record.Result.Status = "error"
		record.Result.Output = "The helper stopped before recording the outcome. The action was not retried."
		finish(&record.Result)
		if err := a.publish(results, record.Request, record.Result); err != nil {
			return err
		}
	}
	return nil
}

func (a App) Serve(ctx context.Context) error {
	return a.ServeWithReview(ctx, nil, nil)
}

func (a App) ServeWithReview(ctx context.Context, input io.Reader, output io.Writer) error {
	return a.ServeWithActivity(ctx, input, output, false, false)
}

func (a App) ServeWithActivity(ctx context.Context, input io.Reader, output io.Writer, verbose, asJSON bool) error {
	return a.ServeWithOptions(ctx, input, output, ServeOptions{Verbose: verbose, JSON: asJSON})
}

type ServeOptions struct {
	Verbose        bool
	JSON           bool
	Version        string
	DashboardPort  int
	StartDashboard func(context.Context) (func(), error)
	Ready          func() error
}

func (a App) ServeWithOptions(ctx context.Context, input io.Reader, output io.Writer, options ServeOptions) error {
	process := state.ServerProcess{Root: a.Config.Root, Version: options.Version, DashboardPort: options.DashboardPort}
	ctx, server, err := state.StartServer(ctx, a.Config.Helper.State, process)
	if err != nil {
		return fmt.Errorf("another helper may already be running: %w", err)
	}
	defer server.Close()
	root, err := protocol.Open(a.Config.Helper.Shared)
	if err != nil {
		return err
	}
	defer root.Close()
	a.Transport = root
	requests, err := root.Child("requests", true)
	if err != nil {
		return fmt.Errorf("open requests directory: %w", err)
	}
	defer requests.Close()
	results, err := root.Child("results", true)
	if err != nil {
		return fmt.Errorf("open results directory: %w", err)
	}
	if err := a.recover(results); err != nil {
		results.Close()
		return err
	}
	results.Close()
	a.activity = serveActivity{output: os.Stderr, style: terminalReviewStyle(os.Stderr), json: options.JSON}
	if !options.Verbose && !options.JSON {
		a.activity.human = &serveBlocks{}
	}
	if options.Verbose {
		log := a.activity
		a.Engine.Trace = func(project string, argv []string, output *compose.Output, duration time.Duration) {
			quoted := make([]string, len(argv))
			for i, arg := range argv {
				quoted[i] = strconv.Quote(arg)
			}
			detail := project + " · " + strings.Join(quoted, " ")
			if output != nil {
				detail += fmt.Sprintf(" · exit %d in %s", output.Code, duration.Round(time.Millisecond))
			}
			log.line(reviewAccent, "Exec", detail)
		}
	}
	logRequests, err := root.Child(protocol.BuildLogQueue, true)
	if err != nil {
		return fmt.Errorf("open build log requests directory: %w", err)
	}
	defer logRequests.Close()
	logCtx, stopLogs := context.WithCancel(ctx)
	logDone := make(chan struct{})
	go func(server App) {
		defer close(logDone)
		server.serveBuildLogs(logCtx, logRequests)
	}(a)
	defer func() {
		stopLogs()
		<-logDone
	}()
	if err := a.Engine.Audit.Log("startup", "", map[string]any{"engine": a.Config.Helper.Engine, "provider": a.Engine.Provider}); err != nil {
		return err
	}
	if a.activity.human != nil {
		backend := a.Config.Helper.Engine
		if name := composeName(a.Engine.Settings.Compose); name != "" {
			backend += " via " + name
		}
		a.activity.line(reviewPositive, "✓ Listening", backend)
	} else {
		a.activity.line(reviewPositive, "Listening",
			fmt.Sprintf("on %s (%s via %s; provider: %s)", a.Config.Helper.Shared, a.Config.Helper.Engine,
				strings.Join(a.Engine.Settings.Compose, " "), a.Engine.Provider))
	}
	if input != nil {
		reviewCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		go a.watchTerminalReviews(reviewCtx, input, output)
	}
	ticker := time.NewTicker(a.Config.Helper.Poll)
	defer ticker.Stop()
	var events <-chan fsnotify.Event
	var watchErrors <-chan error
	if path := requests.WatchPath(); path != "" {
		if watcher, err := fsnotify.NewWatcher(); err == nil {
			defer watcher.Close()
			if watcher.Add(path) == nil {
				events, watchErrors = watcher.Events, watcher.Errors
			}
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	if options.StartDashboard != nil {
		stop, err := options.StartDashboard(ctx)
		if err != nil {
			return err
		}
		defer stop()
	}
	if err := server.MarkReady(); err != nil {
		return err
	}
	if options.Ready != nil {
		if err := options.Ready(); err != nil {
			return err
		}
	}
	for {
		if ctx.Err() != nil {
			return nil
		}
		if err := a.scan(ctx); err != nil {
			a.activity.line(reviewNegative, "Error", err.Error())
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		case _, ok := <-events:
			if !ok {
				events = nil
			}
		case _, ok := <-watchErrors:
			if !ok {
				watchErrors = nil
			}
		}
	}
}

func (a App) scan(ctx context.Context) error {
	requests, err := a.Transport.Child("requests", false)
	if err != nil {
		return err
	}
	defer requests.Close()
	results, err := a.Transport.Child("results", false)
	if err != nil {
		return err
	}
	defer results.Close()
	if err := a.sweepResults(results); err != nil {
		return err
	}
	if err := a.processDecisions(ctx, results); err != nil {
		return err
	}
	entries, err := requests.Entries(false)
	if err != nil {
		return err
	}
	queued := 0
	for _, entry := range entries {
		if ctx.Err() != nil {
			break
		}
		id, extension := strings.CutSuffix(entry.Name, ".json")
		if !entry.Regular || !extension || !protocol.ID.MatchString(id) {
			if err := a.Engine.Audit.Log("invalid-request-entry", "", map[string]any{"name": protocol.Clean(entry.Name)}); err != nil {
				return err
			}
			_ = requests.Remove(entry.Name)
			if !extension || !protocol.ID.MatchString(id) {
				a.activity.line(reviewNegative, "Refused", fmt.Sprintf("invalid request entry %.128q", entry.Name))
				continue
			}
		}
		if err := a.handle(ctx, requests, results, id, entry, queued >= a.Config.Helper.MaxQueue, false); err != nil {
			a.activity.line(reviewNegative, "Error", fmt.Sprintf("%s: %s", id, err))
		}
		queued++
	}
	return nil
}

func (a App) serveBuildLogs(ctx context.Context, requests *protocol.Dir) {
	results, err := a.Transport.Child("results", false)
	if err != nil {
		a.activity.line(reviewNegative, "Build logs", err.Error())
		return
	}
	defer results.Close()
	ticker := time.NewTicker(min(a.Config.Helper.Poll, time.Second))
	defer ticker.Stop()
	for ctx.Err() == nil {
		entries, err := requests.Entries(false)
		if err != nil {
			a.activity.line(reviewNegative, "Build logs", err.Error())
		}
		for i, entry := range entries {
			if ctx.Err() != nil {
				return
			}
			id, ok := strings.CutSuffix(entry.Name, ".json")
			if !ok || !protocol.ID.MatchString(id) {
				_ = requests.Remove(entry.Name)
				continue
			}
			if err := a.handle(ctx, requests, results, id, entry, i >= a.Config.Helper.MaxQueue, true); err != nil {
				a.activity.line(reviewNegative, "Build logs", err.Error())
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func composeName(command []string) string {
	if len(command) == 0 {
		return ""
	}
	name := filepath.Base(command[0])
	if len(command) > 1 && command[1] == "compose" {
		name += " compose"
	}
	return name
}

func (a App) handle(ctx context.Context, requests, results *protocol.Dir, id string, entry protocol.Entry, overflow, logsOnly bool) error {
	var existing journal
	if err := state.Load(a.journalPath(id), &existing); err == nil {
		_ = requests.Remove(entry.Name)
		if existing.Result.Status == "pending" || existing.Result.Status == "needs_approval" {
			// A second lane must not replace a final result with an older
			// intermediate result read before the original request completed.
			return nil
		}
		// Redelivery republishes the result without repeating host side effects.
		return results.Write(id+".json", existing.Result)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var data []byte
	var err error
	if entry.Regular {
		data, err = requests.Read(entry.Name, a.Config.Helper.MaxRequest)
	} else {
		err = errors.New("request must be a single-link regular file")
	}
	request := protocol.Request{ID: id}
	if err == nil {
		request, err = protocol.Parse(data, id)
		request.ID = id
	}
	result := newResult(request)
	arguments := requestArguments(request)
	fields := map[string]any{
		"id": id, "action": protocol.Clean(request.Action), "reason": request.Reason, "args": arguments,
	}
	if request.Action == "up" || request.Action == "rebuild" || request.Action == "start" {
		fields["engine"] = a.Engine.Settings.Engine
		if name := composeName(a.Engine.Settings.Compose); name != "" {
			fields["compose"] = name
		}
	}
	if err := a.Engine.Audit.Log("request", request.Project, fields); err != nil {
		return err
	}
	if log := a.activity; log.human != nil {
		at, _ := fields["time"].(time.Time)
		log.requestLine(request.Project, request.ID, request.Action, at, true, activity.Arguments(fields))
	} else {
		a.activity.line(reviewAccent, "Request", requestSummary(result))
		for _, key := range check.Keys(arguments) {
			value, _ := json.Marshal(arguments[key])
			a.activity.line(reviewAccent, "  "+key+":", string(value))
		}
	}
	if err != nil {
		refuse(&result, "invalid-request", protocol.Clean(err.Error()))
	} else if overflow {
		refuse(&result, "queue-full", "too many queued requests")
	} else if logsOnly && request.Action != "build-logs" {
		refuse(&result, "wrong-queue", "this queue accepts only build-logs requests")
	}
	record, err := json.Marshal(journal{Request: request, Result: result})
	if err != nil {
		return err
	}
	if err := state.AtomicCreate(a.journalPath(id), record); err != nil {
		if errors.Is(err, os.ErrExist) {
			_ = requests.Remove(entry.Name)
			return nil
		}
		return err
	}
	_ = requests.Remove(entry.Name)
	if result.Status == "pending" {
		if err := results.Write(id+".json", result); err != nil {
			return err
		}
		result.Status = "ok"
		p, err := a.Config.Project(request.Project)
		switch {
		case err != nil:
			refuse(&result, "project-not-registered", protocol.Clean(err.Error()))
		default:
			a.Action(ctx, p, request, &result)
		}
	}
	if result.Status == "refused" {
		if err := a.Engine.Audit.Log("refusal", request.Project, map[string]any{"id": id, "refusals": result.Refusals}); err != nil {
			return err
		}
	}
	finish(&result)
	if err := a.publish(results, request, result); err != nil {
		return err
	}
	a.activity.outcome("", result)
	a.auditOutcome(result)
	return nil
}

func (a App) takeGrants(p *config.Project, result *protocol.Result) error {
	if err := a.consumeGrants(p); err != nil {
		result.Status, result.Output = "error", err.Error()
		return err
	}
	return nil
}

func (a App) sweepResults(results *protocol.Dir) error {
	entries, err := results.Entries(false)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.Regular {
			if err := a.Engine.Audit.Log("invalid-result-entry", "", map[string]any{"name": protocol.Clean(entry.Name)}); err != nil {
				return err
			}
		} else if time.Since(entry.Modified) <= a.Config.Helper.TTL {
			continue
		}
		_ = results.Remove(entry.Name)
	}
	return nil
}

func (a App) processDecisions(ctx context.Context, results *protocol.Dir) error {
	proposals, err := a.proposals()
	if err != nil {
		return err
	}
	for _, proposal := range proposals {
		if ctx.Err() != nil {
			return nil
		}
		if proposal.Result != nil {
			// A publish failure is recoverable without repeating the action.
			var record journal
			err := state.Load(a.journalPath(proposal.Request.ID), &record)
			if errors.Is(err, os.ErrNotExist) || err == nil && record.Result.Status == "needs_approval" {
				if err := a.publish(results, proposal.Request, *proposal.Result); err != nil {
					return err
				}
				a.activity.outcome("Review: ", *proposal.Result)
			} else if err != nil {
				return err
			}
			continue
		}
		if pending(proposal) {
			continue
		}
		proposal, claimed, err := a.claimProposal(proposal.ID)
		if err != nil {
			return err
		}
		if proposal.Result != nil || pending(proposal) {
			continue
		}
		result := newResult(proposal.Request)
		result.Status = "ok"
		switch {
		case !claimed:
			result.Status, result.Output = "error", "Approval outcome unknown after helper stopped; action was not retried."
		case proposal.Decision == "":
			refuse(&result, "proposal-expired", "proposal expired before review")
		default:
			a.applyDecision(ctx, proposal, &result)
		}
		finish(&result)
		if result.Status == "refused" {
			if err := a.Engine.Audit.Log("refusal", proposal.Request.Project,
				map[string]any{"id": proposal.Request.ID, "refusals": result.Refusals}); err != nil {
				return err
			}
		}
		proposal.Result = &result
		if err := state.JSON(a.proposalPath(proposal.ID), proposal); err != nil {
			return err
		}
		if err := a.publish(results, proposal.Request, result); err != nil {
			return err
		}
		a.activity.outcome("Review: ", result)
		a.auditOutcome(result)
	}
	return nil
}

func (a App) claimProposal(id string) (Proposal, bool, error) {
	lock, err := state.Lock(filepath.Join(a.proposalDir(), "decisions.lock"), false)
	if err != nil {
		return Proposal{}, false, err
	}
	defer lock.Close()
	var proposal Proposal
	if err := state.Load(a.proposalPath(id), &proposal); err != nil {
		return proposal, false, err
	}
	if proposal.Result != nil || pending(proposal) || proposal.Applying {
		return proposal, false, nil
	}
	proposal.Applying = true
	err = state.JSON(a.proposalPath(id), proposal)
	return proposal, err == nil, err
}
