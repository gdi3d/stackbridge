package compose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// findPodmanSocket gives Docker Compose and the engine commands one endpoint,
// without relying on the podman compose wrapper to set DOCKER_HOST.
func (r Runner) findPodmanSocket(ctx context.Context) (string, error) {
	r.Settings.Engine = "podman"
	host := os.Getenv("CONTAINER_HOST")
	connection, err := url.Parse(host)
	if err != nil {
		return "", errors.New("invalid Podman CONTAINER_HOST")
	}
	var path string
	switch {
	case connection.Scheme == "unix" && connection.Host == "":
		path = connection.Path
	case runtime.GOOS == "darwin":
		path, err = r.machineSocket(ctx, host)
		if err != nil {
			return "", err
		}
	case host == "":
		dir := os.Getenv("XDG_RUNTIME_DIR")
		if dir == "" {
			dir = filepath.Join("/run/user", strconv.Itoa(os.Geteuid()))
			if os.Geteuid() == 0 {
				dir = "/run"
			}
		}
		path = filepath.Join(dir, "podman", "podman.sock")
	default:
		return "", errors.New("direct Compose requires a local Podman Unix socket")
	}

	if !filepath.IsAbs(path) {
		return "", errors.New("Podman did not report an absolute socket path")
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve Podman API socket: %w", err)
	}
	if withinAny(path, append(slices.Clone(r.ProjectRoots), r.Settings.Shared)) {
		return "", errors.New("Podman API socket resolves inside a shared folder or project")
	}
	if info, err := os.Stat(path); err != nil || info.Mode()&os.ModeSocket == 0 {
		return "", errors.New("Podman API path is not a Unix socket")
	}
	r.podmanSocket = (&url.URL{Scheme: "unix", Path: path}).String()
	if _, err := r.run(ctx, "/", "", r.engineArgs("info"), nil, 64<<10); err != nil {
		return "", fmt.Errorf("Podman API socket is not reachable: %w", err)
	}
	return r.podmanSocket, nil
}

func (r Runner) machineSocket(ctx context.Context, host string) (string, error) {
	out, err := r.run(ctx, "/", "", []string{r.Settings.Engine, "system", "connection", "list", "--format", "json"}, nil, 64<<10)
	var connections []struct {
		Name, URI string
		Default   bool
	}
	if err != nil || out.Truncated || json.Unmarshal([]byte(out.Stdout), &connections) != nil {
		return "", errors.New("could not read Podman connections")
	}
	for _, connection := range connections {
		if host == "" && !connection.Default || host != "" && host != connection.URI {
			continue
		}
		uri, err := url.Parse(connection.URI)
		if err != nil || uri.Scheme != "ssh" || uri.Port() == "" || strings.HasPrefix(connection.Name, "-") {
			break
		}
		switch uri.Hostname() {
		case "localhost", "127.0.0.1", "::1":
		default:
			return "", errors.New("the selected Podman SSH connection is not local")
		}
		// Podman registers the machine under its name, with a second
		// "-root" connection for its rootful socket.
		rootful := uri.Path == "/run/podman/podman.sock"
		name := connection.Name
		if rootful {
			name = strings.TrimSuffix(name, "-root")
		}
		out, err := r.run(ctx, "/", "", []string{r.Settings.Engine, "machine", "inspect", name}, nil, 64<<10)
		var machines []struct {
			Name, State    string
			Rootful        *bool
			SSHConfig      struct{ Port int }
			ConnectionInfo struct {
				PodmanSocket struct{ Path string }
			}
		}
		if err == nil && !out.Truncated && json.Unmarshal([]byte(out.Stdout), &machines) == nil && len(machines) == 1 {
			machine := machines[0]
			if machine.Name == name && machine.State == "running" && machine.Rootful != nil &&
				*machine.Rootful == rootful && strconv.Itoa(machine.SSHConfig.Port) == uri.Port() {
				return machine.ConnectionInfo.PodmanSocket.Path, nil
			}
		}
		break
	}
	return "", errors.New("the selected Podman connection does not match a running machine's forwarded socket")
}
