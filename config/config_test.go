package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadFromBytes_MultiTargetAndNonBinaryServices(t *testing.T) {
	yamlData := `
project: "myapp"

targets:
  production:
    host: "123.45.67.89"
    user: "deploy"
    ssh_key: "~/.ssh/id_ed25519"
    remote_bin_dir: "/opt/myapp/bin"
    remote_env_path: "/opt/myapp/.env"
    working_dir: "/opt/myapp"
    env_file: ".env.production"
    infra:
      distro: "ubuntu"
      postgres:
        enabled: true
        version: "16"
        db_name: "myapp_live"
        db_user: "myapp"
      redis: true
    migrations:
      mode: "sql"
      dir: "./migrations"
    services:
      api:
        unit: "myapp-api"
        local_artifact: "./bin/myapp-api"
        cmd_path: "./cmd/api"
        exec_start: "/opt/myapp/bin/myapp-api"
      web:
        unit: "myapp-web"
        upload: false
        exec_start: "/usr/bin/node /opt/myapp/dist/server.js"
        user: "www-data"

  development:
    host: "123.45.67.89"
    remote_bin_dir: "/opt/myapp/dev/bin"
    remote_env_path: "/opt/myapp/dev/.env"
    working_dir: "/opt/myapp/dev"
    services:
      api:
        unit: "myapp-api-dev"
        local_artifact: "./bin/myapp-api-dev"
        build_cmd: "GOOS=linux GOARCH=amd64 go build -o ./bin/myapp-api-dev ./cmd/api"
        exec_start: "/opt/myapp/dev/bin/myapp-api-dev"
`

	cfg, err := LoadFromBytes([]byte(yamlData))
	if err != nil {
		t.Fatalf("LoadFromBytes failed: %v", err)
	}
	if cfg.Project != "myapp" {
		t.Fatalf("expected project myapp, got %q", cfg.Project)
	}

	prod, err := cfg.Target("production")
	if err != nil {
		t.Fatalf("Target(production) failed: %v", err)
	}
	if prod.Port != 22 {
		t.Errorf("expected default port 22, got %d", prod.Port)
	}
	if !prod.Services["api"].ShouldUpload() {
		t.Errorf("expected api service ShouldUpload() = true")
	}
	if prod.Services["web"].ShouldUpload() {
		t.Errorf("expected web service ShouldUpload() = false")
	}
	if got := prod.Services["api"].EffectiveBuildCmd(); !strings.Contains(got, "go build -o ./bin/myapp-api ./cmd/api") {
		t.Errorf("unexpected default build cmd: %q", got)
	}

	dev, err := cfg.Target("development")
	if err != nil {
		t.Fatalf("Target(development) failed: %v", err)
	}
	if dev.User != "root" {
		t.Errorf("expected default user root, got %q", dev.User)
	}
	if dev.Migrations.Mode != "none" {
		t.Errorf("expected default migrations mode none, got %q", dev.Migrations.Mode)
	}
}

func TestLoadFromBytes_ValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		yaml string
	}{
		{
			name: "missing targets",
			yaml: `project: x`,
		},
		{
			name: "unknown field",
			yaml: "project: x\ntargets:\n  prod:\n    unknown_key: 1\n",
		},
		{
			name: "invalid migration mode",
			yaml: `
targets:
  prod:
    host: 1.2.3.4
    remote_bin_dir: /opt/app/bin
    remote_env_path: /opt/app/.env
    working_dir: /opt/app
    migrations:
      mode: invalid
    services:
      api:
        unit: app
        exec_start: /opt/app/bin/app
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := LoadFromBytes([]byte(tc.yaml))
			if err != nil {
				return
			}
			if _, err := cfg.Target("prod"); err == nil {
				t.Fatalf("expected validation error for case %q", tc.name)
			}
		})
	}
}

func TestFindConfigFile_ParentSearch(t *testing.T) {
	root := t.TempDir()
	cfgPath := filepath.Join(root, DefaultConfigFilename)
	if err := os.WriteFile(cfgPath, []byte("targets:\n  prod:\n    host: 1.1.1.1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(root, "cmd", "api")
	if err := os.MkdirAll(nested, 0755); err != nil {
		t.Fatal(err)
	}

	found, err := FindConfigFile(nested, "")
	if err != nil {
		t.Fatalf("FindConfigFile failed: %v", err)
	}
	if found != cfgPath {
		t.Fatalf("expected %q, got %q", cfgPath, found)
	}
}

func TestParseEnv(t *testing.T) {
	input := `
# Comment
APP_ENV="production"
export DB_HOST='localhost'
DB_PORT=5432
DATABASE_URL=postgres://user:pass@localhost:5432/db?sslmode=disable
`
	vars, err := ParseEnv(strings.NewReader(input))
	if err != nil {
		t.Fatalf("ParseEnv failed: %v", err)
	}
	if vars["APP_ENV"] != "production" {
		t.Errorf("APP_ENV = %q", vars["APP_ENV"])
	}
	if vars["DB_HOST"] != "localhost" {
		t.Errorf("DB_HOST = %q", vars["DB_HOST"])
	}
	if vars["DB_PORT"] != "5432" {
		t.Errorf("DB_PORT = %q", vars["DB_PORT"])
	}
}
