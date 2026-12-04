package infra

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/FireSwitch-technology/vpsdeploy/config"
)

type mockCall struct {
	cmd string
}

type mockRunner struct {
	calls   []mockCall
	handler func(cmd string) (string, error)
}

func (m *mockRunner) Run(cmd string) (string, error) {
	m.calls = append(m.calls, mockCall{cmd: cmd})
	if m.handler != nil {
		return m.handler(cmd)
	}
	return "", nil
}

func TestBootstrap_PreservesExistingPostgresVersion(t *testing.T) {
	runner := &mockRunner{
		handler: func(cmd string) (string, error) {
			switch {
			case strings.Contains(cmd, "psql --version"):
				return "psql (PostgreSQL) 14.12 (Ubuntu 14.12-0ubuntu0.22.04.1)", nil
			case strings.Contains(cmd, "systemctl is-active --quiet postgresql"):
				return "active", nil
			case strings.Contains(cmd, "SELECT 1 FROM pg_database"):
				return "1", nil
			default:
				return "", nil
			}
		},
	}

	cfg := config.InfraConfig{
		Distro: "ubuntu",
		Postgres: config.PostgresConfig{
			Enabled:    true,
			Version:    "16",
			DBName:     "myapp_live",
			DBUser:     "myapp",
			DBPassword: "secret",
		},
	}

	var out bytes.Buffer
	if err := Bootstrap(runner, cfg, &out); err != nil {
		t.Fatalf("Bootstrap failed: %v", err)
	}

	for _, c := range runner.calls {
		if strings.Contains(c.cmd, "apt-get install") && strings.Contains(c.cmd, "postgresql-16") {
			t.Fatalf("expected existing PostgreSQL 14 to be preserved, but install command was run: %s", c.cmd)
		}
	}

	logOutput := out.String()
	if !strings.Contains(logOutput, "preserving existing version") {
		t.Errorf("expected preservation log message, got:\n%s", logOutput)
	}

	// Ensure pgcrypto setup command ran.
	var sawPgcrypto bool
	for _, c := range runner.calls {
		if strings.Contains(c.cmd, "CREATE EXTENSION IF NOT EXISTS pgcrypto") {
			sawPgcrypto = true
		}
	}
	if !sawPgcrypto {
		t.Errorf("expected CREATE EXTENSION IF NOT EXISTS pgcrypto to be executed")
	}
}

func TestBootstrap_InstallsPostgresWhenMissing(t *testing.T) {
	runner := &mockRunner{
		handler: func(cmd string) (string, error) {
			if strings.Contains(cmd, "psql --version") {
				return "", nil
			}
			if strings.Contains(cmd, "command -v 'redis-server'") {
				return "", errors.New("not found")
			}
			return "", nil
		},
	}

	cfg := config.InfraConfig{
		Distro: "ubuntu",
		Postgres: config.PostgresConfig{
			Enabled: true,
			Version: "16",
			DBName:  "myapp_dev",
			DBUser:  "myapp",
		},
		Redis: true,
	}

	var out bytes.Buffer
	if err := Bootstrap(runner, cfg, &out); err != nil {
		t.Fatalf("Bootstrap failed: %v", err)
	}

	var sawPGInstall, sawRedisInstall bool
	for _, c := range runner.calls {
		if strings.Contains(c.cmd, "postgresql-16") && strings.Contains(c.cmd, "postgresql-contrib") {
			sawPGInstall = true
		}
		if strings.Contains(c.cmd, "apt-get install") && strings.Contains(c.cmd, "redis-server") {
			sawRedisInstall = true
		}
	}
	if !sawPGInstall {
		t.Errorf("expected resilient PostgreSQL install command when missing")
	}
	if !sawRedisInstall {
		t.Errorf("expected redis-server install command when missing")
	}
}

func TestBuildPostgresInstallCommand_RHELFallback(t *testing.T) {
	cmd := BuildPostgresInstallCommand("rocky", "16")
	if !strings.Contains(cmd, "dnf") || !strings.Contains(cmd, "postgresql16-server") || !strings.Contains(cmd, "postgresql-server") {
		t.Fatalf("unexpected rocky install command:\n%s", cmd)
	}
}

func TestBuildPostgresSetupCommand_IdempotentAndEscaped(t *testing.T) {
	cmd, err := BuildPostgresSetupCommand(config.PostgresConfig{
		Enabled:    true,
		DBName:     "myapp_live",
		DBUser:     "myapp",
		DBPassword: "o'malley",
	})
	if err != nil {
		t.Fatalf("BuildPostgresSetupCommand failed: %v", err)
	}
	if !strings.Contains(cmd, "pg_roles") || !strings.Contains(cmd, "pg_database") || !strings.Contains(cmd, "CREATE EXTENSION IF NOT EXISTS pgcrypto") {
		t.Fatalf("missing expected idempotent SQL clauses:\n%s", cmd)
	}
	if got := escapeSQLString("o'malley"); got != "o''malley" {
		t.Fatalf("escapeSQLString = %q, want o''malley", got)
	}
	if !strings.Contains(cmd, "malley") {
		t.Fatalf("expected password fragment in setup command, got:\n%s", cmd)
	}

	if _, err := BuildPostgresSetupCommand(config.PostgresConfig{DBName: "bad;name"}); err == nil {
		t.Fatal("expected error for invalid database identifier")
	}
}

func TestCheck_ReportsUnhealthyWhenDBMissing(t *testing.T) {
	runner := &mockRunner{
		handler: func(cmd string) (string, error) {
			switch {
			case strings.Contains(cmd, "psql --version"):
				return "psql (PostgreSQL) 15.6", nil
			case strings.Contains(cmd, "systemctl is-active --quiet postgresql"):
				return "active", nil
			case strings.Contains(cmd, "SELECT 1 FROM pg_database"):
				return "", nil
			default:
				return "", nil
			}
		},
	}

	res, err := Check(runner, config.InfraConfig{
		Distro: "debian",
		Postgres: config.PostgresConfig{
			Enabled: true,
			DBName:  "missing_db",
		},
	})
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if res.AllHealthy {
		t.Fatalf("expected AllHealthy=false when database is missing")
	}
	if !res.Postgres.Installed || !res.Postgres.Running {
		t.Fatalf("expected Postgres installed & running, got %+v", res.Postgres)
	}
}

func TestCheck_SurfacesSSHTransportError(t *testing.T) {
	runner := &mockRunner{
		handler: func(cmd string) (string, error) {
			return "", errors.New("new ssh session: EOF")
		},
	}

	_, err := Check(runner, config.InfraConfig{
		Distro: "ubuntu",
		Postgres: config.PostgresConfig{
			Enabled: true,
		},
		Redis: true,
	})
	if err == nil || !strings.Contains(err.Error(), "new ssh session") {
		t.Fatalf("expected transport error to be returned, got %v", err)
	}
}

func TestCheck_MarksRunningServiceInstalledViaPgrep(t *testing.T) {
	runner := &mockRunner{
		handler: func(cmd string) (string, error) {
			switch {
			case strings.Contains(cmd, "command -v 'redis-server'"):
				return "", errors.New("exit status 1")
			case strings.Contains(cmd, "systemctl is-active"):
				return "", errors.New("exit status 3")
			case strings.Contains(cmd, "pgrep -x 'redis-server'"):
				return "active", nil
			default:
				return "", nil
			}
		},
	}

	res, err := Check(runner, config.InfraConfig{
		Distro: "ubuntu",
		Redis:  true,
	})
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if !res.Redis.Installed || !res.Redis.Running || !res.AllHealthy {
		t.Fatalf("expected Redis installed & running via pgrep fallback, got %+v (AllHealthy=%v)", res.Redis, res.AllHealthy)
	}
}

func TestCheck_SurfacesPostgresDBQueryError(t *testing.T) {
	runner := &mockRunner{
		handler: func(cmd string) (string, error) {
			switch {
			case strings.Contains(cmd, "psql --version"):
				return "psql (PostgreSQL) 12.22", nil
			case strings.Contains(cmd, "systemctl is-active --quiet postgresql"):
				return "active", nil
			case strings.Contains(cmd, "SELECT 1 FROM pg_database"):
				return "", errors.New("psql: FATAL: Peer authentication failed")
			default:
				return "", nil
			}
		},
	}

	res, err := Check(runner, config.InfraConfig{
		Distro: "ubuntu",
		Postgres: config.PostgresConfig{
			Enabled: true,
			DBName:  "zofu_live",
		},
	})
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if res.AllHealthy {
		t.Fatalf("expected AllHealthy=false on db query error")
	}
	if !strings.Contains(res.Postgres.Details, "db=error") || !strings.Contains(res.Postgres.Details, "Peer authentication failed") {
		t.Fatalf("expected db=error with details, got %q", res.Postgres.Details)
	}
}
