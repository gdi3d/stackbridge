package helper

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"stackbridge/internal/check"
	"stackbridge/internal/protocol"
)

func validateRequestedComposeFiles(registered, requested []string, result *protocol.Result) bool {
	if requested == nil && len(registered) == 1 {
		return true
	}
	var detail string
	if len(requested) == 0 {
		detail = "select one or more registered files with compose_files, in merge order (base first)"
	}
	for i, file := range requested {
		if !slices.Contains(registered, file) {
			detail = fmt.Sprintf("Compose file %q is not registered", file)
			break
		}
		if slices.Contains(requested[:i], file) {
			detail = fmt.Sprintf("Compose file %q was selected more than once", file)
			break
		}
	}
	if detail == "" {
		return true
	}
	refuse(result, "compose-files", detail)
	result.Data = check.Model{"compose_files": registered}
	return false
}

func selectComposeFiles(ctx context.Context, root string, explicit []string, input *bufio.Scanner, output io.Writer) (selected, discovered []string, err error) {
	for _, file := range explicit {
		if !filepath.IsLocal(file) {
			return nil, nil, fmt.Errorf("Compose file %q must be relative to the checkout", file)
		}
		file = filepath.Clean(file)
		if slices.Contains(selected, file) {
			return nil, nil, fmt.Errorf("Compose file %q was selected more than once", file)
		}
		if _, err := protocol.ReadBelow(root, file, 4<<20); err != nil {
			return nil, nil, fmt.Errorf("cannot safely read Compose file %q: %w", file, err)
		}
		selected = append(selected, file)
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() {
			continue
		}
		lower := strings.ToLower(name)
		ext := filepath.Ext(lower)
		if (ext == ".yaml" || ext == ".yml") && strings.Contains(lower, "compose") {
			if _, err := protocol.ReadBelow(root, name, 4<<20); err == nil {
				discovered = append(discovered, name)
			}
		}
	}
	if len(selected) != 0 {
		return selected, discovered, nil
	}
	if len(discovered) == 0 {
		return nil, nil, fmt.Errorf("no readable Compose YAML file found in %s; pass -f <file> to select a checkout-relative file", root)
	}
	if len(discovered) == 1 {
		return discovered, discovered, nil
	}

	var defaults []string
	for _, file := range []string{"compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml"} {
		if slices.Contains(discovered, file) {
			defaults = []string{file}
			ext := filepath.Ext(file)
			override := strings.TrimSuffix(file, ext) + ".override" + ext
			if slices.Contains(discovered, override) {
				defaults = append(defaults, override)
			}
			break
		}
	}
	if input == nil {
		if len(defaults) == 0 {
			return nil, nil, fmt.Errorf("multiple Compose files found (%s); pass -f <file> for each one to use, in merge order",
				protocol.Clean(strings.Join(discovered, ", ")))
		}
		return defaults, discovered, nil
	}
	if len(defaults) == len(discovered) {
		return defaults, discovered, nil
	}

	selected, err = chooseComposeFiles(ctx, discovered, defaults, input, output)
	return selected, discovered, err
}

func chooseComposeFiles(ctx context.Context, files, defaults []string, input *bufio.Scanner, output io.Writer) ([]string, error) {
	fmt.Fprintln(output, "Compose files found:")
	for i, file := range files {
		fmt.Fprintf(output, "  %d. %s\n", i+1, protocol.Clean(file))
	}
	if len(defaults) != 0 {
		fmt.Fprintf(output, "Press Enter to use %s.\n", strings.Join(defaults, ", "))
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fmt.Fprint(output, "Enter one or more file numbers separated by commas, base first (e.g. 1,3), or q to cancel: ")
		if !input.Scan() {
			return nil, input.Err()
		}
		answer := strings.TrimSpace(input.Text())
		switch {
		case answer == "q":
			return nil, nil
		case answer == "" && len(defaults) != 0:
			return defaults, nil
		}
		numbers := strings.FieldsFunc(answer, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
		var selection []string
		for _, number := range numbers {
			index, err := strconv.Atoi(number)
			if err != nil || index < 1 || index > len(files) || slices.Contains(selection, files[index-1]) {
				break
			}
			selection = append(selection, files[index-1])
		}
		if len(selection) > 0 && len(selection) == len(numbers) {
			return selection, nil
		}
		fmt.Fprintln(output, "Choose one or more distinct file numbers from the list.")
	}
}
