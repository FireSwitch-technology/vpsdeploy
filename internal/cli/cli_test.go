package cli

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseInterleaved(t *testing.T) {
	fs := flag.NewFlagSet("deploy", flag.ContinueOnError)
	build := fs.Bool("build", false, "")
	cfg := fs.String("config", ".deploy.yml", "")

	pos, err := parseInterleaved(fs, []string{"production", "--build", "--config", "custom.yml"})
	if err != nil {
		t.Fatalf("parseInterleaved failed: %v", err)
	}
	if !*build || *cfg != "custom.yml" {
		t.Fatalf("unexpected flags: build=%v config=%q", *build, *cfg)
	}
	if len(pos) != 1 || pos[0] != "production" {
		t.Fatalf("unexpected positional args: %v", pos)
	}
}

func TestRunInit(t *testing.T) {
	dir := t.TempDir()
	origDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origDir) }()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	if err := Run([]string{"init"}, &out, &errOut); err != nil {
		t.Fatalf("run init failed: %v", err)
	}

	for _, name := range []string{".deploy.yml", ".env.production.example"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("expected %s to exist: %v", name, err)
		}
		if len(data) == 0 {
			t.Fatalf("expected %s to be non-empty", name)
		}
	}

	// Second run without --force should fail cleanly.
	if err := Run([]string{"init"}, &out, &errOut); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected already exists error on second init, got %v", err)
	}
}

func TestParseInterleaved_NegativeNumberPositional(t *testing.T) {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	target := fs.String("target", "", "")

	pos, err := parseInterleaved(fs, []string{"force", "-1", "--target", "development"})
	if err != nil {
		t.Fatalf("parseInterleaved failed: %v", err)
	}
	if *target != "development" {
		t.Fatalf("target = %q, want development", *target)
	}
	if len(pos) != 2 || pos[0] != "force" || pos[1] != "-1" {
		t.Fatalf("pos = %v, want [force -1]", pos)
	}
}

func TestRunMigrate_ForceArgValidation(t *testing.T) {
	var out, errOut bytes.Buffer
	if err := Run([]string{"migrate", "force"}, &out, &errOut); err == nil || !strings.Contains(err.Error(), "usage: vpsdeploy migrate force") {
		t.Fatalf("expected usage error when version omitted, got %v", err)
	}
	if err := Run([]string{"migrate", "force", "abc"}, &out, &errOut); err == nil || !strings.Contains(err.Error(), "invalid force version") {
		t.Fatalf("expected invalid force version error, got %v", err)
	}
}
