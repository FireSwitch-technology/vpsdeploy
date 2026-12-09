package templates

import (
	"strings"
	"testing"

	"github.com/FireSwitch-technology/vpsdeploy/config"
)

func TestRenderSystemdUnit(t *testing.T) {
	target := &config.Target{
		Name:          "production",
		WorkingDir:    "/opt/myapp",
		RemoteEnvPath: "/opt/myapp/.env",
		Infra: config.InfraConfig{
			Postgres: config.PostgresConfig{Enabled: true},
			Redis:    true,
		},
	}
	svc := &config.Service{
		Name:           "api",
		Unit:           "myapp-api",
		ExecStart:      "/opt/myapp/bin/myapp-api --port=8080",
		User:           "www-data",
		Restart:        "on-failure",
		RestartSec:     "10s",
		TimeoutStopSec: "30s",
	}

	data := UnitFromTargetService("myapp", target, svc)
	rendered, err := RenderSystemdUnit(data)
	if err != nil {
		t.Fatalf("RenderSystemdUnit failed: %v", err)
	}

	expectedLines := []string{
		"Description=myapp api (production)",
		"After=network-online.target postgresql.service redis.service",
		"Type=simple",
		"User=www-data",
		"WorkingDirectory=/opt/myapp",
		"EnvironmentFile=/opt/myapp/.env",
		"ExecStart=/opt/myapp/bin/myapp-api --port=8080",
		"Restart=on-failure",
		"RestartSec=10s",
		"StandardOutput=journal",
		"StandardError=journal",
		"SyslogIdentifier=myapp-api",
		"TimeoutStopSec=30s",
		"KillMode=control-group",
		"SendSIGKILL=yes",
		"WantedBy=multi-user.target",
	}

	for _, line := range expectedLines {
		if !strings.Contains(rendered, line) {
			t.Errorf("expected rendered unit to contain %q\nGot:\n%s", line, rendered)
		}
	}
}

func TestRenderSystemdUnit_OmitsOptionalUser(t *testing.T) {
	rendered, err := RenderSystemdUnit(SystemdUnitData{
		Description:      "worker",
		WorkingDir:       "/opt/app",
		EnvironmentFile:  "/opt/app/.env",
		ExecStart:        "/opt/app/bin/worker",
		SyslogIdentifier: "app-worker",
	})
	if err != nil {
		t.Fatalf("RenderSystemdUnit failed: %v", err)
	}
	if strings.Contains(rendered, "User=") {
		t.Errorf("expected User= to be omitted when empty, got:\n%s", rendered)
	}
}

func TestStarterDeployConfig_ValidAndNoHardcodedSSHKey(t *testing.T) {
	cfg, err := config.LoadFromBytes([]byte(StarterDeployConfig))
	if err != nil {
		t.Fatalf("LoadFromBytes(StarterDeployConfig) failed: %v", err)
	}
	for _, targetName := range []string{"production", "development"} {
		target, err := cfg.Target(targetName)
		if err != nil {
			t.Fatalf("Target(%q) invalid: %v", targetName, err)
		}
		if target.SSHKey != "" {
			t.Errorf("target %q: expected default StarterDeployConfig SSHKey to be empty, got %q", targetName, target.SSHKey)
		}
	}
}
