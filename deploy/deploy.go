package deploy

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/FireSwitch-technology/vpsdeploy/config"
	"github.com/FireSwitch-technology/vpsdeploy/infra"
	"github.com/FireSwitch-technology/vpsdeploy/sshutil"
	"github.com/FireSwitch-technology/vpsdeploy/templates"
)

// Options controls a deployment execution.
type Options struct {
	Build  bool
	Out    io.Writer
	ErrOut io.Writer
	Prompt sshutil.PromptFunc
}

// Run executes the full deployment lifecycle for targetName.
func Run(ctx context.Context, cfg *config.Config, targetName string, opts Options) error {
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

	target, err := cfg.Target(targetName)
	if err != nil {
		return err
	}

	// 1. Local concurrent builds (if --build)
	if opts.Build {
		if err := buildServices(ctx, target, out); err != nil {
			return err
		}
	}

	// 2. Connect via SSH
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

	// 3. Remote directory setup
	fmt.Fprintf(out, "==> Preparing remote directories on %s...\n", target.Host)
	envDir := path.Dir(target.RemoteEnvPath)
	mkdirCmd := sshutil.SudoWrap(client.User(), fmt.Sprintf(
		"mkdir -p %s %s %s",
		sshutil.ShellQuote(target.WorkingDir),
		sshutil.ShellQuote(target.RemoteBinDir),
		sshutil.ShellQuote(envDir),
	))
	if _, err := client.Run(mkdirCmd); err != nil {
		return fmt.Errorf("create remote directories: %w", err)
	}

	// 4. Upload local env_file -> remote_env_path (0600)
	if strings.TrimSpace(target.EnvFile) != "" {
		fmt.Fprintf(out, "==> Uploading environment file %s -> %s...\n", target.EnvFile, target.RemoteEnvPath)
		if err := client.UploadFile(ctx, target.EnvFile, target.RemoteEnvPath, 0600); err != nil {
			return fmt.Errorf("upload env_file: %w", err)
		}
	}

	// 5. Auto-infra check & bootstrap
	if hasAnyInfra(target.Infra) {
		fmt.Fprintln(out, "==> Checking remote infrastructure...")
		res, err := infra.Check(client, target.Infra)
		if err != nil {
			return fmt.Errorf("infra check: %w", err)
		}
		if !res.AllHealthy {
			fmt.Fprintln(out, "  -> Infrastructure missing or unhealthy; running bootstrap...")
			if err := infra.Bootstrap(client, target.Infra, out); err != nil {
				return fmt.Errorf("infra bootstrap: %w", err)
			}
		} else {
			fmt.Fprintln(out, "  -> Infrastructure is healthy.")
		}
	}

	// 6. Isolated stop of services belonging only to this target (plus surgical orphan cleanup)
	fmt.Fprintf(out, "==> Stopping existing %s services...\n", target.Name)
	for _, name := range target.ServiceNames() {
		svc := target.Services[name]
		fmt.Fprintf(out, "  -> stopping %s\n", svc.Unit)
		stopCmd := sshutil.SudoWrap(client.User(), fmt.Sprintf("systemctl stop %s || true", sshutil.ShellQuote(svc.Unit)))
		if _, err := client.Run(stopCmd); err != nil {
			return fmt.Errorf("stop unit %s: %w", svc.Unit, err)
		}

		// For uploaded service binaries, terminate any orphaned process still holding
		// this exact binary path (including " (deleted)" from an earlier overwrite).
		if svc.ShouldUpload() {
			remoteBinPath := path.Join(target.RemoteBinDir, filepath.Base(svc.LocalArtifact))
			cleanupCmd := buildOrphanCleanupCommand(client.User(), remoteBinPath)
			cleanupOut, err := client.Run(cleanupCmd)
			if err != nil {
				return fmt.Errorf("clean orphaned processes for %s (%s): %w", svc.Unit, remoteBinPath, err)
			}
			if pids := parseOrphanCleanupOutput(cleanupOut); pids != "" {
				fmt.Fprintf(out, "  -> terminated orphaned process(es) for %s: %s\n", remoteBinPath, pids)
			}
		}
	}

	// 7. Concurrent artifact upload (plus vpsdeploy binary if migrations.mode == "sql")
	if err := uploadArtifacts(ctx, client, target, out); err != nil {
		return err
	}

	// 8. Database migrations
	if err := runRemoteMigrations(ctx, client, target, out, errOut); err != nil {
		return err
	}

	// 9. Systemd unit generation, daemon-reload, enable & start
	fmt.Fprintf(out, "==> Installing systemd units and starting %s services...\n", target.Name)
	for _, name := range target.ServiceNames() {
		svc := target.Services[name]
		unitData := templates.UnitFromTargetService(cfg.Project, target, svc)
		unitContent, err := templates.RenderSystemdUnit(unitData)
		if err != nil {
			return fmt.Errorf("render unit %s: %w", svc.Unit, err)
		}
		remoteUnitPath := fmt.Sprintf("/etc/systemd/system/%s.service", svc.Unit)
		fmt.Fprintf(out, "  -> installing %s\n", remoteUnitPath)
		if err := client.UploadBytes(ctx, []byte(unitContent), remoteUnitPath, 0644); err != nil {
			return fmt.Errorf("upload unit %s: %w", remoteUnitPath, err)
		}
	}

	if _, err := client.Run(sshutil.SudoWrap(client.User(), "systemctl daemon-reload")); err != nil {
		return fmt.Errorf("systemctl daemon-reload: %w", err)
	}

	for _, name := range target.ServiceNames() {
		svc := target.Services[name]
		fmt.Fprintf(out, "  -> enabling and starting %s\n", svc.Unit)
		startCmd := sshutil.SudoWrap(client.User(), fmt.Sprintf(
			"systemctl reset-failed %s 2>/dev/null || true; systemctl enable %s && systemctl start %s",
			sshutil.ShellQuote(svc.Unit),
			sshutil.ShellQuote(svc.Unit),
			sshutil.ShellQuote(svc.Unit),
		))
		if _, err := client.Run(startCmd); err != nil {
			dumpUnitDiagnostics(client, svc.Unit, errOut)
			return fmt.Errorf("start unit %s: %w", svc.Unit, err)
		}
	}

	// 10. Post-start verification to catch immediate startup failures (e.g. port in use, bad env)
	if err := verifyServicesRunning(ctx, client, target, out, errOut); err != nil {
		return err
	}

	fmt.Fprintf(out, "==> Deployment to %s completed successfully!\n", target.Name)
	return nil
}

func buildOrphanCleanupCommand(user, remoteBinPath string) string {
	script := fmt.Sprintf(`TARGET=%s
PIDS=""
for p in /proc/[0-9]*; do
  pid="${p#/proc/}"
  exe="$(readlink "$p/exe" 2>/dev/null || true)"
  if [ "$exe" = "$TARGET" ] || [ "$exe" = "$TARGET (deleted)" ]; then
    PIDS="$PIDS $pid"
  fi
done
if [ -n "$PIDS" ]; then
  echo "orphans:$PIDS"
  kill -TERM $PIDS 2>/dev/null || true
  i=0
  ALIVE=""
  while [ $i -lt 5 ]; do
    ALIVE=""
    for pid in $PIDS; do
      if kill -0 "$pid" 2>/dev/null; then
        ALIVE="$ALIVE $pid"
      fi
    done
    if [ -z "$ALIVE" ]; then
      break
    fi
    sleep 1
    i=$((i + 1))
  done
  if [ -n "$ALIVE" ]; then
    kill -KILL $ALIVE 2>/dev/null || true
    sleep 1
  fi
fi`, sshutil.ShellQuote(remoteBinPath))
	if strings.TrimSpace(user) == "" || user == "root" {
		return "sh -c " + sshutil.ShellQuote(script)
	}
	return "sudo sh -c " + sshutil.ShellQuote(script)
}

func parseOrphanCleanupOutput(out string) string {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "orphans:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "orphans:"))
		}
	}
	return ""
}

func verifyServicesRunning(ctx context.Context, client *sshutil.Client, target *config.Target, out, errOut io.Writer) error {
	fmt.Fprintf(out, "==> Verifying %s services are running...\n", target.Name)
	select {
	case <-time.After(2 * time.Second):
	case <-ctx.Done():
		return ctx.Err()
	}

	for _, name := range target.ServiceNames() {
		svc := target.Services[name]
		showCmd := sshutil.SudoWrap(client.User(), fmt.Sprintf(
			"systemctl show --property=ActiveState,SubState,MainPID,NRestarts %s",
			sshutil.ShellQuote(svc.Unit),
		))
		raw, err := client.Run(showCmd)
		if err != nil {
			dumpUnitDiagnostics(client, svc.Unit, errOut)
			return fmt.Errorf("verify unit %s: %w", svc.Unit, err)
		}

		props := parseSystemdShow(raw)
		if err := validateServiceHealth(svc.Name, svc.Unit, props); err != nil {
			dumpUnitDiagnostics(client, svc.Unit, errOut)
			return err
		}

		pid := props["MainPID"]
		if svc.ShouldUpload() && pid != "" && pid != "0" {
			exeOut, exeErr := client.Run(sshutil.SudoWrap(client.User(), fmt.Sprintf("readlink /proc/%s/exe 2>/dev/null || true", sshutil.ShellQuote(pid))))
			if exeErr == nil && strings.HasSuffix(strings.TrimSpace(exeOut), " (deleted)") {
				dumpUnitDiagnostics(client, svc.Unit, errOut)
				return fmt.Errorf("service %s (%s) pid %s is still executing a deleted binary (%s)", svc.Name, svc.Unit, pid, strings.TrimSpace(exeOut))
			}
		}

		fmt.Fprintf(out, "  -> %s (%s) is active (running, pid=%s)\n", svc.Name, svc.Unit, pid)
	}
	return nil
}

func parseSystemdShow(raw string) map[string]string {
	props := make(map[string]string)
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		props[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return props
}

func validateServiceHealth(name, unit string, props map[string]string) error {
	active := props["ActiveState"]
	sub := props["SubState"]
	restartsStr := props["NRestarts"]
	restarts, _ := strconv.Atoi(restartsStr)

	if active != "active" || sub != "running" {
		return fmt.Errorf("service %s (%s) is not running after start (ActiveState=%s, SubState=%s, NRestarts=%s)", name, unit, active, sub, restartsStr)
	}
	if restarts > 0 {
		return fmt.Errorf("service %s (%s) restarted during startup (NRestarts=%d); check logs for startup errors or port conflicts", name, unit, restarts)
	}
	return nil
}

func dumpUnitDiagnostics(client *sshutil.Client, unit string, errOut io.Writer) {
	fmt.Fprintf(errOut, "\n==> Diagnostics for %s:\n", unit)
	statusCmd := sshutil.SudoWrap(client.User(), fmt.Sprintf("systemctl status %s --no-pager || true", sshutil.ShellQuote(unit)))
	_ = client.RunStreaming(statusCmd, errOut, errOut)
	logsCmd := sshutil.SudoWrap(client.User(), fmt.Sprintf("journalctl -u %s -n 30 --no-pager || true", sshutil.ShellQuote(unit)))
	_ = client.RunStreaming(logsCmd, errOut, errOut)
}

func buildServices(ctx context.Context, target *config.Target, out io.Writer) error {
	var toBuild []*config.Service
	for _, name := range target.ServiceNames() {
		svc := target.Services[name]
		if svc.EffectiveBuildCmd() != "" {
			toBuild = append(toBuild, svc)
		}
	}
	if len(toBuild) == 0 {
		return nil
	}

	fmt.Fprintf(out, "==> Building %d service(s) locally...\n", len(toBuild))
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)

	for _, svc := range toBuild {
		svc := svc
		wg.Add(1)
		go func() {
			defer wg.Done()
			cmdStr := svc.EffectiveBuildCmd()
			mu.Lock()
			fmt.Fprintf(out, "  -> [%s] %s\n", svc.Name, cmdStr)
			mu.Unlock()

			if svc.LocalArtifact != "" {
				if err := os.MkdirAll(filepath.Dir(svc.LocalArtifact), 0755); err != nil {
					mu.Lock()
					errs = append(errs, fmt.Errorf("service %s mkdir: %w", svc.Name, err))
					mu.Unlock()
					return
				}
			}

			if err := runLocalBuildCommand(ctx, cmdStr); err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("build service %s: %w", svc.Name, err))
				mu.Unlock()
			}
		}()
	}

	wg.Wait()
	if len(errs) > 0 {
		return errs[0]
	}
	return nil
}

// runLocalBuildCommand parses POSIX-style leading KEY=VALUE env assignments and executes
// the remaining command across both Unix and Windows hosts.
func runLocalBuildCommand(ctx context.Context, command string) error {
	envOverrides, rest := splitLeadingEnvVars(command)

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd", "/C", rest)
	} else {
		cmd = exec.CommandContext(ctx, "sh", "-c", rest)
	}

	cmd.Env = append(os.Environ(), envOverrides...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

func splitLeadingEnvVars(command string) (env []string, rest string) {
	s := strings.TrimSpace(command)
	for s != "" {
		token, rem := nextToken(s)
		eqIdx := strings.IndexByte(token, '=')
		if eqIdx <= 0 || !isValidEnvName(token[:eqIdx]) {
			return env, s
		}
		env = append(env, token)
		s = strings.TrimSpace(rem)
	}
	return env, s
}

func nextToken(s string) (string, string) {
	var b strings.Builder
	var quote rune
	i := 0
	for i < len(s) {
		r := rune(s[i])
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				b.WriteRune(r)
			}
			i++
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			i++
			continue
		}
		if unicode.IsSpace(r) {
			return b.String(), s[i:]
		}
		b.WriteRune(r)
		i++
	}
	return b.String(), ""
}

func isValidEnvName(name string) bool {
	for i, r := range name {
		if i == 0 && !(unicode.IsLetter(r) || r == '_') {
			return false
		}
		if !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_') {
			return false
		}
	}
	return len(name) > 0
}

func uploadArtifacts(ctx context.Context, client *sshutil.Client, target *config.Target, out io.Writer) error {
	type uploadTask struct {
		label      string
		localPath  string
		remotePath string
		cleanup    bool
	}

	var tasks []uploadTask
	for _, name := range target.ServiceNames() {
		svc := target.Services[name]
		if !svc.ShouldUpload() {
			continue
		}
		remotePath := path.Join(target.RemoteBinDir, filepath.Base(svc.LocalArtifact))
		tasks = append(tasks, uploadTask{
			label:      svc.Name,
			localPath:  svc.LocalArtifact,
			remotePath: remotePath,
		})
	}

	if target.Migrations.Mode == "sql" {
		binPath, cleanup, err := resolveLinuxVPSDeployBinary(ctx, target)
		if err != nil {
			return fmt.Errorf("prepare vpsdeploy binary for remote sql migrations: %w", err)
		}
		tasks = append(tasks, uploadTask{
			label:      "vpsdeploy",
			localPath:  binPath,
			remotePath: path.Join(target.RemoteBinDir, "vpsdeploy"),
			cleanup:    cleanup,
		})
	}

	if len(tasks) == 0 {
		return nil
	}

	fmt.Fprintf(out, "==> Uploading %d artifact(s) to %s...\n", len(tasks), target.RemoteBinDir)
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)

	for _, t := range tasks {
		t := t
		wg.Add(1)
		go func() {
			defer wg.Done()
			if t.cleanup {
				defer os.Remove(t.localPath)
			}
			mu.Lock()
			fmt.Fprintf(out, "  -> [%s] %s -> %s\n", t.label, t.localPath, t.remotePath)
			mu.Unlock()

			if err := client.UploadFile(ctx, t.localPath, t.remotePath, 0755); err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("upload %s: %w", t.label, err))
				mu.Unlock()
			}
		}()
	}

	wg.Wait()
	if len(errs) > 0 {
		return errs[0]
	}
	return nil
}

const vpsdeployModulePath = "github.com/FireSwitch-technology/vpsdeploy"

func resolveLinuxVPSDeployBinary(ctx context.Context, target *config.Target) (string, bool, error) {
	if target.VPSDeployBinary != "" {
		if _, err := os.Stat(target.VPSDeployBinary); err != nil {
			return "", false, fmt.Errorf("vpsdeploy_binary %q: %w", target.VPSDeployBinary, err)
		}
		return target.VPSDeployBinary, false, nil
	}

	if runtime.GOOS == "linux" {
		if exe, err := os.Executable(); err == nil {
			return exe, false, nil
		}
	}

	if exe, err := os.Executable(); err == nil {
		sibling := filepath.Join(filepath.Dir(exe), "vpsdeploy-linux-amd64")
		if _, sErr := os.Stat(sibling); sErr == nil {
			return sibling, false, nil
		}
	}

	// Cross-compile a Linux amd64 vpsdeploy binary when deploying from Windows/macOS.
	tmpFile, err := os.CreateTemp("", "vpsdeploy-linux-*")
	if err != nil {
		return "", false, err
	}
	tmpPath := tmpFile.Name()
	tmpFile.Close()

	srcDir, modVer := findVPSDeploySourceDir(ctx)
	if srcDir != "" {
		cmd := exec.CommandContext(ctx, "go", "build", "-mod=readonly", "-o", tmpPath, "./cmd/vpsdeploy")
		cmd.Dir = srcDir
		cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err == nil {
			return tmpPath, true, nil
		} else {
			os.Remove(tmpPath)
			return "", false, fmt.Errorf("cross-compile vpsdeploy for linux/amd64 from %s (%w): %s", srcDir, err, strings.TrimSpace(string(out)))
		}
	}

	// Fallback: install versioned module into a temporary GOPATH (preserving GOMODCACHE)
	// so cross-compilation works from any project directory without editing its go.mod.
	tmpGoPath, err := os.MkdirTemp("", "vpsdeploy-gopath-*")
	if err != nil {
		os.Remove(tmpPath)
		return "", false, err
	}
	defer os.RemoveAll(tmpGoPath)

	ver := modVer
	if ver == "" {
		ver = "latest"
	}
	pkgSpec := vpsdeployModulePath + "/cmd/vpsdeploy@" + ver
	env := append(os.Environ(),
		"GOPATH="+tmpGoPath,
		"GOBIN=",
		"GOOS=linux",
		"GOARCH=amd64",
		"CGO_ENABLED=0",
	)
	if modCache := goEnv(ctx, "GOMODCACHE"); modCache != "" {
		env = append(env, "GOMODCACHE="+modCache)
	}

	cmd := exec.CommandContext(ctx, "go", "install", pkgSpec)
	cmd.Dir = tmpGoPath
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		os.Remove(tmpPath)
		return "", false, fmt.Errorf("cross-compile %s for linux/amd64 (%w): %s", pkgSpec, err, strings.TrimSpace(string(out)))
	}

	builtPath := filepath.Join(tmpGoPath, "bin", "linux_amd64", "vpsdeploy")
	if err := copyFile(builtPath, tmpPath); err != nil {
		os.Remove(tmpPath)
		return "", false, fmt.Errorf("stage cross-compiled vpsdeploy binary: %w", err)
	}
	return tmpPath, true, nil
}

func findVPSDeploySourceDir(ctx context.Context) (string, string) {
	var modVer string
	if info, ok := debug.ReadBuildInfo(); ok {
		if info.Main.Path == vpsdeployModulePath && info.Main.Version != "" && info.Main.Version != "(devel)" {
			modVer = info.Main.Version
		}
		for _, dep := range info.Deps {
			if dep.Path != vpsdeployModulePath {
				continue
			}
			if dep.Replace != nil && dep.Replace.Path != "" {
				if isVPSDeployModuleDir(dep.Replace.Path) {
					return dep.Replace.Path, dep.Version
				}
			}
			if modVer == "" && dep.Version != "" && dep.Version != "(devel)" {
				modVer = dep.Version
			}
		}
	}

	if modVer != "" {
		if modCache := goEnv(ctx, "GOMODCACHE"); modCache != "" {
			candidate := filepath.Join(modCache, filepath.FromSlash(escapeModulePath(vpsdeployModulePath))+"@"+modVer)
			if isVPSDeployModuleDir(candidate) {
				return candidate, modVer
			}
		}
	}

	if _, file, _, ok := runtime.Caller(0); ok {
		root := filepath.Dir(filepath.Dir(file))
		if isVPSDeployModuleDir(root) {
			return root, modVer
		}
	}

	return "", modVer
}

func isVPSDeployModuleDir(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return false
	}
	return strings.Contains(string(data), "module "+vpsdeployModulePath)
}

func escapeModulePath(p string) string {
	var b strings.Builder
	b.Grow(len(p))
	for _, r := range p {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('!')
			b.WriteRune(r + ('a' - 'A'))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func goEnv(ctx context.Context, key string) string {
	out, err := exec.CommandContext(ctx, "go", "env", key).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func runRemoteMigrations(ctx context.Context, client *sshutil.Client, target *config.Target, out, errOut io.Writer) error {
	switch target.Migrations.Mode {
	case "sql":
		remoteMigDir := path.Join(target.WorkingDir, "migrations")
		fmt.Fprintf(out, "==> Uploading SQL migrations %s -> %s...\n", target.Migrations.Dir, remoteMigDir)
		if err := client.UploadDir(ctx, target.Migrations.Dir, remoteMigDir); err != nil {
			return fmt.Errorf("upload migrations directory: %w", err)
		}
		fmt.Fprintln(out, "==> Running remote SQL migrations...")
		vpsdeployBin := path.Join(target.RemoteBinDir, "vpsdeploy")
		migCmd := fmt.Sprintf(
			"cd %s && %s",
			sshutil.ShellQuote(target.WorkingDir),
			sshutil.SudoWrap(client.User(), fmt.Sprintf(
				"%s migrate up --dir %s --env %s",
				sshutil.ShellQuote(vpsdeployBin),
				sshutil.ShellQuote(remoteMigDir),
				sshutil.ShellQuote(target.RemoteEnvPath),
			)),
		)
		if err := client.RunStreaming(migCmd, out, errOut); err != nil {
			return fmt.Errorf("remote sql migrations: %w", err)
		}
		return nil

	case "command":
		fmt.Fprintf(out, "==> Running remote migration command: %s\n", target.Migrations.Command)
		var envLoader string
		if target.RemoteEnvPath != "" {
			envLoader = fmt.Sprintf("if [ -f %s ]; then set -a; . %s; set +a; fi && ",
				sshutil.ShellQuote(target.RemoteEnvPath),
				sshutil.ShellQuote(target.RemoteEnvPath),
			)
		}
		cmd := fmt.Sprintf(
			"cd %s && %s%s",
			sshutil.ShellQuote(target.WorkingDir),
			envLoader,
			target.Migrations.Command,
		)
		if err := client.RunStreaming(cmd, out, errOut); err != nil {
			return fmt.Errorf("remote migration command: %w", err)
		}
		return nil

	default:
		return nil
	}
}

func hasAnyInfra(ic config.InfraConfig) bool {
	return ic.Postgres.Enabled || ic.Redis || ic.Nginx || ic.Caddy || len(ic.Packages) > 0
}
