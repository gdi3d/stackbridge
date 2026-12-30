package helper

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
	"stackbridge/internal/check"
	"stackbridge/internal/config"
	"stackbridge/internal/protocol"
	"stackbridge/internal/state"
)

const agentTransportPath = "/run/stackbridge"

// ConfigureAgentMount adds the transport only to the chosen service in a
// developer-selected Compose YAML file, separate from managed app stacks.
func (a App) ConfigureAgentMount(ctx context.Context, filename string, input io.Reader, output io.Writer) error {
	filename, err := config.Abs(filename)
	if err != nil {
		return err
	}
	dir, err := config.Canonical(filepath.Dir(filename))
	if err != nil {
		return err
	}
	filename = filepath.Join(dir, filepath.Base(filename))
	info, err := os.Lstat(filename)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s must be a regular Compose YAML file", filename)
	}
	if err := a.rejectManagedComposeFile(filename, info); err != nil {
		return err
	}
	original, err := protocol.ReadBelow(dir, filepath.Base(filename), 4<<20)
	if err != nil {
		return fmt.Errorf("read Compose file: %w", err)
	}
	document, services, err := readAgentCompose(original)
	if err != nil {
		return err
	}
	scanner, style := bufio.NewScanner(input), terminalReviewStyle(output)
	selected, err := chooseAgentService(ctx, scanner, output, style, services)
	if selected == "" || err != nil {
		return err
	}
	changed, err := updateAgentService(yamlField(services, selected), a.Config.Helper.Shared)
	if err != nil {
		return fmt.Errorf("service %s: %w", selected, err)
	}
	if !changed {
		fmt.Fprintf(output, "%s already has the StackBridge mount and environment variable.\n", selected)
		return nil
	}
	fmt.Fprintf(output, "\n%s\n  File: %s\n  Mount: %s -> %s (read/write)\n  %s=%s\n",
		style.paint(reviewAccent, "StackBridge mount for "+selected), protocol.Clean(filename),
		protocol.Clean(a.Config.Helper.Shared), agentTransportPath, protocol.ExchangeInboxEnv, agentTransportPath)
	save, err := confirmAgentMount(ctx, scanner, output, style)
	if !save || err != nil {
		return err
	}

	var data bytes.Buffer
	encoder := yaml.NewEncoder(&data)
	encoder.SetIndent(2)
	if err := encoder.Encode(document); err != nil {
		return err
	}
	if err := encoder.Close(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := state.EditFile(filename, info, original, data.Bytes()); err != nil {
		return fmt.Errorf("save Compose file: %w", err)
	}
	fmt.Fprintf(output, "Updated %s. Recreate the %s service to apply the mount.\n", protocol.Clean(filename), selected)
	return nil
}

func (a App) rejectManagedComposeFile(filename string, info os.FileInfo) error {
	projects, _, err := a.Config.Projects()
	if err != nil {
		return err
	}
	for _, project := range projects {
		for _, file := range project.Files {
			managed, err := os.Stat(filepath.Join(project.Dir, file))
			if err == nil && os.SameFile(info, managed) {
				return fmt.Errorf("%s is used by registered project %s; select the separate Compose file for your LLM container", filename, project.Name)
			}
		}
	}
	return nil
}

func readAgentCompose(original []byte) (*yaml.Node, *yaml.Node, error) {
	var document, extra yaml.Node
	decoder := yaml.NewDecoder(bytes.NewReader(original))
	if err := decoder.Decode(&document); err != nil {
		return nil, nil, fmt.Errorf("read Compose YAML: %w", err)
	}
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, nil, errors.New("expected a single Compose YAML document")
	}
	if len(document.Content) != 1 {
		return nil, nil, errors.New("expected a Compose YAML document")
	}
	var model check.Model
	if err := document.Decode(&model); err != nil {
		return nil, nil, fmt.Errorf("read Compose YAML: %w", err)
	}
	services := yamlField(document.Content[0], "services")
	if services == nil || services.Kind != yaml.MappingNode || services.Anchor != "" {
		return nil, nil, errors.New("expected a services mapping in a Compose YAML file, not a Dockerfile")
	}
	return &document, services, nil
}

func yamlField(node *yaml.Node, key string) *yaml.Node {
	if node.Kind == yaml.MappingNode {
		for i := 0; i < len(node.Content); i += 2 {
			if node.Content[i].Value == key {
				return node.Content[i+1]
			}
		}
	}
	return nil
}

func chooseAgentService(ctx context.Context, scanner *bufio.Scanner, output io.Writer, style reviewStyle, services *yaml.Node) (string, error) {
	var names []string
	for i := 0; i < len(services.Content); i += 2 {
		name := services.Content[i].Value
		if !protocol.Name.MatchString(name) {
			continue
		}
		if slices.Contains(names, name) {
			return "", fmt.Errorf("Compose file has duplicate service %q", name)
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return "", errors.New("no services found in the Compose file")
	}
	slices.Sort(names)
	fmt.Fprintln(output, "\n"+style.paint(reviewAccent, "Which service runs the LLM?"))
	for i, name := range names {
		fmt.Fprintf(output, "  %d. %s\n", i+1, name)
	}
	fmt.Fprintln(output, "Enter a service number or name, or press Enter to cancel.")
	for {
		if _, err := fmt.Fprint(output, "> "); err != nil {
			return "", err
		}
		choice, ok, err := readInitAnswer(ctx, scanner)
		if !ok || choice == "" {
			return "", err
		}
		if number, err := strconv.Atoi(choice); err == nil && number >= 1 && number <= len(names) {
			return names[number-1], nil
		}
		if slices.Contains(names, choice) {
			return choice, nil
		}
		fmt.Fprintln(output, "Choose one of the listed services, or press Enter to cancel.")
	}
}

func confirmAgentMount(ctx context.Context, scanner *bufio.Scanner, output io.Writer, style reviewStyle) (bool, error) {
	for {
		if err := style.prompt(output, reviewOption{"s", "Save changes", reviewPositive},
			reviewOption{"c", "Cancel (default)", reviewAccent}); err != nil {
			return false, err
		}
		answer, ok, err := readInitChoice(ctx, scanner)
		if !ok {
			return false, err
		}
		switch answer {
		case "s", "save":
			return true, nil
		case "", "c", "cancel":
			return false, nil
		default:
			fmt.Fprintln(output, "Enter s to update the Compose file or c to cancel.")
		}
	}
}

func updateAgentService(service *yaml.Node, sharedDir string) (bool, error) {
	if service.Kind != yaml.MappingNode || service.Anchor != "" || yamlField(service, "<<") != nil {
		return false, errors.New("service must define its settings directly rather than using a YAML anchor or merge")
	}
	var model check.Model
	if err := service.Decode(&model); err != nil {
		return false, err
	}
	source := strings.ReplaceAll(sharedDir, "$", "$$")
	mounted, configured, err := agentMountStatus(model, source)
	if err != nil {
		return false, err
	}
	volumes := yamlField(service, "volumes")
	if !mounted && volumes != nil && !editableYAMLField(volumes, "!!seq") {
		return false, errors.New("volumes must be an unshared YAML list")
	}
	environment := yamlField(service, "environment")
	if !configured && environment != nil && !editableYAMLField(environment, "!!seq", "!!map") {
		return false, errors.New("environment must be an unshared YAML list or mapping")
	}
	if !mounted {
		var mount yaml.Node
		if err := mount.Encode(check.Model{
			"type": "bind", "source": source, "target": agentTransportPath, "read_only": false,
			"bind": check.Model{"create_host_path": false},
		}); err != nil {
			return false, err
		}
		if volumes == nil {
			volumes = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
			service.Content = append(service.Content, yamlString("volumes"), volumes)
		} else if volumes.Tag == "!!null" {
			volumes.Kind, volumes.Tag, volumes.Value = yaml.SequenceNode, "!!seq", ""
		}
		volumes.Content = append(volumes.Content, &mount)
	}
	if !configured {
		if environment == nil {
			environment = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			service.Content = append(service.Content, yamlString("environment"), environment)
		} else if environment.Tag == "!!null" {
			environment.Kind, environment.Tag, environment.Value = yaml.MappingNode, "!!map", ""
		}
		if environment.Kind == yaml.SequenceNode {
			environment.Content = append(environment.Content, yamlString(protocol.ExchangeInboxEnv+"="+agentTransportPath))
		} else {
			environment.Content = append(environment.Content, yamlString(protocol.ExchangeInboxEnv), yamlString(agentTransportPath))
		}
	}
	return !mounted || !configured, nil
}

func editableYAMLField(node *yaml.Node, tags ...string) bool {
	return node.Anchor == "" && yamlField(node, "<<") == nil && (node.Tag == "!!null" || slices.Contains(tags, node.Tag))
}

func yamlString(value string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
}

func agentMountStatus(service check.Model, source string) (mounted, configured bool, err error) {
	for _, mount := range check.List(service["volumes"]) {
		spec := check.Object(mount)
		target := check.Text(spec["target"])
		matches := spec["type"] == "bind" && spec["source"] == source && (spec["read_only"] == nil || spec["read_only"] == false)
		if spec == nil {
			from, rest, found := strings.Cut(check.Text(mount), ":")
			target = from
			if found {
				var mode string
				target, mode, _ = strings.Cut(rest, ":")
				matches = from == source && (mode == "" || mode == "rw")
			}
		}
		if path.Clean(target) == agentTransportPath {
			if mounted || !matches {
				return false, false, fmt.Errorf("an incompatible volume already uses %s", agentTransportPath)
			}
			mounted = true
		}
	}
	for _, mount := range check.Strings(service["tmpfs"]) {
		target, _, _ := strings.Cut(mount, ":")
		if path.Clean(target) == agentTransportPath {
			return false, false, fmt.Errorf("tmpfs already uses %s", agentTransportPath)
		}
	}
	if value, exists := check.Object(service["environment"])[protocol.ExchangeInboxEnv]; exists {
		if value != agentTransportPath {
			return false, false, fmt.Errorf("a different %s is already configured", protocol.ExchangeInboxEnv)
		}
		configured = true
	}
	for _, item := range check.Strings(service["environment"]) {
		key, value, _ := strings.Cut(item, "=")
		if key == protocol.ExchangeInboxEnv {
			if configured || value != agentTransportPath {
				return false, false, fmt.Errorf("an incompatible %s is already configured", protocol.ExchangeInboxEnv)
			}
			configured = true
		}
	}
	return mounted, configured, nil
}
