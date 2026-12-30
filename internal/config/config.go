package config

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"
	"stackbridge/internal/protocol"
)

type Settings struct {
	Shared     string        `toml:"exchange_inbox"`
	State      string        `toml:"state_dir"`
	Engine     string        `toml:"engine"`
	Compose    []string      `toml:"compose"`
	Poll       time.Duration `toml:"poll_interval"`
	MaxQueue   int           `toml:"max_queue"`
	MaxRequest int64         `toml:"max_request_bytes"`
	MaxOutput  int           `toml:"max_output_bytes"`
	TTL        time.Duration `toml:"result_ttl"`
	Timeout    time.Duration `toml:"default_timeout"`
}

type Defaults struct {
	LogLines int    `toml:"max_log_lines"`
	Limits   Limits `toml:"limits"`
	Ports    string `toml:"ports"`
}

type Config struct {
	Helper   Settings `toml:"helper"`
	Defaults Defaults `toml:"defaults"`
	Dir      string   `toml:"-"`
	Root     string   `toml:"-"`
}

type Limits struct {
	CPUs   float64 `toml:"cpus"`
	Memory string  `toml:"memory"`
}

type Job struct {
	Enabled *bool             `toml:"enabled,omitempty" json:"-"`
	Service string            `toml:"service" json:"service"`
	Command []string          `toml:"command" json:"command"`
	User    string            `toml:"user,omitempty" json:"user,omitempty"`
	Workdir string            `toml:"workdir,omitempty" json:"workdir,omitempty"`
	Env     map[string]string `toml:"env,omitempty" json:"env,omitempty"`
	Timeout string            `toml:"timeout,omitempty" json:"timeout,omitempty"`
}

// IsEnabled treats jobs written before the enabled setting as enabled.
func (j Job) IsEnabled() bool {
	return j.Enabled == nil || *j.Enabled
}

type Allow struct {
	Caps           []string            `toml:"cap_add"`
	Mounts         []string            `toml:"mounts"`
	Volumes        []string            `toml:"external_volumes"`
	Networks       []string            `toml:"external_networks"`
	Tmpfs          map[string][]string `toml:"tmpfs,omitempty"`
	BindMounts     map[string][]string `toml:"bind_mounts,omitempty"`
	PublishedPorts map[string][]string `toml:"published_ports,omitempty"`
}

type Project struct {
	Name             string            `toml:"-"`
	Dir              string            `toml:"dir"`
	GitCommon        string            `toml:"git_common_dir,omitempty"`
	Files            []string          `toml:"compose_files"`
	EnvFiles         []string          `toml:"env_files"`
	Profiles         []string          `toml:"profiles"`
	AllowBuild       bool              `toml:"allow_build"`
	AllowReset       bool              `toml:"allow_reset_data"`
	LogLines         int               `toml:"max_log_lines"`
	Services         []string          `toml:"services"`
	Images           []string          `toml:"images"`
	Ports            string            `toml:"ports"`
	Limits           Limits            `toml:"limits"`
	Jobs             map[string]Job    `toml:"jobs,omitempty"`
	Allow            Allow             `toml:"allow"`
	ComposeBaseline  string            `toml:"compose_baseline,omitempty"`
	ComposeBaselines map[string]string `toml:"-"`
	ProtectedPaths   []string          `toml:"-"`
}

type Approved struct {
	Services         []string          `toml:"services,omitempty"`
	Images           []string          `toml:"images,omitempty"`
	Profiles         []string          `toml:"profiles,omitempty"`
	Jobs             map[string]Job    `toml:"jobs,omitempty"`
	ComposeBaselines map[string]string `toml:"compose_baselines,omitempty"`
	Allow            *Allow            `toml:"allow,omitempty"`
}

// MergeAllow adds approved exception entries without sharing mutable slices or maps.
func MergeAllow(base, extra Allow) Allow {
	merge := func(a, b []string) []string { return append(slices.Clone(a), b...) }
	scoped := func(a, b map[string][]string) map[string][]string {
		if len(a)+len(b) == 0 {
			return nil
		}
		result := make(map[string][]string, len(a)+len(b))
		for service, entries := range a {
			result[service] = slices.Clone(entries)
		}
		for service, entries := range b {
			result[service] = append(result[service], entries...)
		}
		return result
	}
	return Allow{
		Caps: merge(base.Caps, extra.Caps), Mounts: merge(base.Mounts, extra.Mounts),
		Volumes: merge(base.Volumes, extra.Volumes), Networks: merge(base.Networks, extra.Networks),
		Tmpfs: scoped(base.Tmpfs, extra.Tmpfs), BindMounts: scoped(base.BindMounts, extra.BindMounts),
		PublishedPorts: scoped(base.PublishedPorts, extra.PublishedPorts),
	}
}

func Within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

func Abs(path string) (string, error) {
	if path == "" {
		return "", errors.New("empty path")
	}
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, path[2:])
	}
	return filepath.Abs(path)
}

func Canonical(path string) (string, error) {
	abs, err := Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

func Secure(path string, directory bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0077 != 0 ||
		(directory && !info.IsDir()) || (!directory && (!info.Mode().IsRegular() || stat.Nlink != 1)) {
		return fmt.Errorf("%s must be owned by the helper user and private (0700 directory or 0600 regular file)", path)
	}
	return nil
}

func PrivateDir(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	return Secure(path, true)
}

func Decode(path string, target any) error {
	if err := Secure(path, false); err != nil {
		return err
	}
	meta, err := toml.DecodeFile(path, target)
	if err != nil {
		return err
	}
	if fields := meta.Undecoded(); len(fields) != 0 {
		return fmt.Errorf("%s: unknown setting %s", path, fields[0])
	}
	return nil
}

const exchangeDirName = "stackbridge-exchange-inbox"

var ErrRootRequired = errors.New("set STACKBRIDGE_ROOT or pass --root with an absolute path")

func readHost(root string) (Config, error) {
	if root == "" {
		return Config{}, ErrRootRequired
	}
	root = filepath.Clean(root)
	if !filepath.IsAbs(root) || root == string(filepath.Separator) {
		return Config{}, errors.New("StackBridge root must be an absolute path other than /")
	}
	parent := filepath.Dir(root)
	if filepath.Base(root) == ".stackbridge" {
		parent = filepath.Dir(parent)
	}
	cfg := Config{
		Root: root,
		Dir:  filepath.Join(root, "config"),
		Helper: Settings{Shared: filepath.Join(parent, exchangeDirName), State: filepath.Join(root, "state"),
			Poll: time.Second, MaxQueue: 50, MaxRequest: 65536, MaxOutput: 1 << 20,
			TTL: 24 * time.Hour, Timeout: 10 * time.Minute},
		Defaults: Defaults{LogLines: 2000, Limits: Limits{4, "8g"}, Ports: "localhost-only"},
	}
	if err := Secure(cfg.Root, true); err != nil {
		return cfg, err
	}
	if err := Secure(cfg.Dir, true); err != nil {
		return cfg, err
	}
	err := Decode(filepath.Join(cfg.Dir, "config.toml"), &cfg)
	return cfg, err
}

// HostPaths reports existing or planned host locations without creating directories.
type HostPaths struct {
	Config, Projects, Approvals, State, Reviews, Snapshots, Shared string
	Configured                                                     bool
}

func Locations(root string) (HostPaths, error) {
	cfg, err := readHost(root)
	configured := err == nil
	if !configured && !errors.Is(err, os.ErrNotExist) {
		return HostPaths{}, err
	}
	paths := HostPaths{Configured: configured}
	for _, location := range []struct {
		path string
		dest *string
	}{
		{cfg.Dir, &paths.Config},
		{cfg.Helper.State, &paths.State},
		{cfg.Helper.Shared, &paths.Shared},
	} {
		resolved, err := Canonical(location.path)
		if errors.Is(err, os.ErrNotExist) {
			resolved, err = Abs(location.path)
		}
		if err != nil {
			return HostPaths{}, err
		}
		*location.dest = resolved
	}
	cfg.Dir, cfg.Helper.State = paths.Config, paths.State
	paths.Projects, paths.Approvals = cfg.ProjectsDir(), cfg.ApprovalsDir()
	paths.Reviews, paths.Snapshots = cfg.Helper.ReviewsDir(), cfg.Helper.SnapshotsDir()
	return paths, nil
}

func Load(root string) (Config, error) {
	cfg, err := readHost(root)
	if err != nil {
		return cfg, err
	}
	h := &cfg.Helper
	if h.Engine == "" {
		h.Engine = "auto"
	}
	switch h.Engine {
	case "auto":
		if len(h.Compose) != 0 {
			// A Compose command without an engine was historically backed by Podman.
			h.Engine = "podman"
		}
	case "docker", "podman":
		// An explicit engine limits detection to Compose commands for that engine.
	default:
		return cfg, errors.New("engine must be auto, docker, or podman")
	}
	if h.Poll <= 0 || h.TTL <= 0 || h.Timeout <= 0 || h.MaxQueue < 1 || h.MaxRequest < 1 ||
		h.MaxRequest > 16<<20 || h.MaxOutput < 256 || h.MaxOutput > 16<<20 {
		return cfg, errors.New("invalid helper limits or durations")
	}
	if h.Shared, err = Canonical(h.Shared); err != nil {
		return cfg, fmt.Errorf("exchange_inbox: %w", err)
	}
	if h.State, err = Abs(h.State); err != nil {
		return cfg, err
	}
	if cfg.Dir, err = Canonical(cfg.Dir); err != nil {
		return cfg, err
	}
	privateRoot, err := Canonical(cfg.Root)
	if err != nil {
		return cfg, err
	}
	if Within(h.Shared, privateRoot) || Within(privateRoot, h.Shared) {
		return cfg, errors.New("private root overlaps the shared directory")
	}
	if Within(h.Shared, cfg.Dir) || Within(cfg.Dir, h.Shared) || Within(h.Shared, h.State) {
		return cfg, errors.New("config and state must be outside the shared directory")
	}
	if err = PrivateDir(h.State); err != nil {
		return cfg, err
	}
	if h.State, err = Canonical(h.State); err != nil {
		return cfg, err
	}
	if Within(h.Shared, h.State) || Within(h.State, h.Shared) {
		return cfg, errors.New("state overlaps the shared directory")
	}
	for _, directory := range []string{cfg.ProjectsDir(), cfg.ApprovalsDir()} {
		if err := PrivateDir(directory); err != nil {
			return cfg, err
		}
		entries, err := os.ReadDir(directory)
		if err != nil {
			return cfg, err
		}
		for _, entry := range entries {
			if err := Secure(filepath.Join(directory, entry.Name()), false); err != nil {
				return cfg, err
			}
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return cfg, err
	}
	exe, err = Canonical(exe)
	if err != nil {
		return cfg, err
	}
	if Within(h.Shared, exe) {
		return cfg, errors.New("helper binary is inside the shared directory")
	}
	return cfg, nil
}

func (c Config) Projects() (map[string]Project, map[string]string, error) {
	entries, err := os.ReadDir(c.ProjectsDir())
	if err != nil {
		return nil, nil, err
	}
	projects, failures := map[string]Project{}, map[string]string{}
	for _, entry := range entries {
		name, found := strings.CutSuffix(entry.Name(), ".toml")
		if !found {
			continue
		}
		project, err := c.Project(name)
		if err != nil {
			failures[name] = err.Error()
		} else {
			projects[name] = project
		}
	}
	return projects, failures, nil
}

func (c Config) ApprovedPath(name string) string {
	return filepath.Join(c.ApprovalsDir(), name+".toml")
}

func (c Config) ProjectPath(name string) string {
	return filepath.Join(c.ProjectsDir(), name+".toml")
}

func (c Config) ProjectsDir() string {
	return filepath.Join(c.Dir, "projects")
}

func (c Config) ApprovalsDir() string {
	return filepath.Join(c.Dir, "approvals")
}

func (h Settings) ReviewsDir() string {
	return filepath.Join(h.State, "reviews")
}

func (h Settings) SnapshotsDir() string {
	return filepath.Join(h.State, "compose-snapshots")
}

func (c Config) Approvals(name string) (Approved, error) {
	var approved Approved
	err := Decode(c.ApprovedPath(name), &approved)
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	return approved, err
}

func (c Config) Project(name string) (Project, error) {
	p := Project{Name: name, Jobs: map[string]Job{}, Limits: c.Defaults.Limits, Ports: c.Defaults.Ports, LogLines: c.Defaults.LogLines}
	if !protocol.Project.MatchString(name) {
		return p, errors.New("invalid project name")
	}
	if err := Decode(c.ProjectPath(name), &p); err != nil {
		return p, err
	}
	var err error
	if p.Dir, err = Canonical(p.Dir); err != nil {
		return p, err
	}
	info, err := os.Stat(p.Dir)
	if err != nil || !info.IsDir() {
		return p, errors.New("project dir must be a directory")
	}
	paths, err := c.ProtectedPaths()
	if err != nil {
		return p, err
	}
	p.ProtectedPaths = paths
	for _, path := range paths {
		if Within(p.Dir, path) || Within(path, p.Dir) {
			return p, errors.New("project overlaps the helper's private paths or binary")
		}
	}
	if p.GitCommon != "" {
		if p.GitCommon, err = Canonical(p.GitCommon); err != nil {
			return p, err
		}
		info, err := os.Stat(p.GitCommon)
		if err != nil || !info.IsDir() || p.GitCommon == "/" ||
			Within(p.GitCommon, c.Dir) || Within(p.GitCommon, c.Helper.State) {
			return p, errors.New("invalid git_common_dir")
		}
	}
	if len(p.Files) == 0 || p.LogLines < 1 || !ValidLimits(p.Limits) ||
		(p.Ports != "localhost-only" && p.Ports != "any") {
		return p, errors.New("invalid project files, limits, logging or port policy")
	}
	for _, filename := range append(append([]string{}, p.Files...), p.EnvFiles...) {
		if !filepath.IsLocal(filename) {
			return p, fmt.Errorf("project input path must be relative: %q", filename)
		}
	}
	approved, err := c.Approvals(name)
	if err != nil {
		return p, err
	}
	p.Services = append(p.Services, approved.Services...)
	p.Images = append(p.Images, approved.Images...)
	p.Profiles = append(p.Profiles, approved.Profiles...)
	p.ComposeBaselines = approved.ComposeBaselines
	if approved.Allow != nil {
		p.Allow = MergeAllow(p.Allow, *approved.Allow)
	}
	for name, job := range approved.Jobs {
		if _, exists := p.Jobs[name]; exists {
			return p, fmt.Errorf("approved job %q conflicts with a hand-written job", name)
		}
		p.Jobs[name] = job
	}
	for name, job := range p.Jobs {
		if !protocol.Name.MatchString(name) || job.Validate() != nil {
			return p, fmt.Errorf("invalid job %q", name)
		}
	}
	return p, nil
}

// ProtectedPaths identifies the host files that a bind mount must not expose.
func (c Config) ProtectedPaths() ([]string, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	exe, err = Canonical(exe)
	if err != nil {
		return nil, err
	}
	return []string{c.Dir, c.Helper.State, exe}, nil
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (j Job) Validate() error {
	if !protocol.Name.MatchString(j.Service) || len(j.Command) == 0 || j.Command[0] == "" ||
		strings.HasPrefix(j.Command[0], "-") {
		return errors.New("job requires a valid service and command")
	}
	for _, value := range append(append([]string{}, j.Command...), j.User, j.Workdir) {
		if strings.ContainsRune(value, 0) || protocol.Clean(value) != value {
			return errors.New("job values cannot contain control characters")
		}
	}
	for key, value := range j.Env {
		if !envName.MatchString(key) || protocol.Clean(value) != value {
			return errors.New("invalid job environment")
		}
	}
	if j.Timeout != "" {
		if timeout, err := time.ParseDuration(j.Timeout); err != nil || timeout <= 0 {
			return errors.New("invalid job timeout")
		}
	}
	return nil
}

var quantity = regexp.MustCompile(`(?i)^([0-9]+)([kmgt]i?b?|b)?$`)

func Bytes(value string) (int64, error) {
	match := quantity.FindStringSubmatch(value)
	if match == nil {
		return 0, fmt.Errorf("invalid byte quantity: %q", value)
	}
	count, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		return 0, err
	}
	unit := strings.TrimRight(strings.ToLower(match[2]), "ib")
	if unit != "" {
		factor := int64(1) << uint(10*(strings.Index("kmgt", unit)+1))
		if count > math.MaxInt64/factor {
			return 0, errors.New("byte quantity too large")
		}
		count *= factor
	}
	return count, nil
}

func ValidLimits(l Limits) bool {
	memory, err := Bytes(l.Memory)
	return l.CPUs > 0 && l.CPUs <= 1e5 && err == nil && memory > 0
}
