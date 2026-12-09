package templates

import (
	"bytes"
	"fmt"
	"strings"
	"text/template"

	"github.com/FireSwitch-technology/vpsdeploy/config"
)

const systemdUnitTemplate = `[Unit]
Description={{ .Description }}
After={{ .After }}

[Service]
Type={{ .Type }}
{{- if .User }}
User={{ .User }}
{{- end }}
WorkingDirectory={{ .WorkingDir }}
EnvironmentFile={{ .EnvironmentFile }}
ExecStart={{ .ExecStart }}
Restart={{ .Restart }}
RestartSec={{ .RestartSec }}
StandardOutput=journal
StandardError=journal
SyslogIdentifier={{ .SyslogIdentifier }}
TimeoutStopSec={{ .TimeoutStopSec }}
KillMode=control-group
SendSIGKILL=yes

[Install]
WantedBy=multi-user.target
`

var compiledSystemdTmpl = template.Must(template.New("systemd").Parse(systemdUnitTemplate))

// SystemdUnitData holds template parameters for rendering a systemd service unit file.
type SystemdUnitData struct {
	Description      string
	After            string
	Type             string
	User             string
	WorkingDir       string
	EnvironmentFile  string
	ExecStart        string
	Restart          string
	RestartSec       string
	SyslogIdentifier string
	TimeoutStopSec   string
}

// RenderSystemdUnit renders a systemd .service unit file from data.
func RenderSystemdUnit(data SystemdUnitData) (string, error) {
	if strings.TrimSpace(data.After) == "" {
		data.After = "network-online.target"
	}
	if strings.TrimSpace(data.Type) == "" {
		data.Type = "simple"
	}
	if strings.TrimSpace(data.Restart) == "" {
		data.Restart = "on-failure"
	}
	if strings.TrimSpace(data.RestartSec) == "" {
		data.RestartSec = "10s"
	}
	if strings.TrimSpace(data.TimeoutStopSec) == "" {
		data.TimeoutStopSec = "30s"
	}
	if strings.TrimSpace(data.ExecStart) == "" {
		return "", fmt.Errorf("ExecStart is required")
	}

	var buf bytes.Buffer
	if err := compiledSystemdTmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("render systemd unit: %w", err)
	}
	return buf.String(), nil
}

// UnitFromTargetService builds SystemdUnitData for a target service.
func UnitFromTargetService(project string, target *config.Target, svc *config.Service) SystemdUnitData {
	desc := strings.TrimSpace(svc.Description)
	if desc == "" {
		if project != "" {
			desc = fmt.Sprintf("%s %s (%s)", project, svc.Name, target.Name)
		} else {
			desc = fmt.Sprintf("%s (%s)", svc.Unit, target.Name)
		}
	}

	after := []string{"network-online.target"}
	if target.Infra.Postgres.Enabled {
		after = append(after, "postgresql.service")
	}
	if target.Infra.Redis {
		after = append(after, "redis.service")
	}

	return SystemdUnitData{
		Description:      desc,
		After:            strings.Join(after, " "),
		Type:             "simple",
		User:             strings.TrimSpace(svc.User),
		WorkingDir:       target.WorkingDir,
		EnvironmentFile:  target.RemoteEnvPath,
		ExecStart:        svc.ExecStart,
		Restart:          svc.Restart,
		RestartSec:       svc.RestartSec,
		SyslogIdentifier: svc.Unit,
		TimeoutStopSec:   svc.TimeoutStopSec,
	}
}
