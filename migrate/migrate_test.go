package migrate

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/golang-migrate/migrate/v4/source/iofs"
)

func TestAdaptFS_PlainAndExplicitMigrations(t *testing.T) {
	src := fstest.MapFS{
		"001_init.sql":       {Data: []byte("CREATE TABLE items (id INT);")},
		"002_users.up.sql":   {Data: []byte("CREATE TABLE users (id INT);")},
		"002_users.down.sql": {Data: []byte("DROP TABLE users;")},
		"README.md":          {Data: []byte("ignore non-sql")},
	}

	adapted, infos, err := AdaptFS(src)
	if err != nil {
		t.Fatalf("AdaptFS failed: %v", err)
	}

	if err := fstest.TestFS(adapted, "001_init.up.sql", "001_init.down.sql", "002_users.up.sql", "002_users.down.sql"); err != nil {
		t.Fatalf("fstest.TestFS failed: %v", err)
	}

	if len(infos) != 2 {
		t.Fatalf("expected 2 migration infos, got %d", len(infos))
	}
	if infos[0].Version != 1 || infos[0].Name != "init" || !infos[0].HasUp || !infos[0].HasDown {
		t.Errorf("unexpected info[0]: %+v", infos[0])
	}
	if infos[1].Version != 2 || infos[1].Name != "users" || !infos[1].HasUp || !infos[1].HasDown {
		t.Errorf("unexpected info[1]: %+v", infos[1])
	}

	// Verify golang-migrate iofs source driver can enumerate and read both migrations.
	drv, err := iofs.New(adapted, ".")
	if err != nil {
		t.Fatalf("iofs.New failed: %v", err)
	}
	defer drv.Close()

	v1, err := drv.First()
	if err != nil || v1 != 1 {
		t.Fatalf("First() = (%d, %v), want (1, nil)", v1, err)
	}
	upR, _, err := drv.ReadUp(1)
	if err != nil {
		t.Fatalf("ReadUp(1) failed: %v", err)
	}
	upBytes, _ := io.ReadAll(upR)
	upR.Close()
	if !strings.Contains(string(upBytes), "CREATE TABLE items") {
		t.Errorf("unexpected 001 up content: %q", string(upBytes))
	}

	downR, _, err := drv.ReadDown(1)
	if err != nil {
		t.Fatalf("ReadDown(1) failed: %v", err)
	}
	downBytes, _ := io.ReadAll(downR)
	downR.Close()
	if !strings.Contains(string(downBytes), "no-op down migration") {
		t.Errorf("unexpected 001 down content: %q", string(downBytes))
	}

	v2, err := drv.Next(v1)
	if err != nil || v2 != 2 {
		t.Fatalf("Next(1) = (%d, %v), want (2, nil)", v2, err)
	}
}

func TestResolveDatabaseURL(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	content := "DB_HOST=127.0.0.1\nDB_PORT=5433\nDB_USER=app\nDB_PASSWORD=p@ss:word!\nDB_NAME=app_db\nDB_SSLMODE=require\n"
	if err := os.WriteFile(envPath, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	got, err := ResolveDatabaseURL(envPath, "")
	if err != nil {
		t.Fatalf("ResolveDatabaseURL failed: %v", err)
	}
	want := "postgres://app:p%40ss%3Aword%21@127.0.0.1:5433/app_db?sslmode=require"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	// Explicit DATABASE_URL in .env takes precedence over DB_* vars.
	envURLPath := filepath.Join(dir, ".env.url")
	if err := os.WriteFile(envURLPath, []byte("DATABASE_URL=postgres://u:p@db:5432/live\nDB_NAME=ignored\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gotURL, err := ResolveDatabaseURL(envURLPath, "")
	if err != nil {
		t.Fatalf("ResolveDatabaseURL with DATABASE_URL failed: %v", err)
	}
	if gotURL != "postgres://u:p@db:5432/live" {
		t.Fatalf("got %q", gotURL)
	}
}
