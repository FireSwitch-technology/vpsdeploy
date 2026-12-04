package sshutil

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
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

func writeTestEd25519Key(t *testing.T, path string, passphrase string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	var block *pem.Block
	if passphrase != "" {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte(passphrase))
	} else {
		block, err = ssh.MarshalPrivateKey(priv, "")
	}
	if err != nil {
		t.Fatalf("marshal private key: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatalf("mkdir .ssh: %v", err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0600); err != nil {
		t.Fatalf("write key: %v", err)
	}
}

func TestBuildAuthMethods_AutoDiscoverDefaultKey(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Setenv("SSH_PASSWORD", "")

	home := t.TempDir()
	writeTestEd25519Key(t, filepath.Join(home, ".ssh", "id_ed25519"), "")

	promptCalled := false
	prompt := func(string) (string, error) {
		promptCalled = true
		return "secret", nil
	}

	var warn bytes.Buffer
	methods, passwordTried, err := buildAuthMethods(Config{
		Host: "example.com",
		User: "root",
	}, prompt, home, &warn)
	if err != nil {
		t.Fatalf("buildAuthMethods failed: %v", err)
	}
	if len(methods) != 1 {
		t.Fatalf("expected 1 publickey auth method, got %d", len(methods))
	}
	if passwordTried {
		t.Errorf("expected passwordTried=false when auto-discovered key is used")
	}
	if promptCalled {
		t.Errorf("expected prompt not to be called when default key exists")
	}
	if warn.Len() != 0 {
		t.Errorf("unexpected warning: %q", warn.String())
	}
}

func TestBuildAuthMethods_MissingExplicitKeyFallsBackToDefaultKey(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Setenv("SSH_PASSWORD", "")

	home := t.TempDir()
	writeTestEd25519Key(t, filepath.Join(home, ".ssh", "id_ed25519"), "")

	promptCalled := false
	prompt := func(string) (string, error) {
		promptCalled = true
		return "secret", nil
	}

	var warn bytes.Buffer
	methods, passwordTried, err := buildAuthMethods(Config{
		Host:   "example.com",
		User:   "root",
		SSHKey: "~/.ssh/id_rsa", // does not exist
	}, prompt, home, &warn)
	if err != nil {
		t.Fatalf("buildAuthMethods failed: %v", err)
	}
	if len(methods) != 1 {
		t.Fatalf("expected 1 fallback publickey method, got %d", len(methods))
	}
	if passwordTried {
		t.Errorf("expected passwordTried=false when falling back to default key")
	}
	if promptCalled {
		t.Errorf("expected prompt not to be called when default key exists")
	}
	if !strings.Contains(warn.String(), "not found") {
		t.Errorf("expected missing key warning, got %q", warn.String())
	}
}

func TestBuildAuthMethods_MissingExplicitKeyFallsBackToPrompt(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Setenv("SSH_PASSWORD", "")

	home := t.TempDir() // empty .ssh directory

	promptCalled := false
	prompt := func(string) (string, error) {
		promptCalled = true
		return "secret", nil
	}

	var warn bytes.Buffer
	methods, passwordTried, err := buildAuthMethods(Config{
		Host:   "example.com",
		User:   "root",
		SSHKey: "~/.ssh/id_rsa",
	}, prompt, home, &warn)
	if err != nil {
		t.Fatalf("buildAuthMethods failed: %v", err)
	}
	if !promptCalled {
		t.Fatalf("expected interactive password prompt when no keys exist")
	}
	if !passwordTried {
		t.Errorf("expected passwordTried=true after password prompt")
	}
	if len(methods) != 2 {
		t.Fatalf("expected 2 password auth methods (password + keyboard-interactive), got %d", len(methods))
	}
	if !strings.Contains(warn.String(), "not found") {
		t.Errorf("expected missing key warning, got %q", warn.String())
	}
}

func TestBuildAuthMethods_ExplicitEncryptedKeyPromptsForPassphrase(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Setenv("SSH_PASSWORD", "")

	home := t.TempDir()
	writeTestEd25519Key(t, filepath.Join(home, ".ssh", "custom_key"), "my-passphrase")

	promptCalled := false
	prompt := func(p string) (string, error) {
		promptCalled = true
		if !strings.Contains(p, "passphrase") {
			t.Errorf("expected passphrase prompt, got %q", p)
		}
		return "my-passphrase", nil
	}

	var warn bytes.Buffer
	methods, passwordTried, err := buildAuthMethods(Config{
		Host:   "example.com",
		User:   "root",
		SSHKey: "~/.ssh/custom_key",
	}, prompt, home, &warn)
	if err != nil {
		t.Fatalf("buildAuthMethods failed: %v", err)
	}
	if !promptCalled {
		t.Fatalf("expected passphrase prompt for explicit encrypted key")
	}
	if passwordTried {
		t.Errorf("expected passwordTried=false for encrypted key auth")
	}
	if len(methods) != 1 {
		t.Fatalf("expected 1 publickey auth method, got %d", len(methods))
	}
}

func TestBuildAuthMethods_InvalidExplicitKeyReturnsError(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Setenv("SSH_PASSWORD", "")

	home := t.TempDir()
	badKey := filepath.Join(home, ".ssh", "bad_key")
	if err := os.MkdirAll(filepath.Dir(badKey), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badKey, []byte("not-a-valid-private-key"), 0600); err != nil {
		t.Fatal(err)
	}

	_, _, err := buildAuthMethods(Config{
		Host:   "example.com",
		User:   "root",
		SSHKey: "~/.ssh/bad_key",
	}, func(string) (string, error) { return "", nil }, home, &bytes.Buffer{})
	if err == nil {
		t.Fatalf("expected error for malformed explicit ssh_key, got nil")
	}
}
