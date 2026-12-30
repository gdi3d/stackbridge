package compose

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"stackbridge/internal/config"
	"stackbridge/internal/state"
)

func TestRunnerFindsEngineOnHostPath(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	shared, project, bin, links := filepath.Join(root, "shared"), filepath.Join(root, "project"),
		filepath.Join(root, "custom-bin"), filepath.Join(root, "links")
	for _, dir := range []string{shared, project, bin, links} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(dir, name, script string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write(shared, "podman", "exit 97")
	write(project, "podman", "exit 98")
	if err := os.Symlink(filepath.Join(project, "podman"), filepath.Join(links, "podman")); err != nil {
		t.Fatal(err)
	}
	write(bin, "compose-provider", `[ "$TMPDIR" = "${0%/*}" ] && [ -z "${STACKBRIDGE_TEST_SECRET+x}" ] || exit 96
printf 'Docker Compose version v2\n'`)
	write(bin, "podman", `case "$*" in
    "compose version") [ "$(command -v podman)" = "$0" ] && compose-provider ;;
    "info") printf 'engine from custom bin\n' ;;
    *) exit 99 ;;
esac`)
	t.Setenv("PATH", strings.Join([]string{".", shared, project, links, bin}, string(os.PathListSeparator)))
	t.Setenv("TMPDIR", bin)
	t.Setenv("STACKBRIDGE_TEST_SECRET", "must not reach the provider")
	runner := Runner{
		Settings: config.Settings{Shared: shared, State: root, Engine: "podman", Compose: []string{"podman", "compose"}, MaxOutput: 4096},
		Audit:    state.Audit(root), ProjectRoots: []string{project},
	}
	runner, err = runner.Detect(t.Context())
	if err != nil || runner.Provider != "docker-compose" {
		t.Fatalf("provider detection: %q (%v)", runner.Provider, err)
	}
	out, err := runner.Engine(t.Context(), config.Project{Name: "example", Dir: project}, "info")
	if err != nil || !strings.Contains(out.Stdout, "engine from custom bin") {
		t.Fatalf("engine command: %s (%v)", out.Text, err)
	}
}

func TestAutomaticComposeOrder(t *testing.T) {
	for _, tt := range []struct {
		name                              string
		standalone, plugin, dockerRunning bool
		directPodman                      bool
		wantEngine                        string
		wantCommand                       []string
	}{
		{"standalone first", true, true, true, false, "docker", []string{"docker-compose"}},
		{"plugin second", false, true, true, false, "docker", []string{"docker", "compose"}},
		{"podman without Docker Compose", false, false, true, false, "podman", []string{"podman", "compose"}},
		{"podman wrapper when Docker is down", true, true, false, false, "podman", []string{"podman", "compose"}},
		{"standalone with pinned Podman", true, true, true, true, "podman", []string{"docker-compose"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", root)
			socket := filepath.Join(root, "podman.sock")
			if tt.directPodman {
				dir, err := os.MkdirTemp("/tmp", "sb-sock-")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.Remove(dir) })
				socket, err = filepath.EvalSymlinks(dir)
				if err != nil {
					t.Fatal(err)
				}
				socket = filepath.Join(socket, "api.sock")
				listener, err := net.Listen("unix", socket)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { listener.Close() })
			}
			t.Setenv("CONTAINER_HOST", "unix://"+socket)
			write := func(name, script string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(root, name), []byte("#!/bin/sh\n"+script), 0700); err != nil {
					t.Fatal(err)
				}
			}
			const dockerCompose = `
case "$*" in
    version) printf 'Docker Compose version v2.40.3\n' ;;
    'config --help') printf '%s\n' '--format' '--no-env-resolution' ;;
    'ls --format json') printf '[]\n' ;;
    'ps') printf '%s\n' "$DOCKER_HOST" ;;
    *) exit 99 ;;
esac`
			if tt.standalone {
				write("docker-compose", dockerCompose)
			}
			info := "exit 1"
			if tt.dockerRunning {
				info = "exit 0"
			}
			docker := `if [ "$1" = info ]; then ` + info + "; fi\n"
			if tt.plugin {
				docker += `[ "$1" = compose ] || exit 99; shift` + "\n" + dockerCompose
			} else {
				docker += "exit 99\n"
			}
			write("docker", docker)
			write("podman", `
case "$*" in
    'compose version') printf 'podman-compose version 1.5.0\n' ;;
    info) exit 0 ;;
    --url=unix://*" info") exit 0 ;;
    *) exit 99 ;;
esac`)
			runner := Runner{Settings: config.Settings{Engine: "auto", State: root}, Audit: state.Audit(root)}
			if tt.directPodman {
				runner.Settings.Engine = "podman"
			}
			detected, err := runner.Detect(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if detected.Settings.Engine != tt.wantEngine || !slices.Equal(detected.Settings.Compose, tt.wantCommand) {
				t.Fatalf("got engine %s and Compose %v", detected.Settings.Engine, detected.Settings.Compose)
			}
			if tt.directPodman {
				out, err := detected.run(t.Context(), root, "", []string{"docker-compose", "ps"}, detected.composeEnv(), 4096)
				if err != nil || strings.TrimSpace(out.Stdout) != "unix://"+socket {
					t.Fatalf("standalone Compose did not receive the Podman endpoint: %s (%v)", out.Text, err)
				}
			}
		})
	}
}

func TestMachineSocketMatchesDefaultConnection(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root)
	script := `#!/bin/sh
case "$*" in
    'system connection list --format json')
        printf '%s\n' '[{"Name":"other","URI":"ssh://core@127.0.0.1:56000/run/user/1000/podman/podman.sock","Default":false},{"Name":"work","URI":"ssh://core@127.0.0.1:55000/run/user/1000/podman/podman.sock","Default":true}]'
        ;;
    'machine inspect work')
        printf '%s\n' '[{"Name":"work","State":"running","Rootful":false,"SSHConfig":{"Port":55000},"ConnectionInfo":{"PodmanSocket":{"Path":"/var/folders/test/T/podman/work-api.sock"}}}]'
        ;;
    *) exit 99 ;;
esac`
	if err := os.WriteFile(filepath.Join(root, "podman"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	runner := Runner{Settings: config.Settings{Engine: "podman", State: root}, Audit: state.Audit(root)}
	path, err := runner.machineSocket(t.Context(), "")
	if err != nil || path != "/var/folders/test/T/podman/work-api.sock" {
		t.Fatalf("socket for the default Podman connection: %q (%v)", path, err)
	}
}
