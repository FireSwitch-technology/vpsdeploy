package deploy

import (
	"fmt"
	"io"
	"os"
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

// ControlService runs status, logs, restart, or stop against one or all services in targetName.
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
	case "status", "logs", "restart", "stop":
	default:
		return fmt.Errorf("unknown service action %q (expected status, logs, restart, or stop)", action)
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
