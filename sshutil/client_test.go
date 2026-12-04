package sshutil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestShellQuoteAndSudoWrap(t *testing.T) {
	if got := ShellQuote("a'b"); got != `'a'"'"'b'` {
		t.Errorf("ShellQuote = %q", got)
	}
	if got := SudoWrap("root", "systemctl restart app"); got != "systemctl restart app" {
		t.Errorf("SudoWrap root = %q", got)
	}
	if got := SudoWrap("deploy", "systemctl restart app"); got != "sudo sh -c 'systemctl restart app'" {
		t.Errorf("SudoWrap non-root = %q", got)
	}
}

func TestExpandHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip(err)
	}
	got, err := ExpandHome("~/.ssh/id_ed25519")
	if err != nil {
		t.Fatalf("ExpandHome failed: %v", err)
	}
	want := filepath.Join(home, ".ssh", "id_ed25519")
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
