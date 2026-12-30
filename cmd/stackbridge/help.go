package main

import (
	"fmt"
	"io"
	"strings"
)

type commandHelp struct {
	name, arguments, description string
}

var helpSections = []struct {
	title    string
	commands []commandHelp
}{
	{"Agent commands", []commandHelp{
		{"request", "<project> <action> [options]", "Send a Compose action and wait for its result."},
		{"result", "<request-id> [options]", "Wait again for an existing request without resubmitting it."},
		{"propose", "<project> <kind> [options]", "Ask the developer to approve a job, service, image, or profile."},
		{"agent-help", "", "Print the full agent guide and examples."},
	}},
	{"Host commands · setup", []commandHelp{
		{"setup", "[--engine <auto|docker|podman>] [--discover | --apply] [--executable <path>]", "Prepare or verify the host and find a working Compose command."},
		{"paths", "", "Show where host configuration, state, and shared files live."},
		{"agent-mount", "<compose-file>", "Add the StackBridge mount to a service in the agent's Compose file."},
		{"serve", "[-d | --detach] [--verbose] [--json] [--web [--web-port PORT] [--web-user USER] [--web-password PASS | --web-password-file PATH]]", "Process requests and review approvals; use -d to run in the background."},
		{"status", "[--root <path>]", "Show running host servers, their versions, and dashboard settings."},
		{"stop", "[--root <path>]", "Gracefully stop the host server; select a root if several are running."},
	}},
	{"Host commands · projects and diagnostics", []commandHelp{
		{"add-project", "<checkout> [--name <project>] [-f <file> ...] [--draft]", "Register an existing Compose checkout. Without a terminal, save a draft."},
		{"projects", "", "List registered checkouts and pending approvals."},
		{"check", "<project> [-f <file> ...] [--profile <name> ...]", "Validate a registered Compose project without starting containers."},
		{"diff", "<project>", "Compare the rendered Compose configuration with the registration."},
		{"review", "", "Review pending approvals for the running server."},
		{"audit", "[--project <name>] [--tail <count>] [--follow] [--verbose | --json]", "Read or follow the private host activity log."},
		{"build-logs", "<project> [options]", "Read, follow, or list captured Compose build and startup output."},
		{"version", "", "Show the build and the selected engine and Compose command."},
	}},
}

func findCommand(name string) (commandHelp, bool) {
	for _, section := range helpSections {
		for _, command := range section.commands {
			if command.name == name {
				return command, true
			}
		}
	}
	return commandHelp{}, false
}

func (c commandHelp) syntax() string {
	return strings.TrimSpace(c.name + " " + c.arguments)
}

func usage(out io.Writer) {
	fmt.Fprintln(out, `Usage: stackbridge <command> [arguments]
       stackbridge --version

Run Compose tasks for registered projects through a shared folder.

From an agent container:
  stackbridge request <project> <action>
  stackbridge agent-help
  Get the registered project name from the developer.`)

	for _, section := range helpSections {
		fmt.Fprintln(out, "\n"+section.title+":")
		for _, command := range section.commands {
			fmt.Fprintf(out, "  %-14s  %s\n", command.name, command.description)
		}
	}
	fmt.Fprintln(out, `
Examples:
  # Choose where StackBridge keeps its config and state.
  export STACKBRIDGE_ROOT=/absolute/path/to/stackbridge/.stackbridge

  # Prepare the host to use Podman.
  stackbridge setup --engine podman

  # Register an existing Compose checkout as example.
  stackbridge add-project ~/dev/example --name example

  # From the agent container, validate Compose without starting containers.
  stackbridge request example check --json --wait 30s

Host commands require STACKBRIDGE_ROOT or --root, except status and stop.
Use "stackbridge <command> --help" for command options.`)
}
