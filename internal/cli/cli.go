package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/FireSwitch-technology/vpsdeploy/config"
	"github.com/FireSwitch-technology/vpsdeploy/deploy"
	"github.com/FireSwitch-technology/vpsdeploy/infra"
	"github.com/FireSwitch-technology/vpsdeploy/migrate"
	"github.com/FireSwitch-technology/vpsdeploy/sshutil"
	"github.com/FireSwitch-technology/vpsdeploy/templates"
)

// Version is printed by `vpsdeploy version` and may be overridden via ldflags.
var Version = "0.1.5"

func resolvedVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := info.Main.Version; v != "" && v != "(devel)" {
			return v
		}
	}
	return Version
}

// Run executes the vpsdeploy CLI with the given arguments and output writers.
func Run(args []string, out, errOut io.Writer) error {
	if len(args) == 0 {
		printUsage(out)
		return nil
	}

	subcmd := args[0]
	rest := args[1:]

	switch subcmd {
	case "help", "-h", "--help":
		printUsage(out)
		return nil
	case "version", "-v", "--version":
		fmt.Fprintf(out, "vpsdeploy %s\n", resolvedVersion())
		return nil
	case "init":
		return runInit(rest, out)
	case "deploy":
		return runDeploy(rest, out, errOut)
	case "infra":
		return runInfra(rest, out)
	case "migrate":
		return runMigrate(rest, out, errOut)
	case "service":
		return runService(rest, out, errOut)
	default:
		printUsage(errOut)
		return fmt.Errorf("unknown command %q", subcmd)
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, `vpsdeploy - Universal native Linux VPS deployment & infrastructure CLI

Usage:
  vpsdeploy <command> [arguments]

Commands:
  init                                        Generate starter .deploy.yml and .env.production.example
  deploy <target> [--build] [--config path]   Build, bootstrap infra, migrate, and deploy systemd services
  infra <target> [--check] [--config path]    Check or bootstrap VPS infrastructure (Postgres, Redis, etc.)
  migrate <up|down|status|force> [version] [flags]
                                              Run SQL migrations locally or remotely (--target, --dir, --env, --steps)
  service <check|status|logs|restart|stop> <target> [service] [--lines 100] [--config path]
                                              Check health, inspect, or control deployed systemd services
  version                                     Print CLI version`)
}

func runInit(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	force := fs.Bool("force", false, "overwrite existing starter files")
	if _, err := parseInterleaved(fs, args); err != nil {
		return err
	}

	files := []struct {
		name    string
		content string
	}{
		{name: config.DefaultConfigFilename, content: templates.StarterDeployConfig},
		{name: ".env.production.example", content: templates.StarterEnvExample},
	}

	for _, f := range files {
		if !*force {
			if _, err := os.Stat(f.name); err == nil {
				return fmt.Errorf("%s already exists (pass --force to overwrite)", f.name)
			}
		}
		if err := os.WriteFile(f.name, []byte(f.content), 0644); err != nil {
			return fmt.Errorf("write %s: %w", f.name, err)
		}
		fmt.Fprintf(out, "Created %s\n", f.name)
	}
	return nil
}

func runDeploy(args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("deploy", flag.ContinueOnError)
	build := fs.Bool("build", false, "run local service build commands before deploying")
	cfgPath := fs.String("config", config.DefaultConfigFilename, "path to .deploy.yml")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 {
		return errors.New("usage: vpsdeploy deploy <target> [--build] [--config .deploy.yml]")
	}
	targetName := pos[0]

	cfg, resolvedPath, err := loadConfig(*cfgPath)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "==> Using config %s (target: %s)\n", resolvedPath, targetName)

	return deploy.Run(context.Background(), cfg, targetName, deploy.Options{
		Build:  *build,
		Out:    out,
		ErrOut: errOut,
	})
}

func runInfra(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("infra", flag.ContinueOnError)
	checkOnly := fs.Bool("check", false, "only check infrastructure status without installing or modifying")
	cfgPath := fs.String("config", config.DefaultConfigFilename, "path to .deploy.yml")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 {
		return errors.New("usage: vpsdeploy infra <target> [--check] [--config .deploy.yml]")
	}
	targetName := pos[0]

	cfg, _, err := loadConfig(*cfgPath)
	if err != nil {
		return err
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
	})
	if err != nil {
		return err
	}
	defer client.Close()

	fmt.Fprintf(out, "==> Checking infrastructure for target %s (distro: %s)...\n", target.Name, target.Infra.Distro)
	res, err := infra.Check(client, target.Infra)
	if err != nil {
		return err
	}
	printInfraStatus(out, res)

	if *checkOnly {
		if !res.AllHealthy {
			return errors.New("one or more infrastructure components are missing or unhealthy")
		}
		return nil
	}

	if res.AllHealthy {
		fmt.Fprintln(out, "==> All requested infrastructure is healthy.")
		return nil
	}

	fmt.Fprintln(out, "==> Bootstrapping missing or unhealthy infrastructure...")
	if err := infra.Bootstrap(client, target.Infra, out); err != nil {
		return err
	}
	fmt.Fprintln(out, "==> Infrastructure bootstrap completed.")
	return nil
}

func printInfraStatus(out io.Writer, res *infra.CheckResult) {
	printComp := func(c infra.ComponentStatus) {
		if !c.Enabled {
			return
		}
		info := ""
		if c.Version != "" {
			info = " (" + c.Version + ")"
		}
		if c.Details != "" {
			info += " [" + c.Details + "]"
		}
		fmt.Fprintf(out, "  -> %-10s installed=%v running=%v%s\n", c.Name, c.Installed, c.Running, info)
	}
	printComp(res.Postgres)
	printComp(res.Redis)
	printComp(res.Nginx)
	printComp(res.Caddy)
	for _, p := range res.Packages {
		printComp(p)
	}
}

func runMigrate(args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	dir := fs.String("dir", "./migrations", "path to SQL migrations directory")
	envFile := fs.String("env", ".env", "path to .env file")
	dbURL := fs.String("database-url", "", "explicit Postgres connection URL (overrides --env)")
	steps := fs.Int("steps", 0, "number of migrations to apply or roll back")
	targetName := fs.String("target", "", "run migration remotely on a .deploy.yml target over SSH")
	cfgPath := fs.String("config", config.DefaultConfigFilename, "path to .deploy.yml (used with --target)")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 {
		return errors.New("usage: vpsdeploy migrate <up|down|status|force> [version] [--target <env>] [--dir ./migrations] [--env .env]")
	}
	dirAction := migrate.Direction(strings.ToLower(pos[0]))

	var forceVer *int
	if dirAction == migrate.Force {
		if len(pos) < 2 {
			return errors.New("usage: vpsdeploy migrate force <version> [--target <env>] [--env .env] (use -1 to reset)")
		}
		v, err := strconv.Atoi(pos[1])
		if err != nil {
			return fmt.Errorf("invalid force version %q: must be an integer (e.g. 1, 0, or -1)", pos[1])
		}
		forceVer = &v
	}

	if strings.TrimSpace(*targetName) != "" {
		cfg, _, err := loadConfig(*cfgPath)
		if err != nil {
			return err
		}
		return deploy.RunRemoteMigrate(context.Background(), cfg, *targetName, deploy.RemoteMigrateOptions{
			Direction:    string(dirAction),
			Steps:        *steps,
			ForceVersion: forceVer,
			Out:          out,
			ErrOut:       errOut,
		})
	}

	resolvedEnv := *envFile
	if resolvedEnv == ".env" {
		if _, statErr := os.Stat(resolvedEnv); statErr != nil {
			resolvedEnv = ""
		}
	}

	return migrate.Run(migrate.Options{
		Direction:    dirAction,
		Dir:          *dir,
		EnvFile:      resolvedEnv,
		DatabaseURL:  *dbURL,
		Steps:        *steps,
		ForceVersion: forceVer,
		Out:          out,
	})
}

func runService(args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("service", flag.ContinueOnError)
	lines := fs.Int("lines", 100, "number of log lines to display for logs")
	cfgPath := fs.String("config", config.DefaultConfigFilename, "path to .deploy.yml")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 2 {
		return errors.New("usage: vpsdeploy service <check|status|logs|restart|stop> <target> [service-name] [--lines 100]")
	}
	action := pos[0]
	targetName := pos[1]
	serviceName := ""
	if len(pos) >= 3 {
		serviceName = pos[2]
	}

	cfg, _, err := loadConfig(*cfgPath)
	if err != nil {
		return err
	}

	return deploy.ControlService(cfg, targetName, action, serviceName, deploy.ServiceOptions{
		Lines:  *lines,
		Out:    out,
		ErrOut: errOut,
	})
}

func loadConfig(explicitPath string) (*config.Config, string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, "", err
	}
	path, err := config.FindConfigFile(cwd, explicitPath)
	if err != nil {
		return nil, "", err
	}
	absPath, err := filepath.Abs(path)
	if err == nil {
		path = absPath
	}
	cfg, err := config.Load(path)
	if err != nil {
		return nil, "", err
	}
	return cfg, path, nil
}

type boolFlag interface {
	IsBoolFlag() bool
}

// parseInterleaved allows flags to appear before or after positional arguments.
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var flagArgs []string
	var posArgs []string

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			posArgs = append(posArgs, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" || isNegativeNumber(arg) {
			posArgs = append(posArgs, arg)
			continue
		}

		flagArgs = append(flagArgs, arg)
		name := strings.TrimLeft(arg, "-")
		if eq := strings.IndexByte(name, '='); eq >= 0 {
			continue
		}
		if f := fs.Lookup(name); f != nil {
			if bf, ok := f.Value.(boolFlag); ok && bf.IsBoolFlag() {
				continue
			}
			if i+1 < len(args) {
				i++
				flagArgs = append(flagArgs, args[i])
			}
		}
	}

	if err := fs.Parse(flagArgs); err != nil {
		return nil, err
	}
	posArgs = append(posArgs, fs.Args()...)
	return posArgs, nil
}

func isNegativeNumber(s string) bool {
	if len(s) < 2 || s[0] != '-' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
