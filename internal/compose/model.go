package compose

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/joho/godotenv"
	"go.yaml.in/yaml/v3"
	"stackbridge/internal/check"
	"stackbridge/internal/config"
	"stackbridge/internal/protocol"
	"stackbridge/internal/state"
)

func ParseModel(data []byte) (check.Model, error) {
	var object check.Model
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&object); err != nil {
		return nil, err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF || object == nil {
		return nil, errors.New("expected exactly one Compose mapping")
	}
	return object, nil
}

func (r Runner) args(project config.Project, files, profiles []string, env string) []string {
	args := append(append([]string{}, r.Settings.Compose...), "-p", project.Name, "--env-file", env)
	if r.Provider == "podman-compose" {
		args = append(args, "--in-pod", "false")
	} else {
		args = append(args, "--project-directory", project.Dir)
	}
	for _, file := range files {
		args = append(args, "-f", file)
	}
	for _, profile := range profiles {
		args = append(args, "--profile", profile)
	}
	return args
}

func (r Runner) envFile(project config.Project, paths []string) (string, error) {
	values := map[string]string{}
	for _, name := range paths {
		data, err := protocol.ReadBelow(project.Dir, filepath.Clean(name), 1<<20)
		if errors.Is(err, os.ErrNotExist) && name == ".env" {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("cannot read project env file %q", name)
		}
		valuesFromFile, err := godotenv.Unmarshal(string(data))
		if err != nil {
			return "", fmt.Errorf("invalid project env file %q", name)
		}
		for key, value := range valuesFromFile {
			if !reservedEnv(key) {
				values[key] = value
			}
		}
	}
	data, err := godotenv.Marshal(values)
	if err != nil {
		return "", err
	}
	dir := r.Settings.SnapshotsDir()
	if err := config.PrivateDir(dir); err != nil {
		return "", err
	}
	file, err := os.CreateTemp(dir, ".env-*")
	if err != nil {
		return "", err
	}
	if _, err := file.WriteString(data + "\n"); err != nil {
		file.Close()
		os.Remove(file.Name())
		return "", err
	}
	return file.Name(), file.Close()
}

func reservedEnv(key string) bool {
	for _, prefix := range []string{"COMPOSE_", "DOCKER_", "PODMAN_", "CONTAINERS_", "BUILDAH_", "LD_", "PYTHON", "XDG_"} {
		if strings.HasPrefix(strings.ToUpper(key), prefix) {
			return true
		}
	}
	return slices.Contains([]string{"PATH", "HOME", "USER", "CONTAINER_HOST"}, strings.ToUpper(key))
}

func (r Runner) Render(ctx context.Context, project config.Project, profiles []string) (check.Model, Output, error) {
	env, err := r.envFile(project, append([]string{".env"}, project.EnvFiles...))
	if err != nil {
		return nil, Output{}, err
	}
	defer os.Remove(env)
	files := make([]string, 0, len(project.Files))
	for _, file := range project.Files {
		if _, err := protocol.ReadBelow(project.Dir, filepath.Clean(file), 4<<20); err != nil {
			return nil, Output{}, fmt.Errorf("cannot safely read Compose file %q", file)
		}
		files = append(files, filepath.Join(project.Dir, file))
	}
	args := append(r.args(project, files, profiles, env), "config")
	if r.Provider == "docker-compose" {
		args = append(args, "--format", "json", "--no-env-resolution")
	}
	out, err := r.run(ctx, project.Dir, project.Name, args, r.composeEnv(), 16<<20)
	if err != nil || out.Truncated {
		// Provider diagnostics may contain live file contents.
		out.Text = ""
		return nil, out, fmt.Errorf("compose config failed or exceeded its output limit (exit %d)", out.Code)
	}
	snapshot := filepath.Join(r.Settings.SnapshotsDir(), project.Name, stamp()+".yaml")
	if err := state.Atomic(snapshot, []byte(out.Stdout)); err != nil {
		return nil, out, err
	}
	var model check.Model
	if r.Provider == "docker-compose" {
		err = json.Unmarshal([]byte(out.Stdout), &model)
		// Docker Compose quotes literal dollars in config output so that
		// piping it into another Compose invocation preserves values.
		model = dollars(model, "$$", "$", false).(check.Model)
	} else {
		model, err = ParseModel([]byte(out.Stdout))
		// podman-compose can omit name or echo the source name even when -p
		// overrides it. An explicit different name is still rejected.
		if model != nil {
			if _, present := model["name"]; !present {
				model["name"] = project.Name
			}
			if version, ok := model["version"].(string); ok && (strings.HasPrefix(version, "2.") || strings.HasPrefix(version, "3.")) {
				delete(model, "version")
			}
		}
	}
	if err != nil || model == nil {
		return nil, out, errors.New("invalid rendered Compose model")
	}
	return model, out, nil
}

func stamp() string {
	return time.Now().UTC().Format("20060102T150405.000000000") + "-" + protocol.RandomID()[:8]
}

func dollars(value any, from, to string, transformKeys bool) any {
	switch typed := value.(type) {
	case string:
		return strings.ReplaceAll(typed, from, to)
	case map[string]any:
		out := check.Model{}
		for key, item := range typed {
			if transformKeys {
				key = strings.ReplaceAll(key, from, to)
			}
			out[key] = dollars(item, from, to, transformKeys)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = dollars(item, from, to, transformKeys)
		}
		return out
	default:
		return value
	}
}

func InlineEnvironment(project config.Project, model check.Model) error {
	// Older podman-compose versions leave service env_file references in the
	// model. Inline them so replay cannot reopen the original env files.
	for _, value := range check.Object(model["services"]) {
		if err := inlineEnvironment(project, check.Object(value)); err != nil {
			return err
		}
	}
	return nil
}

func (r Runner) Freeze(project config.Project, model check.Model) (string, error) {
	if err := InlineEnvironment(project, model); err != nil {
		return "", err
	}
	for _, value := range check.Object(model["services"]) {
		s := check.Object(value)
		if r.Provider == "podman-compose" {
			for i, value := range check.List(s["ports"]) {
				port := check.Object(value)
				if check.Text(port["host_ip"]) == "::1" {
					port["host_ip"] = "[::1]"
					check.List(s["ports"])[i] = port
				}
			}
		}
	}
	for _, kind := range []string{"volumes", "networks"} {
		entries := check.Object(model[kind])
		for key, value := range entries {
			item := check.Object(value)
			if item == nil {
				item = check.Model{}
				entries[key] = item
			}
			if item["external"] != true && check.Text(item["name"]) == "" {
				item["name"] = project.Name + "_" + key
			}
		}
	}
	if r.Provider == "podman-compose" {
		networks := check.Object(model["networks"])
		if networks == nil {
			networks = check.Model{}
		}
		for _, value := range check.Object(model["services"]) {
			service := check.Object(value)
			if service["network_mode"] == nil && service["networks"] == nil {
				if networks["default"] == nil {
					networks["default"] = check.Model{"name": project.Name + "_default"}
				}
				service["networks"] = []any{"default"}
			}
		}
		if len(networks) > 0 {
			model["networks"] = networks
		}
	}
	data, err := yaml.Marshal(dollars(model, "$", "$$", r.Provider == "podman-compose"))
	if err != nil {
		return "", err
	}
	path := filepath.Join(r.Settings.SnapshotsDir(), project.Name, stamp()+"-checked.yaml")
	return path, state.Atomic(path, data)
}

func inlineEnvironment(project config.Project, s check.Model) error {
	if len(check.List(s["env_file"])) == 0 {
		return nil
	}
	env := check.Model{}
	for _, entry := range check.List(s["env_file"]) {
		path := check.Text(entry)
		if object := check.Object(entry); object != nil {
			path = check.Text(object["path"])
			if format := check.Text(object["format"]); format != "" {
				return errors.New("service env_file format is unsupported")
			}
		}
		rel, err := filepath.Rel(project.Dir, path)
		if err != nil {
			return err
		}
		data, err := protocol.ReadBelow(project.Dir, rel, 1<<20)
		if err != nil {
			return errors.New("cannot safely read service env_file")
		}
		values, err := godotenv.Unmarshal(string(data))
		if err != nil {
			return errors.New("invalid service env_file")
		}
		for key, value := range values {
			env[key] = value
		}
	}
	for key, value := range check.Object(s["environment"]) {
		env[key] = value
	}
	for _, entry := range check.Strings(s["environment"]) {
		key, value, hasValue := strings.Cut(entry, "=")
		if hasValue {
			env[key] = value
		} else {
			// A bare assignment defers to the scrubbed command environment.
			env[key] = nil
		}
	}
	s["environment"] = env
	delete(s, "env_file")
	return nil
}

func (r Runner) Replay(ctx context.Context, project config.Project, file string, profiles, action []string) (Output, error) {
	return r.ReplayLogged(ctx, project, file, profiles, action, nil)
}

func (r Runner) ReplayLogged(ctx context.Context, project config.Project, file string, profiles, action []string, log io.Writer) (Output, error) {
	env, err := r.envFile(project, nil)
	if err != nil {
		return Output{}, err
	}
	defer os.Remove(env)
	args := append(r.args(project, []string{file}, profiles, env), action...)
	variables := r.composeEnv()
	if log != nil && r.Provider == "docker-compose" {
		variables = append(variables, "COMPOSE_PROGRESS=plain", "BUILDKIT_PROGRESS=plain")
	}
	return r.runLogged(ctx, project.Dir, project.Name, args, variables, r.Settings.MaxOutput, log)
}
