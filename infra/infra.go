package infra

import (
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strings"

	"github.com/FireSwitch-technology/vpsdeploy/config"
	"github.com/FireSwitch-technology/vpsdeploy/sshutil"
)

const defaultRemotePATH = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// Runner executes shell commands on the target VPS (implemented by *sshutil.Client).
type Runner interface {
	Run(cmd string) (string, error)
}

// ComponentStatus describes the health/installation state of a single infra component.
type ComponentStatus struct {
	Name      string
	Enabled   bool
	Installed bool
	Running   bool
	Version   string
	Details   string
}

// CheckResult aggregates infrastructure health checks on the target VPS.
type CheckResult struct {
	Distro     string
	Postgres   ComponentStatus
	Redis      ComponentStatus
	Nginx      ComponentStatus
	Caddy      ComponentStatus
	Packages   []ComponentStatus
	AllHealthy bool
}

var pgIdentifierRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_$-]*$`)

// Check inspects the VPS for all enabled infrastructure components without mutating state.
func Check(r Runner, cfg config.InfraConfig) (*CheckResult, error) {
	res := &CheckResult{
		Distro:     normalizeDistro(cfg.Distro),
		AllHealthy: true,
	}

	if cfg.Postgres.Enabled {
		st, err := checkPostgres(r, cfg.Postgres)
		if err != nil {
			return nil, err
		}
		res.Postgres = st
		if !st.Installed || !st.Running || (cfg.Postgres.DBName != "" && !strings.Contains(st.Details, "db=ok")) {
			res.AllHealthy = false
		}
	}

	if cfg.Redis {
		st, err := checkServiceComponent(r, "redis", "redis-server", "redis-server", "redis")
		if err != nil {
			return nil, err
		}
		res.Redis = st
		if !st.Installed || !st.Running {
			res.AllHealthy = false
		}
	}

	if cfg.Nginx {
		st, err := checkServiceComponent(r, "nginx", "nginx", "nginx")
		if err != nil {
			return nil, err
		}
		res.Nginx = st
		if !st.Installed || !st.Running {
			res.AllHealthy = false
		}
	}

	if cfg.Caddy {
		st, err := checkServiceComponent(r, "caddy", "caddy", "caddy")
		if err != nil {
			return nil, err
		}
		res.Caddy = st
		if !st.Installed || !st.Running {
			res.AllHealthy = false
		}
	}

	for _, pkg := range cfg.Packages {
		pkg = strings.TrimSpace(pkg)
		if pkg == "" {
			continue
		}
		st, err := checkPackage(r, res.Distro, pkg)
		if err != nil {
			return nil, err
		}
		res.Packages = append(res.Packages, st)
		if !st.Installed {
			res.AllHealthy = false
		}
	}

	return res, nil
}

// Bootstrap installs and configures missing or unhealthy infrastructure idempotently.
func Bootstrap(r Runner, cfg config.InfraConfig, out io.Writer) error {
	if out == nil {
		out = io.Discard
	}
	distro := normalizeDistro(cfg.Distro)

	// Collect standard OS packages needed for Redis, Nginx, Caddy, and custom packages.
	var pkgsToInstall []string
	var servicesToStart []string

	if cfg.Redis {
		st, err := checkServiceComponent(r, "redis", "redis-server", "redis-server", "redis")
		if err != nil {
			return err
		}
		if !st.Installed {
			if isDebianFamily(distro) {
				pkgsToInstall = append(pkgsToInstall, "redis-server")
				servicesToStart = append(servicesToStart, "redis-server")
			} else {
				pkgsToInstall = append(pkgsToInstall, "redis")
				servicesToStart = append(servicesToStart, "redis")
			}
		} else if !st.Running {
			if isDebianFamily(distro) {
				servicesToStart = append(servicesToStart, "redis-server")
			} else {
				servicesToStart = append(servicesToStart, "redis")
			}
		}
	}

	if cfg.Nginx {
		st, err := checkServiceComponent(r, "nginx", "nginx", "nginx")
		if err != nil {
			return err
		}
		if !st.Installed {
			pkgsToInstall = append(pkgsToInstall, "nginx")
			servicesToStart = append(servicesToStart, "nginx")
		} else if !st.Running {
			servicesToStart = append(servicesToStart, "nginx")
		}
	}

	if cfg.Caddy {
		st, err := checkServiceComponent(r, "caddy", "caddy", "caddy")
		if err != nil {
			return err
		}
		if !st.Installed {
			pkgsToInstall = append(pkgsToInstall, "caddy")
			servicesToStart = append(servicesToStart, "caddy")
		} else if !st.Running {
			servicesToStart = append(servicesToStart, "caddy")
		}
	}

	for _, pkg := range cfg.Packages {
		pkg = strings.TrimSpace(pkg)
		if pkg == "" {
			continue
		}
		st, err := checkPackage(r, distro, pkg)
		if err != nil {
			return err
		}
		if !st.Installed {
			pkgsToInstall = append(pkgsToInstall, pkg)
		}
	}

	if len(pkgsToInstall) > 0 {
		fmt.Fprintf(out, "  -> Installing OS packages (%s): %s\n", distro, strings.Join(pkgsToInstall, ", "))
		cmd := BuildPackageInstallCommand(distro, pkgsToInstall)
		if _, err := r.Run(cmd); err != nil {
			return fmt.Errorf("install packages (%s): %w", strings.Join(pkgsToInstall, ", "), err)
		}
	}

	for _, svc := range servicesToStart {
		fmt.Fprintf(out, "  -> Enabling and starting %s\n", svc)
		if _, err := r.Run(BuildEnableStartServiceCommand(svc)); err != nil {
			return fmt.Errorf("start service %s: %w", svc, err)
		}
	}

	if cfg.Postgres.Enabled {
		if err := bootstrapPostgres(r, distro, cfg.Postgres, out); err != nil {
			return err
		}
	}

	return nil
}

func checkPostgres(r Runner, pg config.PostgresConfig) (ComponentStatus, error) {
	st := ComponentStatus{
		Name:    "postgres",
		Enabled: true,
	}

	// Check installation via psql, pg_lsclusters, standard postgres binary paths, or running process.
	installCmd := `sh -c 'PATH="$PATH:` + defaultRemotePATH + `"; if command -v psql >/dev/null 2>&1; then psql --version; elif command -v pg_lsclusters >/dev/null 2>&1 && [ -n "$(pg_lsclusters -h 2>/dev/null)" ]; then echo installed; elif ls /usr/lib/postgresql/*/bin/postgres /usr/pgsql-*/bin/postgres >/dev/null 2>&1; then echo installed; elif pgrep -x postgres >/dev/null 2>&1; then echo installed; fi'`
	installOut, err := r.Run(installCmd)
	if err != nil {
		if isTransportError(err) {
			return st, fmt.Errorf("check postgres: %w", err)
		}
		st.Details = fmt.Sprintf("check error: %v", err)
		return st, nil
	}
	if strings.TrimSpace(installOut) != "" {
		st.Installed = true
		st.Version = strings.TrimSpace(installOut)
	}

	if !st.Installed {
		st.Details = "not installed"
		return st, nil
	}

	// Check active service, versioned cluster unit, pg_isready, or running postgres process.
	readyCmd := `sh -c 'PATH="$PATH:` + defaultRemotePATH + `"; if systemctl is-active --quiet postgresql 2>/dev/null || systemctl is-active --quiet "postgresql@*" 2>/dev/null || pg_isready -q 2>/dev/null || pgrep -x postgres >/dev/null 2>&1; then echo active; fi'`
	readyOut, readyErr := r.Run(readyCmd)
	if readyErr != nil && isTransportError(readyErr) {
		return st, fmt.Errorf("check postgres status: %w", readyErr)
	}
	st.Running = strings.Contains(strings.TrimSpace(readyOut), "active")

	var details []string
	if st.Running && pg.DBName != "" {
		if err := validatePGIdentifier(pg.DBName); err != nil {
			return st, fmt.Errorf("invalid postgres db_name: %w", err)
		}
		dbQuery := "SELECT 1 FROM pg_database WHERE datname='" + escapeSQLString(pg.DBName) + "'"
		dbCheck := fmt.Sprintf(
			`cd /tmp && export PATH="$PATH:%s" && if command -v sudo >/dev/null 2>&1; then sudo -u postgres psql -X -tAc %s; else su -s /bin/sh postgres -c %s; fi`,
			defaultRemotePATH,
			sshutil.ShellQuote(dbQuery),
			sshutil.ShellQuote(`psql -X -tAc "`+dbQuery+`"`),
		)
		out, dbErr := r.Run("sh -c " + sshutil.ShellQuote(dbCheck))
		if dbErr != nil {
			if isTransportError(dbErr) {
				return st, fmt.Errorf("check postgres db %q: %w", pg.DBName, dbErr)
			}
			details = append(details, fmt.Sprintf("db=error (%v)", dbErr))
		} else if strings.TrimSpace(out) == "1" {
			details = append(details, "db=ok")
		} else {
			details = append(details, fmt.Sprintf("db=missing (%s)", pg.DBName))
		}
	} else if st.Running {
		details = append(details, "db=ok")
	}

	st.Details = strings.Join(details, ", ")
	return st, nil
}

func bootstrapPostgres(r Runner, distro string, pg config.PostgresConfig, out io.Writer) error {
	st, err := checkPostgres(r, pg)
	if err != nil {
		return err
	}

	if st.Installed {
		fmt.Fprintf(out, "  -> PostgreSQL already installed (%s); preserving existing version\n", st.Version)
		if !st.Running {
			fmt.Fprintln(out, "  -> Starting existing PostgreSQL service")
			if _, err := r.Run(BuildPostgresStartCommand()); err != nil {
				return fmt.Errorf("start existing postgresql: %w", err)
			}
		}
	} else {
		fmt.Fprintf(out, "  -> Installing PostgreSQL (requested version: %s, distro: %s)\n", valueOrDefault(pg.Version, "default"), distro)
		installCmd := BuildPostgresInstallCommand(distro, pg.Version)
		if _, err := r.Run(installCmd); err != nil {
			return fmt.Errorf("install postgresql: %w", err)
		}
	}

	if pg.DBUser != "" || pg.DBName != "" {
		fmt.Fprintf(out, "  -> Ensuring PostgreSQL role (%s), database (%s), and pgcrypto extension\n", pg.DBUser, pg.DBName)
		setupCmd, err := BuildPostgresSetupCommand(pg)
		if err != nil {
			return err
		}
		if _, err := r.Run(setupCmd); err != nil {
			return fmt.Errorf("configure postgresql database/role: %w", err)
		}
	}

	return nil
}

// BuildPackageInstallCommand constructs an idempotent package installation command for the target distro.
func BuildPackageInstallCommand(distro string, packages []string) string {
	d := normalizeDistro(distro)
	quoted := make([]string, 0, len(packages))
	for _, p := range packages {
		quoted = append(quoted, sshutil.ShellQuote(p))
	}
	pkgList := strings.Join(quoted, " ")

	if isDebianFamily(d) {
		return fmt.Sprintf("sudo DEBIAN_FRONTEND=noninteractive apt-get update -qq && sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq %s", pkgList)
	}
	return fmt.Sprintf("if command -v dnf >/dev/null 2>&1; then sudo dnf install -y -q %s; else sudo yum install -y -q %s; fi", pkgList, pkgList)
}

// BuildEnableStartServiceCommand enables and starts a systemd unit.
func BuildEnableStartServiceCommand(unit string) string {
	q := sshutil.ShellQuote(unit)
	return fmt.Sprintf("sudo systemctl enable %s && sudo systemctl start %s", q, q)
}

// BuildPostgresStartCommand starts an already-installed PostgreSQL service across distros.
func BuildPostgresStartCommand() string {
	return `sudo sh -c 'if systemctl list-unit-files postgresql.service >/dev/null 2>&1; then systemctl enable --now postgresql; else UNIT=$(systemctl list-unit-files "postgresql*" --no-legend | awk "NR==1{print \$1}"); if [ -n "$UNIT" ]; then systemctl enable --now "$UNIT"; fi; fi'`
}

// BuildPostgresInstallCommand generates a resilient PostgreSQL install command that
// tries the requested version first and falls back to the distro default package.
// It must only be called when PostgreSQL is not yet installed.
func BuildPostgresInstallCommand(distro, version string) string {
	d := normalizeDistro(distro)
	v := strings.TrimSpace(version)

	if isDebianFamily(d) {
		if v != "" {
			return fmt.Sprintf(`sudo sh -c '
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
if apt-cache show %s >/dev/null 2>&1; then
  apt-get install -y -qq %s postgresql-client-%s
else
  apt-get install -y -qq postgresql postgresql-contrib
fi
systemctl enable --now postgresql
'`,
				sshutil.ShellQuote("postgresql-"+v),
				sshutil.ShellQuote("postgresql-"+v),
				v,
			)
		}
		return `sudo sh -c 'DEBIAN_FRONTEND=noninteractive apt-get update -qq && apt-get install -y -qq postgresql postgresql-contrib && systemctl enable --now postgresql'`
	}

	// RHEL / CentOS / Rocky
	if v != "" {
		return fmt.Sprintf(`sudo sh -c '
PKG_MGR="yum"
if command -v dnf >/dev/null 2>&1; then PKG_MGR="dnf"; fi
if $PKG_MGR list available %s >/dev/null 2>&1; then
  $PKG_MGR install -y -q %s
  /usr/pgsql-%s/bin/postgresql-%s-setup initdb || true
  systemctl enable --now %s
else
  $PKG_MGR install -y -q postgresql-server postgresql-contrib
  postgresql-setup --initdb || true
  systemctl enable --now postgresql
fi
'`,
			sshutil.ShellQuote("postgresql"+v+"-server"),
			sshutil.ShellQuote("postgresql"+v+"-server"),
			v, v,
			sshutil.ShellQuote("postgresql-"+v),
		)
	}

	return `sudo sh -c '
PKG_MGR="yum"
if command -v dnf >/dev/null 2>&1; then PKG_MGR="dnf"; fi
$PKG_MGR install -y -q postgresql-server postgresql-contrib
postgresql-setup --initdb || true
systemctl enable --now postgresql
'`
}

// BuildPostgresSetupCommand generates an idempotent shell command to ensure the role,
// database, and pgcrypto extension exist.
func BuildPostgresSetupCommand(pg config.PostgresConfig) (string, error) {
	if pg.DBUser != "" {
		if err := validatePGIdentifier(pg.DBUser); err != nil {
			return "", fmt.Errorf("invalid postgres db_user: %w", err)
		}
	}
	if pg.DBName != "" {
		if err := validatePGIdentifier(pg.DBName); err != nil {
			return "", fmt.Errorf("invalid postgres db_name: %w", err)
		}
	}

	var script strings.Builder
	script.WriteString("set -e\ncd /tmp\n")

	if pg.DBUser != "" {
		if pg.DBPassword != "" {
			escapedPass := escapeSQLString(pg.DBPassword)
			roleSQL := fmt.Sprintf(
				`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '%s') THEN CREATE ROLE "%s" WITH LOGIN PASSWORD '%s'; ELSE ALTER ROLE "%s" WITH LOGIN PASSWORD '%s'; END IF; END $$;`,
				escapeSQLString(pg.DBUser), pg.DBUser, escapedPass, pg.DBUser, escapedPass,
			)
			script.WriteString(fmt.Sprintf("sudo -u postgres psql -v ON_ERROR_STOP=1 -c %s\n", sshutil.ShellQuote(roleSQL)))
		} else {
			roleSQL := fmt.Sprintf(
				`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '%s') THEN CREATE ROLE "%s" WITH LOGIN; END IF; END $$;`,
				escapeSQLString(pg.DBUser), pg.DBUser,
			)
			script.WriteString(fmt.Sprintf("sudo -u postgres psql -v ON_ERROR_STOP=1 -c %s\n", sshutil.ShellQuote(roleSQL)))
		}
	}

	if pg.DBName != "" {
		ownerClause := ""
		if pg.DBUser != "" {
			ownerClause = fmt.Sprintf(` OWNER "%s"`, pg.DBUser)
		}
		createDBCmd := fmt.Sprintf(
			`if [ "$(sudo -u postgres psql -X -tAc %s)" != "1" ]; then sudo -u postgres psql -X -v ON_ERROR_STOP=1 -c %s; fi`,
			sshutil.ShellQuote(fmt.Sprintf("SELECT 1 FROM pg_database WHERE datname='%s'", escapeSQLString(pg.DBName))),
			sshutil.ShellQuote(fmt.Sprintf(`CREATE DATABASE "%s"%s;`, pg.DBName, ownerClause)),
		)
		script.WriteString(createDBCmd + "\n")
		if pg.DBUser != "" {
			grantSQL := fmt.Sprintf(`GRANT ALL PRIVILEGES ON DATABASE "%s" TO "%s";`, pg.DBName, pg.DBUser)
			script.WriteString(fmt.Sprintf("sudo -u postgres psql -v ON_ERROR_STOP=1 -c %s\n", sshutil.ShellQuote(grantSQL)))
		}
		extSQL := `CREATE EXTENSION IF NOT EXISTS pgcrypto;`
		script.WriteString(fmt.Sprintf("sudo -u postgres psql -v ON_ERROR_STOP=1 -d %s -c %s\n", sshutil.ShellQuote(pg.DBName), sshutil.ShellQuote(extSQL)))
	}

	return "sudo sh -c " + sshutil.ShellQuote(script.String()), nil
}

func checkServiceComponent(r Runner, name, binary string, systemdUnits ...string) (ComponentStatus, error) {
	st := ComponentStatus{
		Name:    name,
		Enabled: true,
	}
	out, err := r.Run(fmt.Sprintf(`PATH="$PATH:%s" command -v %s`, defaultRemotePATH, sshutil.ShellQuote(binary)))
	if err != nil && isTransportError(err) {
		return st, fmt.Errorf("check %s: %w", name, err)
	}
	if err == nil && strings.TrimSpace(out) != "" {
		st.Installed = true
	}
	for _, u := range systemdUnits {
		actOut, actErr := r.Run(fmt.Sprintf(`PATH="$PATH:%s" systemctl is-active %s`, defaultRemotePATH, sshutil.ShellQuote(u)))
		if actErr != nil && isTransportError(actErr) {
			return st, fmt.Errorf("check %s unit %s: %w", name, u, actErr)
		}
		if actErr == nil && strings.TrimSpace(actOut) == "active" {
			st.Running = true
			break
		}
	}
	if !st.Running {
		pgrepOut, pgrepErr := r.Run(fmt.Sprintf(`PATH="$PATH:%s" pgrep -x %s >/dev/null 2>&1 && echo active`, defaultRemotePATH, sshutil.ShellQuote(binary)))
		if pgrepErr != nil && isTransportError(pgrepErr) {
			return st, fmt.Errorf("check %s process: %w", name, pgrepErr)
		}
		if pgrepErr == nil && strings.TrimSpace(pgrepOut) == "active" {
			st.Running = true
		}
	}
	if st.Running {
		st.Installed = true
	}
	return st, nil
}

func checkPackage(r Runner, distro, pkg string) (ComponentStatus, error) {
	st := ComponentStatus{
		Name:    pkg,
		Enabled: true,
	}
	var cmd string
	if isDebianFamily(distro) {
		cmd = fmt.Sprintf("dpkg -s %s >/dev/null 2>&1 && echo installed", sshutil.ShellQuote(pkg))
	} else {
		cmd = fmt.Sprintf("rpm -q %s >/dev/null 2>&1 && echo installed", sshutil.ShellQuote(pkg))
	}
	out, err := r.Run("sh -c " + sshutil.ShellQuote(cmd))
	if err != nil && isTransportError(err) {
		return st, fmt.Errorf("check package %s: %w", pkg, err)
	}
	if err == nil && strings.TrimSpace(out) == "installed" {
		st.Installed = true
		st.Running = true
	}
	return st, nil
}

func isTransportError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "new ssh session:") || strings.Contains(msg, "without exit status")
}

func normalizeDistro(d string) string {
	d = strings.ToLower(strings.TrimSpace(d))
	if d == "" {
		return "ubuntu"
	}
	return d
}

func isDebianFamily(distro string) bool {
	return distro == "ubuntu" || distro == "debian"
}

func validatePGIdentifier(id string) error {
	if !pgIdentifierRe.MatchString(id) {
		return fmt.Errorf("identifier %q contains unsupported characters", id)
	}
	return nil
}

func escapeSQLString(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

func valueOrDefault(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}
