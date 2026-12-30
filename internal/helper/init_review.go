package helper

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"stackbridge/internal/check"
	"stackbridge/internal/config"
	"stackbridge/internal/protocol"
)

type initReview struct {
	project                      config.Project
	alternatives, volumes, ports []string
	refusals                     []protocol.Refusal
	exceptions                   map[protocol.Refusal]check.Exception
	jobs                         []jobSuggestion
	draft                        string
}

func writeReviewList(out io.Writer, values []string, indent string, width int) {
	line := ""
	for _, value := range values {
		value = protocol.Clean(value)
		switch {
		case line == "":
			line = value
		case utf8.RuneCountInString(line)+utf8.RuneCountInString(value)+len(indent)+2 <= width:
			line += ", " + value
		default:
			fmt.Fprintln(out, indent+line)
			line = value
		}
	}
	if line == "" {
		line = "none"
	}
	fmt.Fprintln(out, indent+line)
}

func (r initReview) summary(out io.Writer, style reviewStyle) error {
	var text strings.Builder
	heading := func(title string) {
		fmt.Fprintln(&text, "\n"+style.paint(reviewAccent, title))
	}
	p := r.project
	heading("StackBridge · Review project " + protocol.Clean(p.Name))
	fmt.Fprintln(&text, "  Checkout:", protocol.Clean(p.Dir))
	fmt.Fprintln(&text, "  Compose files:")
	for _, file := range p.Files {
		fmt.Fprintln(&text, "    "+protocol.Clean(file))
	}
	if len(r.alternatives) > 0 {
		fmt.Fprintln(&text, "  Other Compose files (not selected):")
		for _, file := range r.alternatives {
			fmt.Fprintln(&text, "    "+protocol.Clean(file))
		}
	}

	heading(fmt.Sprintf("Services (%d)", len(p.Services)))
	writeReviewList(&text, p.Services, "  ", style.width)
	heading(fmt.Sprintf("Images (%d)", len(p.Images)))
	if len(p.Images) == 0 {
		fmt.Fprintln(&text, "  none")
	}
	for _, image := range p.Images {
		if name, digest, pinned := strings.Cut(protocol.Clean(image), "@"); pinned && len(image)+2 > style.width {
			fmt.Fprintf(&text, "  %s\n    @%s\n", name, digest)
		} else {
			fmt.Fprintln(&text, " ", protocol.Clean(image))
		}
	}
	heading("Profiles and volumes")
	fmt.Fprintln(&text, "  Profiles:")
	writeReviewList(&text, p.Profiles, "    ", style.width)
	fmt.Fprintln(&text, "  Named volumes:")
	writeReviewList(&text, r.volumes, "    ", style.width)

	heading(fmt.Sprintf("Published ports (%d)", len(r.ports)))
	if len(r.ports) == 0 {
		fmt.Fprintln(&text, "  none")
	}
	for _, port := range r.ports {
		fmt.Fprintln(&text, " ", protocol.Clean(port))
	}
	heading("Project rules")
	fmt.Fprintf(&text, "  Builds allowed: %t   Volume reset allowed: %t\n", p.AllowBuild, p.AllowReset)
	fmt.Fprintf(&text, "  Limits: %g CPUs, %s memory   Ports: %s\n", p.Limits.CPUs, protocol.Clean(p.Limits.Memory), protocol.Clean(p.Ports))
	fmt.Fprintf(&text, "  Maximum log lines: %d\n", p.LogLines)

	if len(r.refusals) > 0 {
		fmt.Fprintf(&text, "\n%s\n", style.paint(reviewWarning, fmt.Sprintf("Checks needing attention (%d)", len(r.refusals))))
		for _, refusal := range r.refusals {
			fmt.Fprintf(&text, "  %s %s: %s\n", style.paint(reviewWarning, "["+protocol.Clean(refusal.Rule)+"]"),
				protocol.Clean(refusal.Service), protocol.Clean(refusal.Detail))
		}
		fmt.Fprintln(&text, "  Approving the registration does not waive these checks.")
	} else {
		heading("Checks: no refusals")
	}

	if len(r.jobs) > 0 {
		heading(fmt.Sprintf("Suggested jobs (%d, disabled)", len(r.jobs)))
		for _, job := range r.jobs {
			fmt.Fprintf(&text, "  %s (%s): %s\n", protocol.Clean(job.name), protocol.Clean(job.service), strings.Join(job.argv, " "))
		}
		fmt.Fprintln(&text, "  Jobs stay disabled until you approve enabling them.")
	}
	fmt.Fprintln(&text)
	_, err := io.WriteString(out, text.String())
	return err
}

func (r *initReview) choose(ctx context.Context, scanner *bufio.Scanner, output io.Writer, refresh func() error) (string, error) {
	style := terminalReviewStyle(output)
	if err := r.summary(output, style); err != nil {
		return "", err
	}
	for {
		options := []reviewOption{
			{"a", "Approve", reviewPositive}, {"r", "Reject", reviewNegative},
			{"d", "Keep as draft (default)", reviewAccent}, {"v", "View full TOML", reviewAccent},
		}
		if len(r.refusals) > 0 {
			options = append(options, reviewOption{"w", "Review warnings", reviewWarning})
		}
		if err := style.prompt(output, options...); err != nil {
			return "", err
		}
		choice, ok, err := readInitChoice(ctx, scanner)
		if !ok {
			return "draft", err
		}
		switch choice {
		case "a", "approve":
			return "approve", nil
		case "r", "reject":
			return "reject", nil
		case "", "d", "draft":
			return "draft", nil
		case "w", "warnings":
			if err := r.reviewWarnings(ctx, scanner, output, style); err != nil {
				return "", err
			}
			if err := refresh(); err != nil {
				return "", err
			}
			fmt.Fprintf(output, "\nChecks remaining: %d. Selections are saved only with the registration or draft.\n\n", len(r.refusals))
		case "v", "view":
			fmt.Fprintln(output, "\n"+style.paint(reviewAccent, "Full project TOML"))
			for line := range strings.SplitSeq(strings.TrimSuffix(r.draft, "\n"), "\n") {
				if _, err := fmt.Fprintln(output, protocol.Clean(line)); err != nil {
					return "", err
				}
			}
			fmt.Fprintln(output)
		default:
			fmt.Fprintln(output, "Enter a, r, d, v, or w.")
		}
	}
}

func confirmInitReplacement(ctx context.Context, scanner *bufio.Scanner, output io.Writer, path string) (bool, error) {
	style := terminalReviewStyle(output)
	fmt.Fprintf(output, "\n%s\n  %s\n", style.paint(reviewWarning, "Existing registration or draft"), protocol.Clean(path))
	fmt.Fprintln(output, "  Overwriting replaces its settings.")
	for {
		if err := style.prompt(output, reviewOption{"o", "Overwrite", reviewWarning},
			reviewOption{"c", "Cancel (default)", reviewAccent}); err != nil {
			return false, err
		}
		answer, ok, err := readInitChoice(ctx, scanner)
		if !ok {
			return false, err
		}
		switch answer {
		case "o", "overwrite", "y", "yes":
			return true, nil
		case "", "c", "cancel", "n", "no":
			return false, nil
		default:
			fmt.Fprintln(output, "Enter o to overwrite, or c to cancel.")
		}
	}
}

func readInitChoice(ctx context.Context, scanner *bufio.Scanner) (string, bool, error) {
	answer, ok, err := readInitAnswer(ctx, scanner)
	return strings.ToLower(answer), ok, err
}

func readInitAnswer(ctx context.Context, scanner *bufio.Scanner) (string, bool, error) {
	// A terminal read can block until Enter; let Ctrl-C cancel the review.
	done := make(chan bool, 1)
	go func() { done <- scanner.Scan() }()
	select {
	case <-ctx.Done():
		return "", false, ctx.Err()
	case scanned := <-done:
		if !scanned {
			return "", false, scanner.Err()
		}
		return strings.TrimSpace(scanner.Text()), true, nil
	}
}

func (r *initReview) reviewWarnings(ctx context.Context, scanner *bufio.Scanner, output io.Writer, style reviewStyle) error {
	seen := make(map[check.Exception]bool)
	for i, warning := range r.refusals {
		exception, offered := r.exceptions[warning]
		if offered && seen[exception] {
			continue
		}
		if offered {
			seen[exception] = true
		}
		scope := warning.Service
		if scope == "" {
			scope = "project"
		}
		fmt.Fprintf(output, "\n%s %s: %s\n", style.paint(reviewWarning, fmt.Sprintf("[%d/%d] %s", i+1, len(r.refusals), protocol.Clean(warning.Rule))),
			protocol.Clean(scope), protocol.Clean(warning.Detail))
		if !offered {
			fmt.Fprintln(output, "  No guided exception. This check stays in effect.")
			continue
		}
		list, hint := exceptionValues(&r.project.Allow, exception)
		updated := addUnique(list, exception.Value)
		if exception.Danger() {
			fmt.Fprintln(output, "  "+style.paint(reviewNegative, "⚠ DANGER: "+hint))
		}
		if exception.Service != "" {
			fmt.Fprintf(output, "  Scope: service %s only\n  [allow.%s]\n  %q = %s\n",
				exception.Service, exception.Field, exception.Service, tomlStrings(updated))
		} else {
			fmt.Fprintf(output, "  Scope: project-wide. %s\n  [allow]\n  %s = %s\n", hint, exception.Field, tomlStrings(updated))
		}
		approved, err := promptInitException(ctx, scanner, output, style, exception.Danger())
		if err != nil {
			return err
		}
		if approved {
			r.applyException(exception, updated)
		}
	}
	return nil
}

func promptInitException(ctx context.Context, scanner *bufio.Scanner, output io.Writer, style reviewStyle, danger bool) (bool, error) {
	approve := reviewOption{"a", "Approve", reviewPositive}
	if danger {
		approve = reviewOption{"a", "Accept risk and allow", reviewNegative}
	}
	for {
		if err := style.prompt(output, approve,
			reviewOption{"r", "Reject", reviewNegative}, reviewOption{"s", "Skip (default)", reviewAccent}); err != nil {
			return false, err
		}
		choice, ok, err := readInitChoice(ctx, scanner)
		if !ok {
			return false, err
		}
		switch choice {
		case "a", "approve":
			return true, nil
		case "r", "reject", "", "s", "skip":
			return false, nil
		default:
			fmt.Fprintln(output, "  Enter a, r, or s.")
		}
	}
}

func exceptionValues(allow *config.Allow, e check.Exception) ([]string, string) {
	switch e.Field {
	case "cap_add":
		return allow.Caps, "Lets a container bind low-numbered ports."
	case "external_volumes":
		return allow.Volumes, "Gives services access to this existing volume."
	case "external_networks":
		return allow.Networks, "Lets services join this existing network."
	case "tmpfs":
		return allow.Tmpfs[e.Service], ""
	case "bind_mounts":
		if strings.HasSuffix(e.Value, ":ro") {
			return allow.BindMounts[e.Service], "This service can read files outside the project."
		}
		return allow.BindMounts[e.Service], "This service can read, modify, or delete host files at this path."
	case "published_ports":
		return allow.PublishedPorts[e.Service], "Clients outside localhost may be able to connect to this service. * means all interfaces."
	}
	return nil, ""
}

func (r *initReview) applyException(e check.Exception, values []string) {
	allow := &r.project.Allow
	var byService *map[string][]string
	switch e.Field {
	case "cap_add":
		allow.Caps = values
	case "external_volumes":
		allow.Volumes = values
	case "external_networks":
		allow.Networks = values
	case "tmpfs":
		byService = &allow.Tmpfs
	case "bind_mounts":
		byService = &allow.BindMounts
	case "published_ports":
		byService = &allow.PublishedPorts
	}
	if byService != nil {
		if *byService == nil {
			*byService = make(map[string][]string)
		}
		(*byService)[e.Service] = values
	}
}
