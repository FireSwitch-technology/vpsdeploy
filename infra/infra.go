package infra

import (
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/FireSwitch-technology/vpsdeploy/config"
	"github.com/FireSwitch-technology/vpsdeploy/sshutil"
)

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
		st := checkServiceComponent(r, "redis", "redis-server", "redis-server", "redis")
		res.Redis = st
		if !st.Installed || !st.Running {
			res.AllHealthy = false
		}
	}

	if cfg.Nginx {
		st := checkServiceComponent(r, "nginx", "nginx", "nginx")
		res.Nginx = st
		if !st.Installed || !st.Running {
			res.AllHealthy = false
		}
	}

	if cfg.Caddy {
		st := checkServiceComponent(r, "caddy", "caddy", "caddy")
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
		st := checkPackage(r, res.Distro, pkg)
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
		st := checkServiceComponent(r, "redis", "redis-server", "redis-server", "redis")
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
		st := checkServiceComponent(r, "nginx", "nginx", "nginx")
		if !st.Installed {
			pkgsToInstall = append(pkgsToInstall, "nginx")
			servicesToStart = append(servicesToStart, "nginx")
		} else if !st.Running {
			servicesToStart = append(servicesToStart, "nginx")
		}
	}

	if cfg.Caddy {
		st := checkServiceComponent(r, "caddy", "caddy", "caddy")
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
		if !checkPackage(r, distro, pkg).Installed {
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

	// Check installation via psql, pg_lsclusters, or /etc/postgresql.
	installOut, err := r.Run("sh -c 'if command -v psql >/dev/null 2>&1; then psql --version; elif command -v pg_lsclusters >/dev/null 2>&1 && [ -n \"$(pg_lsclusters -h)\" ]; then echo installed; fi'")
	if err == nil && strings.TrimSpace(installOut) != "" {
		st.Installed = true
		st.Version = strings.TrimSpace(installOut)
	}

	if !st.Installed {
		st.Details = "not installed"
		return st, nil
	}

	// Check active service / pg_isready.
	readyCmd := "sh -c 'if systemctl is-active --quiet postgresql 2>/dev/null || pg_isready -q 2>/dev/null; then echo active; fi'"
	readyOut, _ := r.Run(readyCmd)
	st.Running = strings.TrimSpace(readyOut) == "active"

	var details []string
	if st.Running && pg.DBName != "" {
		if err := validatePGIdentifier(pg.DBName); err != nil {
			return st, fmt.Errorf("invalid postgres db_name: %w", err)
		}
		dbCheck := fmt.Sprintf(
			"sudo -u postgres psql -tAc %s 2>/dev/null || su - postgres -c %s 2>/dev/null",
			sshutil.ShellQuote("SELECT 1 FROM pg_database WHERE datname='"+pg.DBName+"'"),
			sshutil.ShellQuote("psql -tAc \"SELECT 1 FROM pg_database WHERE datname='"+pg.DBName+"'\""),
		)
		out, _ := r.Run("sh -c " + sshutil.ShellQuote(dbCheck))
		if strings.TrimSpace(out) == "1" {
			details = append(details, "db=ok")
		} else {
			details = append(details, "db=missing")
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
	script.WriteString("set -e\n")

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
			`if [ "$(sudo -u postgres psql -tAc %s)" != "1" ]; then sudo -u postgres psql -v ON_ERROR_STOP=1 -c %s; fi`,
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

func checkServiceComponent(r Runner, name, binary string, systemdUnits ...string) ComponentStatus {
	st := ComponentStatus{
		Name:    name,
		Enabled: true,
	}
	out, err := r.Run(fmt.Sprintf("command -v %s", sshutil.ShellQuote(binary)))
	if err == nil && strings.TrimSpace(out) != "" {
		st.Installed = true
	}
	for _, u := range systemdUnits {
		actOut, actErr := r.Run(fmt.Sprintf("systemctl is-active %s", sshutil.ShellQuote(u)))
		if actErr == nil && strings.TrimSpace(actOut) == "active" {
			st.Running = true
			break
		}
	}
	return st
}

func checkPackage(r Runner, distro, pkg string) ComponentStatus {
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
	if err == nil && strings.TrimSpace(out) == "installed" {
		st.Installed = true
		st.Running = true
	}
	return st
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
