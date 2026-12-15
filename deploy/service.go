package deploy

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/FireSwitch-technology/vpsdeploy/config"
	"github.com/FireSwitch-technology/vpsdeploy/sshutil"
)

// ServiceOptions configures remote service inspection or control.
type ServiceOptions struct {
	Lines  int
	Out    io.Writer
	ErrOut io.Writer
	Prompt sshutil.PromptFunc
}

// ServiceCheckStatus describes the live health of a single deployed systemd service.
type ServiceCheckStatus struct {
	Name          string
	Unit          string
	UnitFileFound bool
	EnvFileFound  bool
	BinaryPath    string
	BinaryFound   bool
	ActiveState   string
	SubState      string
	MainPID       string
	NRestarts     int
	StartedAt     string
	StaleBinary   bool     // true when MainPID is executing a " (deleted)" binary
	OrphanPIDs    []string // PIDs running BinaryPath outside the unit's systemd cgroup
	Healthy       bool
	Issues        []string
}

// ServiceCheckResult aggregates health checks across one or more services in a target.
type ServiceCheckResult struct {
	Target     string
	Services   []ServiceCheckStatus
	AllHealthy bool
}

// ControlService runs check, status, logs, restart, or stop against one or all services in targetName.
func ControlService(cfg *config.Config, targetName, action, serviceName string, opts ServiceOptions) error {
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}
	errOut := opts.ErrOut
	if errOut == nil {
		errOut = os.Stderr
	}
	if opts.Lines <= 0 {
		opts.Lines = 100
	}

	target, err := cfg.Target(targetName)
	if err != nil {
		return err
	}

	services, err := selectServices(target, serviceName)
	if err != nil {
		return err
	}

	action = strings.ToLower(strings.TrimSpace(action))
	switch action {
	case "check":
		res, err := checkServicesWithTarget(target, services, opts)
		if err != nil {
			return err
		}
		printServiceCheckResult(out, target, res)
		if !res.AllHealthy {
			return errors.New("one or more services are unhealthy")
		}
		return nil
	case "status", "logs", "restart", "stop":
	default:
		return fmt.Errorf("unknown service action %q (expected check, status, logs, restart, or stop)", action)
	}

	client, err := sshutil.Connect(sshutil.Config{
		Host:        target.Host,
		Port:        target.Port,
		User:        target.User,
		SSHKey:      target.SSHKey,
		SSHPassword: target.SSHPassword,
		Prompt:      opts.Prompt,
	})
	if err != nil {
		return err
	}
	defer client.Close()

	for _, svc := range services {
		fmt.Fprintf(out, "==> %s %s (%s)\n", action, svc.Name, svc.Unit)
		switch action {
		case "status":
			cmd := sshutil.SudoWrap(client.User(), fmt.Sprintf("systemctl status %s --no-pager || true", sshutil.ShellQuote(svc.Unit)))
			if err := client.RunStreaming(cmd, out, errOut); err != nil {
				return fmt.Errorf("status %s: %w", svc.Unit, err)
			}
		case "logs":
			cmd := sshutil.SudoWrap(client.User(), fmt.Sprintf("journalctl -u %s -n %d --no-pager", sshutil.ShellQuote(svc.Unit), opts.Lines))
			if err := client.RunStreaming(cmd, out, errOut); err != nil {
				return fmt.Errorf("logs %s: %w", svc.Unit, err)
			}
		case "restart":
			cmd := sshutil.SudoWrap(client.User(), fmt.Sprintf("systemctl restart %s", sshutil.ShellQuote(svc.Unit)))
			if _, err := client.Run(cmd); err != nil {
				return fmt.Errorf("restart %s: %w", svc.Unit, err)
			}
			fmt.Fprintf(out, "  -> restarted %s\n", svc.Unit)
		case "stop":
			cmd := sshutil.SudoWrap(client.User(), fmt.Sprintf("systemctl stop %s", sshutil.ShellQuote(svc.Unit)))
			if _, err := client.Run(cmd); err != nil {
				return fmt.Errorf("stop %s: %w", svc.Unit, err)
			}
			fmt.Fprintf(out, "  -> stopped %s\n", svc.Unit)
		}
	}

	return nil
}

// CheckServices inspects systemd unit state, binary/env files, stale deleted binaries,
// and orphaned processes for one or all services in targetName without mutating state.
func CheckServices(cfg *config.Config, targetName, serviceName string, opts ServiceOptions) (*ServiceCheckResult, error) {
	target, err := cfg.Target(targetName)
	if err != nil {
		return nil, err
	}
	services, err := selectServices(target, serviceName)
	if err != nil {
		return nil, err
	}
	return checkServicesWithTarget(target, services, opts)
}

func checkServicesWithTarget(target *config.Target, services []*config.Service, opts ServiceOptions) (*ServiceCheckResult, error) {
	out := opts.Out
	if out == nil {
		out = io.Discard
	}
	fmt.Fprintf(out, "==> Connecting to %s@%s:%d...\n", target.User, target.Host, target.Port)
	client, err := sshutil.Connect(sshutil.Config{
		Host:        target.Host,
		Port:        target.Port,
		User:        target.User,
		SSHKey:      target.SSHKey,
		SSHPassword: target.SSHPassword,
		Prompt:      opts.Prompt,
	})
	if err != nil {
		return nil, err
	}
	defer client.Close()

	res := &ServiceCheckResult{
		Target:     target.Name,
		AllHealthy: true,
	}

	for _, svc := range services {
		binPath := serviceBinaryPath(target, svc)
		cmd := buildServiceCheckCommand(client.User(), svc.Unit, binPath, target.RemoteEnvPath, svc.ShouldUpload())
		raw, err := client.Run(cmd)
		if err != nil {
			return nil, fmt.Errorf("check service %s (%s): %w", svc.Name, svc.Unit, err)
		}
		st := evaluateServiceCheck(svc.Name, svc.Unit, binPath, target.RemoteEnvPath != "", parseSystemdShow(raw))
		if !st.Healthy {
			res.AllHealthy = false
		}
		res.Services = append(res.Services, st)
	}

	return res, nil
}

func serviceBinaryPath(target *config.Target, svc *config.Service) string {
	if svc.ShouldUpload() && strings.TrimSpace(svc.LocalArtifact) != "" {
		return path.Join(target.RemoteBinDir, filepath.Base(svc.LocalArtifact))
	}
	bin, _ := nextToken(strings.TrimSpace(svc.ExecStart))
	return bin
}

func buildServiceCheckCommand(user, unit, binPath, envPath string, checkOrphans bool) string {
	orphanFlag := "0"
	if checkOrphans {
		orphanFlag = "1"
	}
	script := fmt.Sprintf(`UNIT=%s
BIN=%s
ENV_PATH=%s
CHECK_ORPHANS=%s
systemctl show --property=LoadState,ActiveState,SubState,MainPID,NRestarts,ActiveEnterTimestamp "$UNIT" 2>/dev/null || true
if [ -f "/etc/systemd/system/${UNIT}.service" ] || [ -f "/lib/systemd/system/${UNIT}.service" ]; then
  echo "UnitFileFound=true"
else
  echo "UnitFileFound=false"
fi
if [ -z "$ENV_PATH" ] || [ -f "$ENV_PATH" ]; then
  echo "EnvFileFound=true"
else
  echo "EnvFileFound=false"
fi
if [ -n "$BIN" ] && [ -x "$BIN" ]; then
  echo "BinaryFound=true"
else
  echo "BinaryFound=false"
fi
MAIN_PID="$(systemctl show --property=MainPID --value "$UNIT" 2>/dev/null || echo 0)"
if [ -n "$MAIN_PID" ] && [ "$MAIN_PID" != "0" ]; then
  echo "MainExe=$(readlink "/proc/$MAIN_PID/exe" 2>/dev/null || true)"
fi
if [ "$CHECK_ORPHANS" = "1" ] && [ -n "$BIN" ]; then
  ORPHANS=""
  for p in /proc/[0-9]*; do
    pid="${p#/proc/}"
    if [ "$pid" = "$MAIN_PID" ]; then
      continue
    fi
    exe="$(readlink "$p/exe" 2>/dev/null || true)"
    if [ "$exe" = "$BIN" ] || [ "$exe" = "$BIN (deleted)" ]; then
      if [ -n "$MAIN_PID" ] && [ "$MAIN_PID" != "0" ] && grep -q "/${UNIT}\.service" "$p/cgroup" 2>/dev/null; then
        continue
      fi
      if [ -n "$ORPHANS" ]; then
        ORPHANS="${ORPHANS},${pid}"
      else
        ORPHANS="$pid"
      fi
    fi
  done
  echo "OrphanPIDs=$ORPHANS"
fi`,
		sshutil.ShellQuote(unit),
		sshutil.ShellQuote(binPath),
		sshutil.ShellQuote(envPath),
		orphanFlag,
	)

	if strings.TrimSpace(user) == "" || user == "root" {
		return "sh -c " + sshutil.ShellQuote(script)
	}
	return "sudo sh -c " + sshutil.ShellQuote(script)
}

func evaluateServiceCheck(name, unit, binPath string, requireEnv bool, props map[string]string) ServiceCheckStatus {
	restarts, _ := strconv.Atoi(props["NRestarts"])
	mainPID := props["MainPID"]
	if mainPID == "" {
		mainPID = "0"
	}
	active := props["ActiveState"]
	if active == "" {
		active = "unknown"
	}
	sub := props["SubState"]
	if sub == "" {
		sub = "unknown"
	}

	st := ServiceCheckStatus{
		Name:          name,
		Unit:          unit,
		UnitFileFound: props["UnitFileFound"] == "true" || props["LoadState"] == "loaded",
		EnvFileFound:  !requireEnv || props["EnvFileFound"] == "true",
		BinaryPath:    binPath,
		BinaryFound:   props["BinaryFound"] == "true",
		ActiveState:   active,
		SubState:      sub,
		MainPID:       mainPID,
		NRestarts:     restarts,
		StartedAt:     props["ActiveEnterTimestamp"],
		StaleBinary:   strings.HasSuffix(props["MainExe"], " (deleted)"),
	}

	if rawOrphans := strings.TrimSpace(props["OrphanPIDs"]); rawOrphans != "" {
		for _, pid := range strings.Split(rawOrphans, ",") {
			pid = strings.TrimSpace(pid)
			if pid != "" {
				st.OrphanPIDs = append(st.OrphanPIDs, pid)
			}
		}
	}

	if !st.UnitFileFound {
		st.Issues = append(st.Issues, "unit=missing")
	}
	if binPath != "" && !st.BinaryFound {
		st.Issues = append(st.Issues, "binary=missing")
	}
	if !st.EnvFileFound {
		st.Issues = append(st.Issues, "env=missing")
	}
	if st.ActiveState != "active" || st.SubState != "running" {
		st.Issues = append(st.Issues, fmt.Sprintf("state=%s/%s", st.ActiveState, st.SubState))
	}
	if st.StaleBinary {
		st.Issues = append(st.Issues, "binary=stale(deleted)")
	}
	if len(st.OrphanPIDs) > 0 {
		st.Issues = append(st.Issues, "orphans="+strings.Join(st.OrphanPIDs, ","))
	}

	st.Healthy = len(st.Issues) == 0
	return st
}

func printServiceCheckResult(out io.Writer, target *config.Target, res *ServiceCheckResult) {
	fmt.Fprintf(out, "==> Checking services for target %s (%s)...\n", target.Name, target.Host)
	for _, s := range res.Services {
		label := fmt.Sprintf("%s (%s)", s.Name, s.Unit)
		detail := "ok"
		if len(s.Issues) > 0 {
			detail = strings.Join(s.Issues, ", ")
		}
		since := ""
		if s.Healthy && s.StartedAt != "" {
			since = " since=" + s.StartedAt
		}
		fmt.Fprintf(out, "  -> %-24s healthy=%-5v state=%s/%s pid=%s restarts=%d [%s]%s\n",
			label, s.Healthy, s.ActiveState, s.SubState, s.MainPID, s.NRestarts, detail, since)
	}
}

func selectServices(target *config.Target, serviceName string) ([]*config.Service, error) {
	if strings.TrimSpace(serviceName) == "" {
		names := target.ServiceNames()
		res := make([]*config.Service, 0, len(names))
		for _, n := range names {
			res = append(res, target.Services[n])
		}
		return res, nil
	}

	if svc, ok := target.Services[serviceName]; ok {
		return []*config.Service{svc}, nil
	}
	for _, svc := range target.Services {
		if svc.Unit == serviceName {
			return []*config.Service{svc}, nil
		}
	}
	return nil, fmt.Errorf("service %q not found in target %q (available: %s)", serviceName, target.Name, strings.Join(target.ServiceNames(), ", "))
}
