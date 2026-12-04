package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// DefaultConfigFilename is the default configuration filename searched for by vpsdeploy.
const DefaultConfigFilename = ".deploy.yml"

// Config is the root configuration loaded from .deploy.yml.
type Config struct {
	Project string             `yaml:"project"`
	Targets map[string]*Target `yaml:"targets"`
}

// Target describes a deployment environment (e.g. production, development) on a Linux VPS.
type Target struct {
	Name            string              `yaml:"-"`
	Host            string              `yaml:"host"`
	Port            int                 `yaml:"port"`
	User            string              `yaml:"user"`
	SSHKey          string              `yaml:"ssh_key"`
	SSHPassword     string              `yaml:"ssh_password"`
	RemoteBinDir    string              `yaml:"remote_bin_dir"`
	RemoteEnvPath   string              `yaml:"remote_env_path"`
	WorkingDir      string              `yaml:"working_dir"`
	EnvFile         string              `yaml:"env_file"`
	VPSDeployBinary string              `yaml:"vpsdeploy_binary,omitempty"`
	Infra           InfraConfig         `yaml:"infra"`
	Migrations      MigrationsConfig    `yaml:"migrations"`
	Services        map[string]*Service `yaml:"services"`
}

// InfraConfig defines OS packages and managed services to bootstrap on the VPS.
type InfraConfig struct {
	Distro   string         `yaml:"distro"`
	Postgres PostgresConfig `yaml:"postgres"`
	Redis    bool           `yaml:"redis"`
	Nginx    bool           `yaml:"nginx"`
	Caddy    bool           `yaml:"caddy"`
	Packages []string       `yaml:"packages"`
}

// PostgresConfig configures PostgreSQL provisioning on the VPS.
type PostgresConfig struct {
	Enabled    bool   `yaml:"enabled"`
	Version    string `yaml:"version"`
	DBName     string `yaml:"db_name"`
	DBUser     string `yaml:"db_user"`
	DBPassword string `yaml:"db_password"`
}

// MigrationsConfig configures database migration execution during deployment.
type MigrationsConfig struct {
	Mode    string `yaml:"mode"`    // "sql" | "command" | "none"
	Dir     string `yaml:"dir"`     // local migrations directory for "sql" mode
	Command string `yaml:"command"` // remote command for "command" mode
}

// Service describes a single systemd-managed service within a deployment target.
type Service struct {
	Name           string `yaml:"-"`
	Unit           string `yaml:"unit"`
	LocalArtifact  string `yaml:"local_artifact"`
	Upload         *bool  `yaml:"upload,omitempty"`
	BuildCmd       string `yaml:"build_cmd"`
	CmdPath        string `yaml:"cmd_path,omitempty"`
	ExecStart      string `yaml:"exec_start"`
	User           string `yaml:"user,omitempty"`
	Description    string `yaml:"description,omitempty"`
	Restart        string `yaml:"restart,omitempty"`
	RestartSec     string `yaml:"restart_sec,omitempty"`
	TimeoutStopSec string `yaml:"timeout_stop_sec,omitempty"`
}

// FindConfigFile locates the configuration file.
// If explicitPath is non-empty and not the default filename, it checks that path directly.
// Otherwise, it searches startDir and its parent directories for explicitPath (or DefaultConfigFilename).
func FindConfigFile(startDir, explicitPath string) (string, error) {
	name := strings.TrimSpace(explicitPath)
	if name == "" {
		name = DefaultConfigFilename
	}

	if filepath.IsAbs(name) {
		if _, err := os.Stat(name); err != nil {
			return "", fmt.Errorf("config file %q: %w", name, err)
		}
		return name, nil
	}

	if startDir == "" {
		var err error
		startDir, err = os.Getwd()
		if err != nil {
			return "", fmt.Errorf("determine working directory: %w", err)
		}
	}

	// If the caller explicitly specified a custom path (not default .deploy.yml), check relative to startDir first.
	if explicitPath != "" && explicitPath != DefaultConfigFilename {
		candidate := filepath.Join(startDir, name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, nil
		}
		return "", fmt.Errorf("config file %q not found", candidate)
	}

	dir, err := filepath.Abs(startDir)
	if err != nil {
		return "", fmt.Errorf("resolve directory %q: %w", startDir, err)
	}

	for {
		candidate := filepath.Join(dir, name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	return "", fmt.Errorf("could not find %q in %q or any parent directory", name, startDir)
}

// Load reads and parses a YAML deployment configuration file from disk.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	cfg, err := LoadFromBytes(data)
	if err != nil {
		return nil, fmt.Errorf("parse config %q: %w", path, err)
	}
	return cfg, nil
}

// LoadFromBytes parses YAML configuration bytes and applies defaults.
func LoadFromBytes(data []byte) (*Config, error) {
	var cfg Config
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("decode yaml: %w", err)
	}

	if len(cfg.Targets) == 0 {
		return nil, errors.New("config must define at least one target under 'targets'")
	}

	for name, t := range cfg.Targets {
		if t == nil {
			return nil, fmt.Errorf("target %q is empty", name)
		}
		t.applyDefaults(name)
	}

	return &cfg, nil
}

// Target returns a validated target configuration by name.
func (c *Config) Target(name string) (*Target, error) {
	if c == nil {
		return nil, errors.New("config is nil")
	}
	t, ok := c.Targets[name]
	if !ok {
		available := c.TargetNames()
		return nil, fmt.Errorf("target %q not found (available: %s)", name, strings.Join(available, ", "))
	}
	if err := t.Validate(); err != nil {
		return nil, fmt.Errorf("target %q: %w", name, err)
	}
	return t, nil
}

// TargetNames returns sorted target names defined in the config.
func (c *Config) TargetNames() []string {
	names := make([]string, 0, len(c.Targets))
	for name := range c.Targets {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (t *Target) applyDefaults(name string) {
	t.Name = name
	if t.Port == 0 {
		t.Port = 22
	}
	if strings.TrimSpace(t.User) == "" {
		t.User = "root"
	}
	if strings.TrimSpace(t.Infra.Distro) == "" {
		t.Infra.Distro = "ubuntu"
	} else {
		t.Infra.Distro = strings.ToLower(strings.TrimSpace(t.Infra.Distro))
	}
	if strings.TrimSpace(t.Migrations.Mode) == "" {
		t.Migrations.Mode = "none"
	} else {
		t.Migrations.Mode = strings.ToLower(strings.TrimSpace(t.Migrations.Mode))
	}

	for svcName, svc := range t.Services {
		if svc == nil {
			continue
		}
		svc.Name = svcName
		if strings.TrimSpace(svc.Unit) == "" {
			svc.Unit = svcName
		}
		if strings.TrimSpace(svc.Restart) == "" {
			svc.Restart = "on-failure"
		}
		if strings.TrimSpace(svc.RestartSec) == "" {
			svc.RestartSec = "10s"
		}
		if strings.TrimSpace(svc.TimeoutStopSec) == "" {
			svc.TimeoutStopSec = "30s"
		}
	}
}

// Validate checks that required target fields and service definitions are consistent.
func (t *Target) Validate() error {
	if strings.TrimSpace(t.Host) == "" {
		return errors.New("host is required")
	}
	if t.Port < 1 || t.Port > 65535 {
		return fmt.Errorf("invalid port %d", t.Port)
	}
	if strings.TrimSpace(t.WorkingDir) == "" {
		return errors.New("working_dir is required")
	}
	if strings.TrimSpace(t.RemoteBinDir) == "" {
		return errors.New("remote_bin_dir is required")
	}
	if strings.TrimSpace(t.RemoteEnvPath) == "" {
		return errors.New("remote_env_path is required")
	}

	switch t.Infra.Distro {
	case "ubuntu", "debian", "centos", "rhel", "rocky":
	default:
		return fmt.Errorf("unsupported infra.distro %q (expected ubuntu, debian, centos, rhel, or rocky)", t.Infra.Distro)
	}

	switch t.Migrations.Mode {
	case "sql":
		if strings.TrimSpace(t.Migrations.Dir) == "" {
			return errors.New("migrations.dir is required when migrations.mode is \"sql\"")
		}
	case "command":
		if strings.TrimSpace(t.Migrations.Command) == "" {
			return errors.New("migrations.command is required when migrations.mode is \"command\"")
		}
	case "none":
	default:
		return fmt.Errorf("unsupported migrations.mode %q (expected sql, command, or none)", t.Migrations.Mode)
	}

	if len(t.Services) == 0 {
		return errors.New("at least one service must be defined under services")
	}
	for name, svc := range t.Services {
		if svc == nil {
			return fmt.Errorf("service %q is empty", name)
		}
		if strings.TrimSpace(svc.Unit) == "" {
			return fmt.Errorf("service %q: unit is required", name)
		}
		if strings.TrimSpace(svc.ExecStart) == "" {
			return fmt.Errorf("service %q: exec_start is required", name)
		}
		if svc.Upload != nil && *svc.Upload && strings.TrimSpace(svc.LocalArtifact) == "" {
			return fmt.Errorf("service %q: upload is true but local_artifact is empty", name)
		}
	}

	return nil
}

// ServiceNames returns sorted service keys for deterministic iteration.
func (t *Target) ServiceNames() []string {
	names := make([]string, 0, len(t.Services))
	for name := range t.Services {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ShouldUpload returns true if the service has a local artifact to upload via SCP.
func (s *Service) ShouldUpload() bool {
	if s.Upload != nil {
		return *s.Upload
	}
	return strings.TrimSpace(s.LocalArtifact) != ""
}

// EffectiveBuildCmd returns the explicit build_cmd or a default Go Linux build command if cmd_path is set.
func (s *Service) EffectiveBuildCmd() string {
	if strings.TrimSpace(s.BuildCmd) != "" {
		return s.BuildCmd
	}
	if strings.TrimSpace(s.CmdPath) != "" {
		out := strings.TrimSpace(s.LocalArtifact)
		if out == "" {
			out = "./bin/" + s.Unit
		}
		return fmt.Sprintf("GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o %s %s", out, s.CmdPath)
	}
	return ""
}
