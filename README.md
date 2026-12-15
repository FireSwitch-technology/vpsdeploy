# vpsdeploy

`vpsdeploy` is a standalone, reusable native Linux VPS deployment & infrastructure CLI tool (and Go library) built by FireSwitch Technologies Ltd, that compiles, bootstraps, configures, migrates, and deploys almost any project (Go, Node.js, Python, Rust, or static/binary services) to a Linux VPS over SSH/SCP as native `systemd` services—without requiring Docker.

## Features

- **Zero Docker overhead:** Native Linux `systemd` units with journald logging, restart policies, `KillMode=control-group` / `SendSIGKILL=yes` cleanup, and environment file isolation.
- **Universal `.deploy.yml` configuration:** Zero project-specific hardcoding; supports compiled binaries (`Go`, `Rust`) and interpreted/runtime apps (`Node.js`, `Python`).
- **Concurrent multi-environment isolation:** Deploy `production` and `development` targets on the same VPS without stopping or clobbering sibling environments.
- **Orphan cleanup & post-start health verification:** Automatically terminates orphaned processes still holding an uploaded binary path (including `(deleted)` binaries), resets failed systemd counters, verifies every deployed unit stays `active/running` with `NRestarts=0`, and dumps `systemctl status` + `journalctl` logs automatically if startup fails.
- **Service health checks (`vpsdeploy service check`):** Pass/fail inspection of unit files, remote binaries, `.env` files, active systemd state, stale `(deleted)` binaries, and orphaned processes.
- **Resilient infrastructure bootstrapping:** Checks and provisions PostgreSQL, Redis, Nginx, Caddy, and custom OS packages on Ubuntu/Debian (`apt-get`) and CentOS/RHEL/Rocky (`dnf`/`yum`). Existing PostgreSQL installations are automatically preserved.
- **Built-in SQL migrations (`golang-migrate/v4`):** Supports both explicit `NNN_name.up.sql`/`NNN_name.down.sql` pairs and plain `NNN_name.sql` files, local or remote (`--target`) execution, dirty-state recovery (`migrate force <version>`), plus external migration commands (`npx prisma migrate deploy`, `alembic upgrade head`, etc.).
- **Library-ready packages:** Core packages (`config`, `sshutil`, `templates`, `infra`, `migrate`, `deploy`) live at the module root for reuse in custom Go tooling (including `//go:embed` `fs.FS` migration injection).

---

## Installation

### Global CLI

```bash
go install github.com/FireSwitch-technology/vpsdeploy@latest
```

Or pin as a Go tool inside a Go 1.24+ project:

```bash
go get -tool github.com/FireSwitch-technology/vpsdeploy@latest
# Run commands with: go tool vpsdeploy <command> ...
```

Or build from source:

```bash
git clone https://github.com/FireSwitch-technology/vpsdeploy.git
cd vpsdeploy
go build -o vpsdeploy .
```

### As a Go Library

```bash
go get github.com/FireSwitch-technology/vpsdeploy
```

Example embedding SQL migrations with `migrate.Run`:

```go
package main

import (
	"embed"
	"io/fs"
	"log"

	"github.com/FireSwitch-technology/vpsdeploy/migrate"
)

//go:embed migrations/*.sql
var embeddedMigrations embed.FS

func main() {
	sub, err := fs.Sub(embeddedMigrations, "migrations")
	if err != nil {
		log.Fatal(err)
	}
	if err := migrate.Run(migrate.Options{
		Direction: migrate.Up,
		FS:        sub,
		EnvFile:   ".env.production",
	}); err != nil {
		log.Fatal(err)
	}
}
```

---

## Quick Start

1. Initialize starter config files in your project root:

```bash
vpsdeploy init
```

This creates `.deploy.yml` and `.env.production.example`.

2. Edit `.deploy.yml` for your VPS host, services, and infrastructure (see [`.deploy.yml.example`](./.deploy.yml.example)).

3. Check or bootstrap remote infrastructure:

```bash
vpsdeploy infra production --check
vpsdeploy infra production
```

4. Build and deploy:

```bash
vpsdeploy deploy production --build
```

5. Check service health, inspect logs, or control services:

```bash
vpsdeploy service check production
vpsdeploy service check production api
vpsdeploy service status production
vpsdeploy service logs production api --lines 100
vpsdeploy service restart production worker
```

6. Inspect, apply, or repair SQL migrations remotely (using `--target`):

```bash
vpsdeploy migrate status --target production
vpsdeploy migrate up --target production
vpsdeploy migrate down --target production --steps 1
vpsdeploy migrate force 1 --target production   # clear dirty state at version 1 (or -1 to reset)
```

---

## CLI Reference

| Command | Description |
| --- | --- |
| `vpsdeploy init [--force]` | Generate starter `.deploy.yml` and `.env.production.example` |
| `vpsdeploy deploy <target> [--build] [--config .deploy.yml]` | Build, check/bootstrap infra, stop target units & clean orphaned binaries, upload artifacts, run migrations, install/start & verify systemd units |
| `vpsdeploy infra <target> [--check] [--config .deploy.yml]` | Inspect or bootstrap VPS infrastructure |
| `vpsdeploy migrate <up\|down\|status\|force> [version] [--target <env>] [--dir ./migrations] [--env .env] [--steps N]` | Run or repair (`force <version>`) SQL migrations locally or remotely over SSH |
| `vpsdeploy service <check\|status\|logs\|restart\|stop> <target> [service] [--lines 100] [--config .deploy.yml]` | Check pass/fail health (unit, binary, env file, active state, stale/orphaned binaries) or inspect/control deployed systemd services |
| `vpsdeploy version` | Print installed `vpsdeploy` version (automatically reads module tag from Go build info) |

---

## Non-Go Examples

### Node.js / TypeScript (with Prisma)

Set `upload: false` (or omit `local_artifact`) when deploying code via Git pull, tarball, or pre-synced `working_dir`, or set `local_artifact` to upload a bundled single file:

```yaml
project: "node-api"

targets:
  production:
    host: "123.45.67.89"
    user: "deploy"
    ssh_key: "~/.ssh/id_ed25519"
    remote_bin_dir: "/opt/node-api/bin"
    remote_env_path: "/opt/node-api/.env"
    working_dir: "/opt/node-api"
    env_file: ".env.production"
    infra:
      distro: "ubuntu"
      postgres:
        enabled: true
        version: "16"
        db_name: "node_api_prod"
        db_user: "node_api"
      redis: true
      packages: ["nodejs", "npm"]
    migrations:
      mode: "command"
      command: "npx prisma migrate deploy"
    services:
      api:
        unit: "node-api"
        upload: false
        build_cmd: "npm run build"
        exec_start: "/usr/bin/node /opt/node-api/dist/server.js"
        user: "www-data"
```

### Python (FastAPI / Uvicorn with Alembic)

```yaml
project: "py-service"

targets:
  production:
    host: "123.45.67.89"
    user: "ubuntu"
    ssh_key: "~/.ssh/id_ed25519"
    remote_bin_dir: "/opt/py-service/bin"
    remote_env_path: "/opt/py-service/.env"
    working_dir: "/opt/py-service"
    env_file: ".env.production"
    infra:
      distro: "debian"
      postgres:
        enabled: true
        db_name: "py_service"
        db_user: "py_service"
      nginx: true
      packages: ["python3-venv"]
    migrations:
      mode: "command"
      command: "/opt/py-service/venv/bin/alembic upgrade head"
    services:
      web:
        unit: "py-service-web"
        upload: false
        exec_start: "/opt/py-service/venv/bin/uvicorn app.main:app --host 127.0.0.1 --port 8000"
```

### Rust

```yaml
services:
  api:
    unit: "rust-api"
    local_artifact: "./target/x86_64-unknown-linux-musl/release/rust-api"
    build_cmd: "cargo build --release --target x86_64-unknown-linux-musl"
    exec_start: "/opt/rust-api/bin/rust-api"
```

---

## Troubleshooting

### PostgreSQL Version & `pgcrypto` Extension
- **Existing PostgreSQL version is preserved:** If PostgreSQL (e.g. `14` or `15`) is already installed on the VPS, `vpsdeploy infra` and auto-bootstrap keep and start the existing version instead of forcing a reinstall of `infra.postgres.version`.
- **`gen_random_uuid()` on PostgreSQL < 13:** `vpsdeploy` automatically runs `CREATE EXTENSION IF NOT EXISTS pgcrypto;` on your target `db_name` so `gen_random_uuid()` works reliably on both PostgreSQL `< 13` and `13+`.
- **SQL migration filenames:** Both `001_init.up.sql` / `001_init.down.sql` and plain `001_init.sql` files are supported automatically by `vpsdeploy migrate`.

### Concurrent `production` and `development` on the Same VPS
Give each target distinct:
- `working_dir` (e.g. `/opt/myapp` vs `/opt/myapp/dev`)
- `remote_bin_dir` (e.g. `/opt/myapp/bin` vs `/opt/myapp/dev/bin`)
- `remote_env_path` (e.g. `/opt/myapp/.env` vs `/opt/myapp/dev/.env`)
- `infra.postgres.db_name` (e.g. `myapp_live` vs `myapp_dev`)
- `services.<name>.unit` (e.g. `myapp-api` vs `myapp-api-dev`)

During `vpsdeploy deploy development`, only the `development` systemd units are stopped and restarted; `production` units remain untouched.

### Deploying SQL Migrations from Windows or macOS
When `migrations.mode` is `"sql"` and you run `vpsdeploy deploy` or `vpsdeploy migrate ... --target <env>` from Windows or macOS, `vpsdeploy` needs a Linux `vpsdeploy` binary to upload to `remote_bin_dir`:
- `vpsdeploy` automatically cross-compiles `GOOS=linux GOARCH=amd64 CGO_ENABLED=0` from its cached module source (`GOMODCACHE` or local checkout), so it works from **any** project directory (Go or non-Go) without adding `vpsdeploy` to that project's `go.mod`.
- Optionally, you can skip cross-compilation by setting `vpsdeploy_binary: "./bin/vpsdeploy-linux-amd64"` on the target in `.deploy.yml` or placing `vpsdeploy-linux-amd64` next to your local `vpsdeploy` executable.

### Dirty Database Migration State (`Dirty database version N`)
If a SQL migration fails partway through, `golang-migrate` marks `schema_migrations` as `dirty = true` and blocks further migrations until resolved:

1. Inspect the remote migration state:
   ```bash
   vpsdeploy migrate status --target development
   ```
2. Clear the dirty flag:
   - If migration `N` is **already applied** in the database and you want to proceed to `N+1`:
     ```bash
     vpsdeploy migrate force <N> --target development
     ```
   - If migration `1` failed before completing and should **re-run from scratch** (clean up any partial objects first or use `IF NOT EXISTS`):
     ```bash
     vpsdeploy migrate force -1 --target development
     ```
     *(For a later migration `N > 1` that should re-run, force version `N-1`.)*
3. Re-run migrations and deploy:
   ```bash
   vpsdeploy migrate up --target development
   vpsdeploy deploy development --build
   ```

> **Tip:** If your application binary runs its own database migrations internally on startup, omit the `migrations:` block or set `migrations.mode: "none"` in `.deploy.yml`.

### Orphaned Processes, Stale Binaries & Service Health Checks
- **Automatic cleanup on deploy:** After stopping a target's systemd units, `vpsdeploy deploy` scans `/proc/*/exe` for any lingering process running that service's exact uploaded binary path (including ` (deleted)` from a previous overwrite) and terminates it (`SIGTERM`, then `SIGKILL` after 5 seconds). Sibling environments (`production` vs `development`) and shared runtimes (`node`, `python3`) are never touched.
- **Hardened systemd units & post-start verification:** Generated units set `KillMode=control-group` and `SendSIGKILL=yes`. After `systemctl start`, `vpsdeploy` waits 2 seconds and verifies each service is `active/running` with `NRestarts=0` and is not executing a `(deleted)` binary — failing loudly with `systemctl status` and `journalctl` output if a port conflict or startup crash occurs.
- **On-demand health check:** Run `vpsdeploy service check <target> [service]` at any time to verify unit files, remote binaries, `.env` files, active systemd state, stale `(deleted)` binaries, and orphaned processes (exits non-zero if any service is unhealthy).

### `Job for <unit>.service failed because of unavailable resources or another system error`
This systemd error most commonly occurs when `EnvironmentFile=` in the generated unit points to a `remote_env_path` that does not exist on the VPS (for example, when `env_file` is omitted in `.deploy.yml` so no `.env` file was uploaded). Run `vpsdeploy service check <target>` or `vpsdeploy service status <target>` to verify, then set `env_file` in `.deploy.yml` or point `remote_env_path` to the existing env file on the server.

### Authentication Options
`sshutil` resolves SSH credentials in order:
1. Explicit `ssh_key` (with `~/` expansion and interactive passphrase prompt if encrypted; if the file does not exist, warns and falls back)
2. Auto-discovered default SSH keys (`~/.ssh/id_ed25519`, `~/.ssh/id_ecdsa`, `~/.ssh/id_rsa`)
3. Running `SSH_AUTH_SOCK` agent
4. `ssh_password` in `.deploy.yml` or `SSH_PASSWORD` environment variable (supports both `password` and `keyboard-interactive` PAM auth)
5. Hidden interactive terminal prompt (also used as fallback if key/agent authentication fails)
