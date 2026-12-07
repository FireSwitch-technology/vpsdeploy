package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/FireSwitch-technology/vpsdeploy/config"
	"github.com/FireSwitch-technology/vpsdeploy/sshutil"
)

// RemoteMigrateOptions configures running a migration subcommand on a remote VPS target over SSH.
type RemoteMigrateOptions struct {
	Direction    string // "up" | "down" | "status" | "force"
	Steps        int
	ForceVersion *int
	Out          io.Writer
	ErrOut       io.Writer
	Prompt       sshutil.PromptFunc
}

// RunRemoteMigrate executes a built-in SQL migration command (up, down, status, or force)
// on the remote VPS configured for targetName.
func RunRemoteMigrate(ctx context.Context, cfg *config.Config, targetName string, opts RemoteMigrateOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}
	errOut := opts.ErrOut
	if errOut == nil {
		errOut = os.Stderr
	}

	dirAction := strings.ToLower(strings.TrimSpace(opts.Direction))
	switch dirAction {
	case "up", "down", "status":
	case "force":
		if opts.ForceVersion == nil {
			return errors.New("migrate force: version is required (use -1 to reset or >= 0 to set version)")
		}
		if *opts.ForceVersion < -1 {
			return fmt.Errorf("migrate force: invalid version %d (must be >= -1)", *opts.ForceVersion)
		}
	default:
		return fmt.Errorf("unknown migration direction %q (expected up, down, status, or force)", opts.Direction)
	}

	target, err := cfg.Target(targetName)
	if err != nil {
		return err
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
		return err
	}
	defer client.Close()

	binPath, cleanup, err := resolveLinuxVPSDeployBinary(ctx, target)
	if err != nil {
		return fmt.Errorf("prepare vpsdeploy binary for remote migration: %w", err)
	}
	if cleanup {
		defer os.Remove(binPath)
	}

	remoteBin := path.Join(target.RemoteBinDir, "vpsdeploy")
	fmt.Fprintf(out, "==> Uploading vpsdeploy helper to %s...\n", remoteBin)
	if err := client.UploadFile(ctx, binPath, remoteBin, 0755); err != nil {
		return fmt.Errorf("upload vpsdeploy binary: %w", err)
	}

	remoteMigDir := path.Join(target.WorkingDir, "migrations")
	if dirAction != "force" && target.Migrations.Mode == "sql" && strings.TrimSpace(target.Migrations.Dir) != "" {
		if info, statErr := os.Stat(target.Migrations.Dir); statErr == nil && info.IsDir() {
			fmt.Fprintf(out, "==> Uploading SQL migrations %s -> %s...\n", target.Migrations.Dir, remoteMigDir)
			if err := client.UploadDir(ctx, target.Migrations.Dir, remoteMigDir); err != nil {
				return fmt.Errorf("upload migrations directory: %w", err)
			}
		}
	}

	remoteCmd := buildRemoteMigrateCommand(client.User(), target, remoteBin, remoteMigDir, dirAction, opts)
	fmt.Fprintf(out, "==> Running remote migrate %s on %s...\n", dirAction, target.Name)
	if err := client.RunStreaming(remoteCmd, out, errOut); err != nil {
		return fmt.Errorf("remote migrate %s: %w", dirAction, err)
	}
	return nil
}

func buildRemoteMigrateCommand(user string, target *config.Target, remoteBin, remoteMigDir, dirAction string, opts RemoteMigrateOptions) string {
	parts := []string{
		sshutil.ShellQuote(remoteBin),
		"migrate",
		dirAction,
	}
	if dirAction == "force" && opts.ForceVersion != nil {
		parts = append(parts, strconv.Itoa(*opts.ForceVersion))
	}
	if dirAction != "force" {
		parts = append(parts, "--dir", sshutil.ShellQuote(remoteMigDir))
	}
	if strings.TrimSpace(target.RemoteEnvPath) != "" {
		parts = append(parts, "--env", sshutil.ShellQuote(target.RemoteEnvPath))
	}
	if opts.Steps > 0 && (dirAction == "up" || dirAction == "down") {
		parts = append(parts, "--steps", strconv.Itoa(opts.Steps))
	}

	inner := strings.Join(parts, " ")
	return fmt.Sprintf(
		"cd %s && %s",
		sshutil.ShellQuote(target.WorkingDir),
		sshutil.SudoWrap(user, inner),
	)
}
