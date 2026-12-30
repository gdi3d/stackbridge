package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
	"stackbridge"
	"stackbridge/internal/compose"
	"stackbridge/internal/config"
	"stackbridge/internal/engine"
	"stackbridge/internal/helper"
	"stackbridge/internal/protocol"
	"stackbridge/internal/state"
)

var version = "0.1.3"

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	syscall.Umask(0077)
	args := os.Args[1:]
	var ready func() error
	if len(args) > 0 && args[0] == detachedServe {
		args[0] = "serve"
		unix.CloseOnExec(3)
		pipe := os.NewFile(3, "startup")
		ready = func() error {
			_, err := pipe.Write([]byte{1})
			pipe.Close()
			return err
		}
	}
	code, err := runWithReady(ctx, args, os.Stdin, os.Stdout, ready)
	if err != nil {
		fmt.Fprintln(os.Stderr, "stackbridge:", protocol.Clean(err.Error()))
	}
	os.Exit(code)
}

type options struct {
	flags *flag.FlagSet
}

func flags(command commandHelp, out io.Writer) options {
	set := flag.NewFlagSet(command.name, flag.ContinueOnError)
	set.SetOutput(io.Discard)
	set.Usage = func() {
		fmt.Fprintf(out, "Usage: stackbridge %s\n\n%s\n", command.syntax(), command.description)
		first := true
		set.VisitAll(func(option *flag.Flag) {
			if first {
				fmt.Fprintln(out, "\nOptions:")
				first = false
			}
			arg, description := flag.UnquoteUsage(option)
			syntax := "--" + option.Name
			if len(option.Name) == 1 {
				syntax = "-" + option.Name
			}
			if arg != "" {
				syntax += " <" + arg + ">"
			}
			if value := option.DefValue; value != "" && value != "false" && value != "0" {
				description += " (default: " + value + ")"
			}
			fmt.Fprintf(out, "  %-21s %s\n", syntax, description)
		})
		if command.name == "request" || command.name == "propose" || command.name == "result" {
			fmt.Fprintf(out, "\nSet %s to the mounted exchange inbox, or pass --dir to override it for this command.\n", protocol.ExchangeInboxEnv)
			if command.name == "request" {
				fmt.Fprintln(out)
				io.WriteString(out, stackbridge.AgentGuide())
			} else if command.name == "propose" {
				fmt.Fprintln(out, `Run "stackbridge agent-help" for proposal kinds, arguments, and examples.`)
			}
		}
	}
	return options{set}
}

// parse permits flags on either side of the positional arguments.
func (o options) parse(args []string) ([]string, error) {
	var positionals, switches []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positionals = append(positionals, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positionals = append(positionals, arg)
			continue
		}
		if arg == "--help" || arg == "-h" {
			o.flags.Usage()
			return nil, flag.ErrHelp
		}
		name, _, inline := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		setting := o.flags.Lookup(name)
		if setting == nil {
			return nil, fmt.Errorf("unknown option %q", arg)
		}
		switches = append(switches, arg)
		boolean, ok := setting.Value.(interface{ IsBoolFlag() bool })
		if !inline && !(ok && boolean.IsBoolFlag()) {
			i++
			if i == len(args) {
				return nil, fmt.Errorf("--%s requires a value", name)
			}
			switches = append(switches, args[i])
		}
	}
	return positionals, o.flags.Parse(switches)
}

func run(ctx context.Context, args []string, input *os.File, out io.Writer) (int, error) {
	return runWithReady(ctx, args, input, out, nil)
}

func runWithReady(ctx context.Context, args []string, input *os.File, out io.Writer, ready func() error) (int, error) {
	if len(args) == 1 && args[0] == "--version" {
		fmt.Fprintf(out, "stackbridge %s\n", version)
		return 0, nil
	}
	if len(args) == 2 && args[0] == "help" {
		args = []string{args[1], "--help"}
	}
	if len(args) == 0 || slices.Contains([]string{"help", "--help", "-h"}, args[0]) {
		usage(out)
		return 0, nil
	}
	command, args := args[0], args[1:]
	help, found := findCommand(command)
	if !found {
		usage(out)
		return 1, fmt.Errorf("unknown command %q", command)
	}
	opts := flags(help, out)
	if command == "request" || command == "propose" {
		return client(ctx, command, opts, args, out)
	}
	var name, projectFilter, composeExecutable, setupEngine, buildID string
	var profiles, composeFiles []string
	selectFile := func(file string) error {
		composeFiles = append(composeFiles, file)
		return nil
	}
	var tail = 20
	var draft, follow, applyCompose, discoverCompose bool
	var auditJSON, verbose, listBuilds bool
	var web, detach bool
	var webUser, webPassword, webPasswordFile, webPortFlag string
	if command == "result" {
		return clientResult(ctx, opts, args, out)
	}
	var root string
	switch command {
	case "agent-help":
	case "status", "stop":
		opts.flags.StringVar(&root, "root", "", "select a host config root by absolute `path` (or set STACKBRIDGE_ROOT)")
	default:
		opts.flags.StringVar(&root, "root", "", "required absolute `path` for host config and state (or set STACKBRIDGE_ROOT)")
	}
	switch command {
	case "setup":
		opts.flags.StringVar(&setupEngine, "engine", "", "engine for initial setup or discovery: auto, docker, or podman")
		opts.flags.BoolVar(&applyCompose, "apply", false, "rediscover and save the engine and Compose command")
		opts.flags.BoolVar(&discoverCompose, "discover", false, "preview a working Compose command without saving it")
		opts.flags.StringVar(&composeExecutable, "executable", "", "test an absolute executable `path` for docker-compose, docker, or podman")
	case "add-project":
		opts.flags.StringVar(&name, "name", "", "registered project name")
		opts.flags.BoolVar(&draft, "draft", false, "save a draft without prompting")
		opts.flags.Func("file", "select a checkout-relative `file` (repeat in merge order)", selectFile)
		opts.flags.Func("f", "short for --file", selectFile)
	case "check":
		opts.flags.Func("file", "select a registered Compose `file` (repeat in merge order)", selectFile)
		opts.flags.Func("f", "short for --file", selectFile)
		opts.flags.Func("profile", "enable profile", func(profile string) error {
			profiles = append(profiles, profile)
			return nil
		})
	case "audit":
		opts.flags.IntVar(&tail, "tail", 20, "number of recent requests or, in verbose/JSON mode, events")
		opts.flags.StringVar(&projectFilter, "project", "", "filter by project")
		opts.flags.BoolVar(&follow, "follow", false, "show new events")
		opts.flags.BoolVar(&auditJSON, "json", false, "emit one raw JSON event per line")
		opts.flags.BoolVar(&verbose, "verbose", false, "include internal commands, paths, and arguments")
	case "serve":
		opts.flags.BoolVar(&detach, "d", false, "start in the background (short for --detach)")
		opts.flags.BoolVar(&detach, "detach", false, "start in the background and write activity to serve.log")
		opts.flags.BoolVar(&web, "web", false, "enable the private dashboard on 127.0.0.1 (requires a username and password)")
		opts.flags.StringVar(&webPortFlag, "web-port", "", "dashboard `port` (or set STACKBRIDGE_WEB_PORT; default: 8787)")
		opts.flags.StringVar(&webUser, "web-user", "", "dashboard username (or set STACKBRIDGE_WEB_USER)")
		opts.flags.StringVar(&webPassword, "web-password", "", "dashboard password, 8–24 characters (or set STACKBRIDGE_WEB_PASSWORD)")
		opts.flags.StringVar(&webPasswordFile, "web-password-file", "", "private file containing the dashboard password")
		opts.flags.BoolVar(&auditJSON, "json", false, "emit structured live activity on stderr")
		opts.flags.BoolVar(&verbose, "verbose", false, "include subprocess commands and arguments in live activity")
	case "build-logs":
		opts.flags.IntVar(&tail, "tail", 0, "show only the last `N` lines")
		opts.flags.BoolVar(&follow, "follow", false, "follow output as it is written")
		opts.flags.BoolVar(&listBuilds, "list", false, "list saved build request IDs and commits")
		opts.flags.StringVar(&buildID, "id", "", "select a specific build by its request `ID`")
	}
	positional, err := opts.parse(args)
	if errors.Is(err, flag.ErrHelp) {
		return 0, nil
	}
	if err != nil {
		return 1, err
	}
	if root == "" {
		root = os.Getenv("STACKBRIDGE_ROOT")
	}
	var credentials dashboardCredentials
	var webPort int
	if web {
		webPort, err = loadDashboardPort(webPortFlag)
		if err != nil {
			return 1, err
		}
		credentials, err = loadDashboardCredentials(webUser, webPassword, webPasswordFile)
		if err != nil {
			return 1, err
		}
	} else if webPortFlag != "" {
		return 1, errors.New("--web-port requires --web")
	} else if webUser != "" || webPassword != "" || webPasswordFile != "" {
		return 1, errors.New("dashboard credential flags require --web")
	}
	want := 0
	if command == "add-project" || command == "diff" || command == "check" || command == "agent-mount" || command == "build-logs" {
		want = 1
	}
	if len(positional) != want {
		return 1, fmt.Errorf("%s requires %d positional arguments", command, want)
	}
	if command == "agent-help" {
		if _, err := io.WriteString(out, stackbridge.AgentGuide()); err != nil {
			return 1, err
		}
		return 0, nil
	}
	if command == "status" || command == "stop" {
		if err := serverControl(ctx, root, command, out); err != nil {
			return 1, err
		}
		return 0, nil
	}
	if root == "" {
		return 1, config.ErrRootRequired
	}
	if command == "paths" {
		if err := showPaths(root, out); err != nil {
			return 1, err
		}
		return 0, nil
	}
	if command == "agent-mount" {
		terminal, ok := out.(*os.File)
		if input == nil || !ok || !term.IsTerminal(int(input.Fd())) || !term.IsTerminal(int(terminal.Fd())) {
			return 1, errors.New("agent-mount requires an interactive terminal")
		}
	}
	if command == "version" {
		fmt.Fprintf(out, "stackbridge %s (%s %s/%s)\n", version, runtime.Version(), runtime.GOOS, runtime.GOARCH)
	}
	if discoverCompose && applyCompose {
		return 1, errors.New("--discover cannot be combined with --apply")
	}
	if !slices.Contains([]string{"", "auto", "docker", "podman"}, setupEngine) {
		return 1, errors.New("--engine must be auto, docker, or podman")
	}
	cfg, err := config.Load(root)
	previewSetup := command == "setup" && !applyCompose && (discoverCompose || composeExecutable != "")
	firstRun := command == "setup" && !previewSetup || command == "add-project" || command == "agent-mount"
	if firstRun && cfg.Dir != "" && errors.Is(err, os.ErrNotExist) {
		initialEngine := setupEngine
		if initialEngine == "" {
			initialEngine = "auto"
		}
		created, setupErr := setupConfig(cfg, initialEngine)
		if setupErr != nil {
			return 1, setupErr
		}
		if created {
			fmt.Fprintf(out, "Created host settings at %s with exchange inbox %s. Project registrations are saved in %s.\n",
				protocol.Clean(filepath.Join(cfg.Dir, "config.toml")), protocol.Clean(cfg.Helper.Shared), protocol.Clean(cfg.ProjectsDir()))
		}
		cfg, err = config.Load(root)
	}
	if err != nil {
		if previewSetup && cfg.Dir != "" && errors.Is(err, os.ErrNotExist) {
			path := filepath.Join(cfg.Dir, "config.toml")
			if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
				return 1, fmt.Errorf("no host configuration at %s; run stackbridge setup", path)
			}
		}
		if command == "version" && errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(out, "Engine/provider: not configured")
			return 0, nil
		}
		return 1, err
	}
	if command == "serve" && detach {
		if ready != nil {
			return 1, errors.New("cannot detach an already detached server")
		}
		if err := startDetached(ctx, cfg, opts.flags, out); err != nil {
			return 1, err
		}
		return 0, nil
	}
	a := helper.App{Config: cfg, Engine: engine.Engine{Runner: compose.Runner{Settings: cfg.Helper, Audit: state.Audit(cfg.Helper.State)}}}
	switch command {
	case "setup":
		err = prepareHost(ctx, cfg, setupEngine, composeExecutable, discoverCompose, applyCompose, out)
	case "agent-mount":
		err = a.ConfigureAgentMount(ctx, positional[0], input, out)
	case "audit":
		err = audit(ctx, cfg.Helper.State, projectFilter, tail, follow, auditJSON, verbose, out)
	case "build-logs":
		if tail < 0 || tail > 10000 || listBuilds && (follow || tail != 0 || buildID != "") {
			return 1, errors.New("use --tail between 0 and 10000; --list cannot be combined with --follow, --tail or --id")
		}
		err = a.BuildLogs(ctx, positional[0], buildID, tail, follow, listBuilds, out)
		if errors.Is(err, os.ErrNotExist) {
			err = errors.New("no captured build matches this project or request ID")
		}
	case "projects":
		err = a.Projects(out)
	case "review":
		err = a.Review(input, out)
	default:
		var roots []string
		if command == "add-project" {
			roots = positional
		}
		a, err = helper.New(ctx, cfg, roots...)
		if err != nil {
			return 1, err
		}
		if command == "serve" {
			var review io.Reader
			if terminal, ok := out.(*os.File); input != nil && ok && term.IsTerminal(int(terminal.Fd())) && term.IsTerminal(int(input.Fd())) {
				review = input
			}
			options := helper.ServeOptions{Verbose: verbose, JSON: auditJSON, DashboardPort: webPort, Ready: ready, Version: version}
			if web {
				options.StartDashboard = func(ctx context.Context) (func(), error) {
					return startDashboard(ctx, a, credentials, webPort)
				}
			}
			err = a.ServeWithOptions(ctx, review, out, options)
			break
		}
		if command == "add-project" {
			var review io.Reader
			if terminal, ok := out.(*os.File); !draft && input != nil && ok && term.IsTerminal(int(terminal.Fd())) && term.IsTerminal(int(input.Fd())) {
				review = input
			}
			err = a.AddProject(ctx, positional[0], name, composeFiles, review, out)
			break
		}
		ctx, cancel := context.WithTimeout(ctx, cfg.Helper.Timeout)
		defer cancel()
		switch command {
		case "version":
			fmt.Fprintf(out, "Engine: %s; Compose command: %s; provider: %s\n",
				a.Engine.Settings.Engine, strings.Join(a.Engine.Settings.Compose, " "), a.Engine.Provider)
		case "diff", "check":
			project, loadErr := a.Config.Project(positional[0])
			if loadErr != nil {
				return 1, loadErr
			}
			if command == "diff" {
				err = a.Diff(ctx, project, out)
			} else {
				data, _ := json.Marshal(map[string][]string{"profiles": profiles, "compose_files": composeFiles})
				request := protocol.Request{Project: project.Name, Action: "check", Args: data}
				result := protocol.Result{Status: "ok", Project: project.Name, Action: "check"}
				a.Action(ctx, project, request, &result)
				return printResult(out, result, false)
			}
		}
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

func client(ctx context.Context, command string, opts options, raw []string, out io.Writer) (int, error) {
	dir := opts.flags.String("dir", os.Getenv(protocol.ExchangeInboxEnv), "path to the mounted exchange inbox")
	wait := opts.flags.Duration("wait", 15*time.Minute, "maximum time the client waits for a result")
	reason := opts.flags.String("reason", "", "explain this request")
	asJSON := opts.flags.Bool("json", false, "print the result as JSON")
	args := map[string]any{}
	opts.flags.Func("arg", "set an action or proposal argument as `key=value` (repeatable)", func(arg string) error {
		key, value, ok := strings.Cut(arg, "=")
		if !ok || !protocol.Name.MatchString(key) {
			return fmt.Errorf("expected --arg key=value, got %q", arg)
		}
		if _, exists := args[key]; exists {
			return fmt.Errorf("duplicate argument %s", key)
		}
		parsed, err := clientValue(key, value)
		if err == nil {
			args[key] = parsed
		}
		return err
	})
	positionals, err := opts.parse(raw)
	if errors.Is(err, flag.ErrHelp) {
		return 0, nil
	}
	if err != nil {
		return 1, err
	}
	if *dir == "" {
		return 1, fmt.Errorf("set %s or pass --dir with the mounted exchange inbox path", protocol.ExchangeInboxEnv)
	}
	if len(positionals) != 2 || *wait <= 0 {
		return 1, errors.New("expected a project and action/kind, and a positive wait")
	}
	project, action := positionals[0], positionals[1]
	if command == "propose" {
		args["kind"], action = action, "propose"
	}
	data, err := json.Marshal(args)
	if err != nil {
		return 1, err
	}
	request := protocol.Request{ID: protocol.RandomID(), Project: project, Action: action, Args: data, Reason: *reason}
	encoded, err := json.Marshal(request)
	if err != nil {
		return 1, err
	}
	if _, err := protocol.Parse(encoded, request.ID); err != nil {
		return 1, err
	}
	path, err := config.Abs(*dir)
	if err != nil {
		return 1, err
	}
	root, err := protocol.Open(path)
	if err != nil {
		return 1, err
	}
	defer root.Close()
	queue := "requests"
	if action == "build-logs" {
		queue = protocol.BuildLogQueue
	}
	requests, err := root.Child(queue, false)
	if err != nil {
		return 1, err
	}
	defer requests.Close()
	if err := requests.Write(request.ID+".json", request); err != nil {
		return 1, err
	}
	return waitResult(ctx, root, request, *wait, *asJSON, out)
}

func clientResult(ctx context.Context, opts options, raw []string, out io.Writer) (int, error) {
	dir := opts.flags.String("dir", os.Getenv(protocol.ExchangeInboxEnv), "path to the mounted exchange inbox")
	wait := opts.flags.Duration("wait", 30*time.Second, "maximum time to wait for the existing request")
	asJSON := opts.flags.Bool("json", false, "print the result as JSON")
	args, err := opts.parse(raw)
	if errors.Is(err, flag.ErrHelp) {
		return 0, nil
	}
	if err != nil {
		return 1, err
	}
	if *dir == "" {
		return 1, fmt.Errorf("set %s or pass --dir with the mounted exchange inbox path", protocol.ExchangeInboxEnv)
	}
	if len(args) != 1 || !protocol.ID.MatchString(args[0]) || *wait <= 0 {
		return 1, errors.New("expected a request ID and a positive wait")
	}
	path, err := config.Abs(*dir)
	if err != nil {
		return 1, err
	}
	root, err := protocol.Open(path)
	if err != nil {
		return 1, err
	}
	defer root.Close()
	return waitResult(ctx, root, protocol.Request{ID: args[0]}, *wait, *asJSON, out)
}

func waitResult(ctx context.Context, root *protocol.Dir, request protocol.Request, wait time.Duration, asJSON bool, out io.Writer) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	announced := false
	for {
		results, err := root.Child("results", false)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return 1, err
		}
		if err == nil {
			payload, err := results.Read(request.ID+".json", 96<<20)
			results.Close()
			if err == nil {
				var result protocol.Result
				if err := json.Unmarshal(payload, &result); err != nil {
					return 1, err
				}
				if result.ID != request.ID || request.Project != "" && (result.Project != request.Project || result.Action != request.Action) {
					return 1, errors.New("result does not match request")
				}
				proposal, _ := result.Proposal.(map[string]any)
				if result.Status == "needs_approval" && proposal["kind"] == "compose" {
					if !announced {
						fmt.Fprintf(os.Stderr, "%s (request %s)\n", protocol.Clean(result.Output), result.ID)
						announced = true
					}
				} else if result.Status != "pending" {
					return printResult(out, result, asJSON)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return 1, err
			}
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return printResult(out, protocol.Result{Status: "timeout", ID: request.ID, Project: request.Project,
					Action: request.Action, Output: "Still waiting for " + request.ID + ". Use stackbridge result " + request.ID + " to check again."}, asJSON)
			}
			return 1, ctx.Err()
		case <-ticker.C:
		}
	}
}

func clientValue(key, value string) (any, error) {
	switch key {
	case "lines":
		return strconv.Atoi(value)
	case "build", "timestamps", "run_now":
		return strconv.ParseBool(value)
	case "command", "profiles", "compose_files":
		if key == "profiles" && !strings.HasPrefix(value, "[") {
			return strings.Split(value, ","), nil
		}
		if key == "compose_files" && !strings.HasPrefix(strings.TrimSpace(value), "[") {
			files := strings.Split(value, ",")
			for i, file := range files {
				files[i] = strings.TrimSpace(file)
			}
			return files, nil
		}
		var values []string
		err := json.Unmarshal([]byte(value), &values)
		return values, err
	case "env":
		var values map[string]string
		err := json.Unmarshal([]byte(value), &values)
		return values, err
	default:
		return value, nil
	}
}

func printResult(out io.Writer, result protocol.Result, asJSON bool) (int, error) {
	if asJSON {
		if err := json.NewEncoder(out).Encode(result); err != nil {
			return 1, err
		}
	} else {
		if result.Output != "" {
			for line := range strings.SplitSeq(strings.TrimSuffix(result.Output, "\n"), "\n") {
				fmt.Fprintln(out, protocol.Clean(line))
			}
		}
		for _, refusal := range result.Refusals {
			fmt.Fprintf(out, "%s %s: %s\n", protocol.Clean(refusal.Rule), protocol.Clean(refusal.Service), protocol.Clean(refusal.Detail))
		}
		for _, field := range []any{result.Data, result.Proposal} {
			if field != nil {
				data, err := json.MarshalIndent(field, "", "  ")
				if err != nil {
					return 1, err
				}
				fmt.Fprintln(out, string(data))
			}
		}
	}
	codes := map[string]int{"ok": 0, "refused": 2, "needs_approval": 3, "timeout": 4}
	if code, ok := codes[result.Status]; ok {
		return code, nil
	}
	return 1, nil
}

func audit(ctx context.Context, directory, project string, tail int, follow, raw, verbose bool, out io.Writer) error {
	return readAudit(ctx, directory, project, tail, follow, raw, verbose, out, nil)
}

func readAudit(ctx context.Context, directory, project string, tail int, follow, raw, verbose bool, out io.Writer, historyReady func()) error {
	if tail < 0 || tail > 10000 {
		return errors.New("audit --tail must be between 0 and 10000")
	}
	path := filepath.Join(directory, "audit.log")
	history := auditHistory{limit: tail, out: out}
	format := func(data []byte) string {
		var event map[string]any
		if json.Unmarshal(data, &event) != nil || project != "" && event["project"] != project {
			return ""
		}
		if raw {
			return strings.TrimSpace(string(data))
		}
		if !verbose {
			return history.add(event)
		}
		return formatAudit(event, verbose, out)
	}
	var lines []string
	var current *os.File
	defer func() {
		if current != nil {
			current.Close()
		}
	}()
	for rotation := 5; rotation >= 0; rotation-- {
		filePath := path
		if rotation != 0 {
			filePath += "." + strconv.Itoa(rotation)
		}
		file, err := os.Open(filePath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if rotation == 0 {
			current = file
		}
		scanner := bufio.NewScanner(file)
		scanner.Buffer(make([]byte, 4096), 32<<20)
		for scanner.Scan() {
			if ctx.Err() != nil {
				if rotation != 0 {
					file.Close()
				}
				return nil
			}
			if line := format(scanner.Bytes()); line != "" && tail > 0 && (raw || verbose) {
				lines = append(lines, line)
				if len(lines) > tail {
					lines = lines[1:]
				}
			}
		}
		if rotation != 0 {
			file.Close()
		}
		if err := scanner.Err(); err != nil {
			return err
		}
	}
	history.print()
	for _, line := range lines {
		fmt.Fprintln(out, line)
	}
	if historyReady != nil {
		historyReady()
	}
	if !follow {
		return nil
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		if current != nil {
			reader := bufio.NewReader(current)
			for {
				line, err := reader.ReadBytes('\n')
				if err == io.EOF {
					_, _ = current.Seek(-int64(len(line)), io.SeekCurrent)
					break
				}
				if err != nil {
					return err
				}
				if line := format(line); line != "" {
					fmt.Fprintln(out, line)
				}
			}
			old, _ := current.Stat()
			new, _ := os.Stat(path)
			if old != nil && new != nil && os.SameFile(old, new) {
				continue
			}
			current.Close()
			current = nil
		}
		current, _ = os.Open(path)
	}
}
