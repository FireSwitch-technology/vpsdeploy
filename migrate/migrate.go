package migrate

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/FireSwitch-technology/vpsdeploy/config"
)

// Direction represents the migration action to run.
type Direction string

const (
	Up     Direction = "up"
	Down   Direction = "down"
	Status Direction = "status"
	Force  Direction = "force"
)

// Options configures a database migration run.
type Options struct {
	Direction    Direction
	Dir          string
	FS           fs.FS // Optional embedded or custom fs.FS; overrides Dir if non-nil.
	EnvFile      string
	DatabaseURL  string
	Steps        int
	ForceVersion *int // Target version for Direction == Force (-1 resets to nil version).
	Out          io.Writer
}

// MigrationInfo describes a discovered migration file version and name.
type MigrationInfo struct {
	Version uint
	Name    string
	HasUp   bool
	HasDown bool
}

var (
	explicitMigRe = regexp.MustCompile(`^(\d+)_(.+)\.(up|down)\.sql$`)
	plainMigRe    = regexp.MustCompile(`^(\d+)_(.+)\.sql$`)
)

// Run executes database migrations ("up", "down", "status", or "force") using golang-migrate.
func Run(opts Options) error {
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}

	switch opts.Direction {
	case Up, Down, Status:
	case Force:
		if opts.ForceVersion == nil {
			return errors.New("migrate force: version is required (use -1 to reset or >= 0 to set version)")
		}
		if *opts.ForceVersion < -1 {
			return fmt.Errorf("migrate force: invalid version %d (must be >= -1)", *opts.ForceVersion)
		}
	default:
		return fmt.Errorf("unknown migration direction %q (expected up, down, status, or force)", opts.Direction)
	}

	var (
		adapted fs.FS
		infos   []MigrationInfo
		err     error
	)

	srcFS := opts.FS
	if srcFS == nil {
		dir := strings.TrimSpace(opts.Dir)
		if dir == "" {
			dir = "./migrations"
		}
		info, statErr := os.Stat(dir)
		if statErr != nil {
			if opts.Direction == Force {
				adapted = newMemFS(nil)
			} else {
				return fmt.Errorf("migrations directory %q: %w", dir, statErr)
			}
		} else if !info.IsDir() {
			return fmt.Errorf("%q is not a directory", dir)
		} else {
			srcFS = os.DirFS(dir)
		}
	}

	if adapted == nil {
		adapted, infos, err = AdaptFS(srcFS)
		if err != nil {
			return fmt.Errorf("prepare migrations: %w", err)
		}
	}

	dbURL, err := ResolveDatabaseURL(opts.EnvFile, opts.DatabaseURL)
	if err != nil {
		return err
	}

	srcDriver, err := iofs.New(adapted, ".")
	if err != nil {
		return fmt.Errorf("init iofs migration source: %w", err)
	}

	m, err := migrate.NewWithSourceInstance("iofs", srcDriver, dbURL)
	if err != nil {
		return fmt.Errorf("init migrator: %w", err)
	}
	defer func() {
		srcErr, dbErr := m.Close()
		_ = srcErr
		_ = dbErr
	}()

	switch opts.Direction {
	case Up:
		if opts.Steps > 0 {
			err = m.Steps(opts.Steps)
		} else {
			err = m.Up()
		}
		if errors.Is(err, migrate.ErrNoChange) {
			fmt.Fprintln(out, "Migrations: already up to date (no changes).")
			return nil
		}
		if err != nil {
			return fmt.Errorf("migrate up: %w", err)
		}
		ver, dirty, _ := m.Version()
		fmt.Fprintf(out, "Migrations applied successfully (current version: %d, dirty: %v).\n", ver, dirty)
		return nil

	case Down:
		if opts.Steps > 0 {
			err = m.Steps(-opts.Steps)
		} else {
			err = m.Steps(-1)
		}
		if errors.Is(err, migrate.ErrNoChange) {
			fmt.Fprintln(out, "Migrations: nothing to roll back.")
			return nil
		}
		if err != nil {
			return fmt.Errorf("migrate down: %w", err)
		}
		ver, dirty, vErr := m.Version()
		if errors.Is(vErr, migrate.ErrNilVersion) {
			fmt.Fprintln(out, "Migrations rolled back (no active version remaining).")
		} else {
			fmt.Fprintf(out, "Migrations rolled back (current version: %d, dirty: %v).\n", ver, dirty)
		}
		return nil

	case Status:
		ver, dirty, err := m.Version()
		if errors.Is(err, migrate.ErrNilVersion) {
			fmt.Fprintln(out, "Current DB version: none (0 applied)")
		} else if err != nil {
			return fmt.Errorf("query migration version: %w", err)
		} else {
			fmt.Fprintf(out, "Current DB version: %d (dirty: %v)\n", ver, dirty)
		}
		for _, item := range infos {
			state := "pending"
			if err == nil && item.Version <= ver {
				state = "applied"
			}
			fmt.Fprintf(out, "  [%s] %03d_%s (up=%v, down=%v)\n", state, item.Version, item.Name, item.HasUp, item.HasDown)
		}
		return nil

	case Force:
		if err := m.Force(*opts.ForceVersion); err != nil {
			return fmt.Errorf("migrate force %d: %w", *opts.ForceVersion, err)
		}
		if *opts.ForceVersion == -1 {
			fmt.Fprintln(out, "Migrations forced to nil version (schema_migrations cleared; dirty: false).")
		} else {
			fmt.Fprintf(out, "Migrations forced to version %d (dirty: false).\n", *opts.ForceVersion)
		}
		return nil

	default:
		return fmt.Errorf("unknown migration direction %q (expected up, down, status, or force)", opts.Direction)
	}
}

// ResolveDatabaseURL returns a PostgreSQL connection URL from explicitURL, .env file, or process env.
func ResolveDatabaseURL(envFile, explicitURL string) (string, error) {
	if strings.TrimSpace(explicitURL) != "" {
		return explicitURL, nil
	}

	envMap := make(map[string]string)
	if strings.TrimSpace(envFile) != "" {
		loaded, err := config.LoadEnvFile(envFile)
		if err != nil {
			return "", err
		}
		envMap = loaded
	}

	lookup := func(key string) string {
		if v, ok := envMap[key]; ok && v != "" {
			return v
		}
		return os.Getenv(key)
	}

	if dbURL := lookup("DATABASE_URL"); dbURL != "" {
		return dbURL, nil
	}

	dbUser := lookup("DB_USER")
	dbPass := lookup("DB_PASSWORD")
	dbHost := lookup("DB_HOST")
	dbPort := lookup("DB_PORT")
	dbName := lookup("DB_NAME")
	dbSSL := lookup("DB_SSLMODE")

	if dbHost == "" {
		dbHost = "localhost"
	}
	if dbPort == "" {
		dbPort = "5432"
	}
	if dbSSL == "" {
		dbSSL = "disable"
	}

	if dbName == "" || dbUser == "" {
		return "", errors.New("database connection missing: set DATABASE_URL or DB_USER and DB_NAME in environment / --env file")
	}

	u := &url.URL{
		Scheme: "postgres",
		Host:   fmt.Sprintf("%s:%s", dbHost, dbPort),
		Path:   "/" + dbName,
	}
	if dbPass != "" {
		u.User = url.UserPassword(dbUser, dbPass)
	} else {
		u.User = url.User(dbUser)
	}
	q := u.Query()
	q.Set("sslmode", dbSSL)
	u.RawQuery = q.Encode()

	return u.String(), nil
}

// AdaptFS wraps src so that plain NNN_name.sql files are exposed as NNN_name.up.sql
// (and paired with a safe no-op NNN_name.down.sql if no explicit down file exists).
// Standard NNN_name.up.sql / NNN_name.down.sql files are preserved as-is.
func AdaptFS(src fs.FS) (fs.FS, []MigrationInfo, error) {
	if src == nil {
		return nil, nil, errors.New("source fs.FS is nil")
	}

	entries, err := fs.ReadDir(src, ".")
	if err != nil {
		return nil, nil, fmt.Errorf("read migrations root: %w", err)
	}

	files := make(map[string][]byte)
	byKey := make(map[string]*MigrationInfo)

	ensureInfo := func(verStr, name string) *MigrationInfo {
		key := verStr + "_" + name
		if info, ok := byKey[key]; ok {
			return info
		}
		v, _ := strconv.ParseUint(verStr, 10, 64)
		info := &MigrationInfo{Version: uint(v), Name: name}
		byKey[key] = info
		return info
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".sql") {
			continue
		}

		data, err := fs.ReadFile(src, name)
		if err != nil {
			return nil, nil, fmt.Errorf("read migration %q: %w", name, err)
		}

		if m := explicitMigRe.FindStringSubmatch(name); m != nil {
			files[name] = data
			info := ensureInfo(m[1], m[2])
			if m[3] == "up" {
				info.HasUp = true
			} else {
				info.HasDown = true
			}
			continue
		}

		if m := plainMigRe.FindStringSubmatch(name); m != nil {
			upName := fmt.Sprintf("%s_%s.up.sql", m[1], m[2])
			if _, exists := files[upName]; !exists {
				files[upName] = data
			}
			info := ensureInfo(m[1], m[2])
			info.HasUp = true
		}
	}

	// Ensure every plain migration has a safe .down.sql so golang-migrate never rejects it.
	for key, info := range byKey {
		downName := key + ".down.sql"
		if _, exists := files[downName]; !exists && info.HasUp {
			files[downName] = []byte(fmt.Sprintf("-- no-op down migration for %s\n", key))
			info.HasDown = true
		}
	}

	infos := make([]MigrationInfo, 0, len(byKey))
	for _, info := range byKey {
		infos = append(infos, *info)
	}
	sort.Slice(infos, func(i, j int) bool {
		if infos[i].Version == infos[j].Version {
			return infos[i].Name < infos[j].Name
		}
		return infos[i].Version < infos[j].Version
	})

	return newMemFS(files), infos, nil
}

// memFS is a lightweight, stdlib-only in-memory fs.FS supporting Open, ReadDir, and ReadFile.
type memFS struct {
	files map[string][]byte
	names []string
}

func newMemFS(files map[string][]byte) *memFS {
	names := make([]string, 0, len(files))
	for k := range files {
		names = append(names, k)
	}
	sort.Strings(names)
	return &memFS{files: files, names: names}
}

func (m *memFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if name == "." {
		entries := make([]fs.DirEntry, 0, len(m.names))
		for _, n := range m.names {
			entries = append(entries, &memFileInfo{name: n, size: int64(len(m.files[n]))})
		}
		return &memDir{entries: entries}, nil
	}
	data, ok := m.files[name]
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return &memFile{
		info:   memFileInfo{name: path.Base(name), size: int64(len(data))},
		reader: bytes.NewReader(data),
	}, nil
}

func (m *memFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrInvalid}
	}
	if name != "." {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
	}
	entries := make([]fs.DirEntry, 0, len(m.names))
	for _, n := range m.names {
		entries = append(entries, &memFileInfo{name: n, size: int64(len(m.files[n]))})
	}
	return entries, nil
}

func (m *memFS) ReadFile(name string) ([]byte, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "readfile", Path: name, Err: fs.ErrInvalid}
	}
	data, ok := m.files[name]
	if !ok {
		return nil, &fs.PathError{Op: "readfile", Path: name, Err: fs.ErrNotExist}
	}
	out := make([]byte, len(data))
	copy(out, data)
	return out, nil
}

type memFile struct {
	info   memFileInfo
	reader *bytes.Reader
}

func (f *memFile) Stat() (fs.FileInfo, error) { return &f.info, nil }
func (f *memFile) Read(p []byte) (int, error)  { return f.reader.Read(p) }
func (f *memFile) Close() error                { return nil }

type memDir struct {
	entries []fs.DirEntry
	offset  int
}

func (d *memDir) Stat() (fs.FileInfo, error) {
	return &memFileInfo{name: ".", isDir: true}, nil
}
func (d *memDir) Read([]byte) (int, error) { return 0, io.EOF }
func (d *memDir) Close() error             { return nil }
func (d *memDir) ReadDir(n int) ([]fs.DirEntry, error) {
	if n <= 0 {
		rem := d.entries[d.offset:]
		d.offset = len(d.entries)
		return rem, nil
	}
	if d.offset >= len(d.entries) {
		return nil, io.EOF
	}
	end := d.offset + n
	if end > len(d.entries) {
		end = len(d.entries)
	}
	out := d.entries[d.offset:end]
	d.offset = end
	return out, nil
}

type memFileInfo struct {
	name  string
	size  int64
	isDir bool
}

func (fi *memFileInfo) Name() string { return fi.name }
func (fi *memFileInfo) Size() int64  { return fi.size }
func (fi *memFileInfo) Mode() fs.FileMode {
	if fi.isDir {
		return fs.ModeDir | 0755
	}
	return 0644
}
func (fi *memFileInfo) ModTime() time.Time { return time.Time{} }
func (fi *memFileInfo) IsDir() bool        { return fi.isDir }
func (fi *memFileInfo) Sys() any           { return nil }
func (fi *memFileInfo) Type() fs.FileMode  { return fi.Mode().Type() }
func (fi *memFileInfo) Info() (fs.FileInfo, error) {
	return fi, nil
}
