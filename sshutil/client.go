package sshutil

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	scp "github.com/bramvdbogaerde/go-scp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/term"
)

// PromptFunc prompts the user for a secret (passphrase or password) without echoing.
type PromptFunc func(prompt string) (string, error)

// Config configures an SSH connection to a remote Linux VPS.
type Config struct {
	Host            string
	Port            int
	User            string
	SSHKey          string
	SSHPassword     string
	Timeout         time.Duration
	HostKeyCallback ssh.HostKeyCallback
	Prompt          PromptFunc
}

// Client wraps an active SSH connection with command execution and SCP transfer helpers.
type Client struct {
	sshClient *ssh.Client
	user      string
}

// defaultSSHKeyNames are checked in ~/.ssh when no explicit ssh_key is loaded.
var defaultSSHKeyNames = []string{"id_ed25519", "id_ecdsa", "id_rsa"}

// Connect establishes an authenticated SSH connection using explicit ssh_key,
// auto-discovered default keys (~/.ssh/id_ed25519, id_ecdsa, id_rsa), SSH agent,
// explicit password, SSH_PASSWORD env var, or an interactive terminal prompt.
func Connect(cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.Host) == "" {
		return nil, errors.New("ssh host is required")
	}
	if cfg.Port == 0 {
		cfg.Port = 22
	}
	if strings.TrimSpace(cfg.User) == "" {
		cfg.User = "root"
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 15 * time.Second
	}
	hostKeyCB := cfg.HostKeyCallback
	if hostKeyCB == nil {
		hostKeyCB = ssh.InsecureIgnoreHostKey()
	}
	promptFn := cfg.Prompt
	if promptFn == nil {
		promptFn = DefaultPrompt
	}

	homeDir, _ := os.UserHomeDir()
	authMethods, passwordTried, err := buildAuthMethods(cfg, promptFn, homeDir, os.Stderr)
	if err != nil {
		return nil, err
	}

	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	sshCfg := &ssh.ClientConfig{
		User:            cfg.User,
		Auth:            authMethods,
		HostKeyCallback: hostKeyCB,
		Timeout:         cfg.Timeout,
	}

	client, err := ssh.Dial("tcp", addr, sshCfg)
	if err != nil && !passwordTried && strings.Contains(err.Error(), "unable to authenticate") {
		// Fallback to interactive password prompt if key/agent auth failed.
		pw, pErr := promptFn(fmt.Sprintf("Key auth failed. %s@%s's SSH password: ", cfg.User, cfg.Host))
		if pErr == nil && pw != "" {
			sshCfg.Auth = passwordAuthMethods(pw)
			client, err = ssh.Dial("tcp", addr, sshCfg)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("ssh dial %s@%s: %w", cfg.User, addr, err)
	}

	return &Client{
		sshClient: client,
		user:      cfg.User,
	}, nil
}

func buildAuthMethods(cfg Config, promptFn PromptFunc, homeDir string, warn io.Writer) ([]ssh.AuthMethod, bool, error) {
	if warn == nil {
		warn = io.Discard
	}

	var authMethods []ssh.AuthMethod
	var signers []ssh.Signer

	// 1. Explicit private key authentication (with ~/ expansion and passphrase prompt support).
	// If the configured key path does not exist, warn and fall back to default keys / password auth.
	if strings.TrimSpace(cfg.SSHKey) != "" {
		keyPath, err := expandHomeWith(cfg.SSHKey, homeDir)
		if err != nil {
			return nil, false, fmt.Errorf("expand ssh_key %q: %w", cfg.SSHKey, err)
		}
		signer, err := loadPrivateKey(keyPath, promptFn)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				fmt.Fprintf(warn, "warning: ssh_key %q not found; falling back to default SSH keys / password auth\n", keyPath)
			} else {
				return nil, false, fmt.Errorf("load ssh_key %q: %w", keyPath, err)
			}
		} else {
			signers = append(signers, signer)
		}
	}

	// 2. Auto-discover standard unencrypted SSH keys in ~/.ssh when no explicit key was loaded.
	if len(signers) == 0 && homeDir != "" {
		for _, name := range defaultSSHKeyNames {
			candidate := filepath.Join(homeDir, ".ssh", name)
			keyBytes, err := os.ReadFile(candidate)
			if err != nil {
				continue
			}
			signer, err := ssh.ParsePrivateKey(keyBytes)
			if err != nil {
				continue
			}
			signers = append(signers, signer)
		}
	}

	if len(signers) > 0 {
		authMethods = append(authMethods, ssh.PublicKeys(signers...))
	}

	// 3. SSH agent if available
	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
		if conn, err := net.Dial("unix", sock); err == nil {
			authMethods = append(authMethods, ssh.PublicKeysCallback(agent.NewClient(conn).Signers))
		}
	}

	// 4. Explicit password or SSH_PASSWORD environment variable
	password := cfg.SSHPassword
	if password == "" {
		password = os.Getenv("SSH_PASSWORD")
	}
	passwordTried := false
	if password != "" {
		authMethods = append(authMethods, passwordAuthMethods(password)...)
		passwordTried = true
	} else if len(authMethods) == 0 {
		// 5. Interactive hidden prompt when neither key nor password is configured
		pw, err := promptFn(fmt.Sprintf("%s@%s's SSH password: ", cfg.User, cfg.Host))
		if err != nil {
			return nil, false, fmt.Errorf("read ssh password: %w", err)
		}
		authMethods = append(authMethods, passwordAuthMethods(pw)...)
		passwordTried = true
	}

	return authMethods, passwordTried, nil
}

func passwordAuthMethods(pw string) []ssh.AuthMethod {
	return []ssh.AuthMethod{
		ssh.Password(pw),
		ssh.KeyboardInteractive(func(user, instruction string, questions []string, echos []bool) ([]string, error) {
			answers := make([]string, len(questions))
			for i := range questions {
				answers[i] = pw
			}
			return answers, nil
		}),
	}
}

// Close closes the underlying SSH connection.
func (c *Client) Close() error {
	if c == nil || c.sshClient == nil {
		return nil
	}
	return c.sshClient.Close()
}

// User returns the SSH username used for this connection.
func (c *Client) User() string {
	return c.user
}

// Run executes a remote shell command and returns trimmed stdout.
// If the command fails, any stdout/stderr output is included in the returned error.
func (c *Client) Run(cmd string) (string, error) {
	session, err := c.sshClient.NewSession()
	if err != nil {
		return "", fmt.Errorf("new ssh session: %w", err)
	}
	defer session.Close()

	var stdout, stderr bytes.Buffer
	session.Stdout = &stdout
	session.Stderr = &stderr

	if err := session.Run(cmd); err != nil {
		outStr := strings.TrimSpace(stdout.String())
		errStr := strings.TrimSpace(stderr.String())
		detail := errStr
		if outStr != "" {
			if detail != "" {
				detail = outStr + "\n" + detail
			} else {
				detail = outStr
			}
		}
		if detail != "" {
			return outStr, fmt.Errorf("remote command failed (%w): %s", err, detail)
		}
		return outStr, fmt.Errorf("remote command failed: %w", err)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// RunStreaming executes a remote command and streams stdout and stderr to the given writers.
func (c *Client) RunStreaming(cmd string, stdout, stderr io.Writer) error {
	session, err := c.sshClient.NewSession()
	if err != nil {
		return fmt.Errorf("new ssh session: %w", err)
	}
	defer session.Close()

	session.Stdout = stdout
	session.Stderr = stderr

	if err := session.Run(cmd); err != nil {
		return fmt.Errorf("remote command failed: %w", err)
	}
	return nil
}

// UploadFile uploads a local file via SCP to /tmp, moves it to remotePath, and applies mode.
func (c *Client) UploadFile(ctx context.Context, localPath, remotePath string, mode os.FileMode) error {
	f, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("open local file %q: %w", localPath, err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat local file %q: %w", localPath, err)
	}
	if info.IsDir() {
		return fmt.Errorf("%q is a directory, expected a file", localPath)
	}

	return c.uploadReader(ctx, f, info.Size(), remotePath, mode)
}

// UploadBytes uploads an in-memory byte slice via SCP to /tmp, moves it to remotePath, and applies mode.
func (c *Client) UploadBytes(ctx context.Context, data []byte, remotePath string, mode os.FileMode) error {
	return c.uploadReader(ctx, bytes.NewReader(data), int64(len(data)), remotePath, mode)
}

func (c *Client) uploadReader(ctx context.Context, r io.Reader, size int64, remotePath string, mode os.FileMode) error {
	if ctx == nil {
		ctx = context.Background()
	}

	scpClient, err := scp.NewClientBySSH(c.sshClient)
	if err != nil {
		return fmt.Errorf("create scp client: %w", err)
	}
	defer scpClient.Close()

	tmpPath := fmt.Sprintf("/tmp/vpsdeploy-%s-%s", randomHex(6), path.Base(remotePath))
	if err := scpClient.Copy(ctx, r, tmpPath, "0644", size); err != nil {
		return fmt.Errorf("scp upload to %q: %w", tmpPath, err)
	}

	modeStr := fmt.Sprintf("%04o", mode.Perm())
	remoteDir := path.Dir(remotePath)
	moveCmd := SudoWrap(c.user, fmt.Sprintf(
		"mkdir -p %s && mv %s %s && chmod %s %s",
		ShellQuote(remoteDir),
		ShellQuote(tmpPath),
		ShellQuote(remotePath),
		modeStr,
		ShellQuote(remotePath),
	))
	if _, err := c.Run(moveCmd); err != nil {
		_, _ = c.Run("rm -f " + ShellQuote(tmpPath))
		return fmt.Errorf("install uploaded file to %q: %w", remotePath, err)
	}
	return nil
}

// UploadDir recursively uploads a local directory's contents into remoteDir via SCP.
func (c *Client) UploadDir(ctx context.Context, localDir, remoteDir string) error {
	info, err := os.Stat(localDir)
	if err != nil {
		return fmt.Errorf("stat local directory %q: %w", localDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%q is not a directory", localDir)
	}

	if _, err := c.Run(SudoWrap(c.user, "mkdir -p "+ShellQuote(remoteDir))); err != nil {
		return fmt.Errorf("create remote directory %q: %w", remoteDir, err)
	}

	return filepath.WalkDir(localDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(localDir, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		targetPath := path.Join(remoteDir, filepath.ToSlash(rel))
		if d.IsDir() {
			_, err := c.Run(SudoWrap(c.user, "mkdir -p "+ShellQuote(targetPath)))
			return err
		}
		return c.UploadFile(ctx, p, targetPath, 0644)
	})
}

// SudoWrap prefixes cmd with sudo -n / sudo when the SSH user is not root.
func SudoWrap(user, cmd string) string {
	if strings.TrimSpace(user) == "" || user == "root" {
		return cmd
	}
	return "sudo sh -c " + ShellQuote(cmd)
}

// ShellQuote safely single-quotes a string for POSIX sh.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

// ExpandHome expands a leading ~/ to the current user's home directory.
func ExpandHome(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, "~\\") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return expandHomeWith(p, home)
	}
	return p, nil
}

func expandHomeWith(p, home string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, "~\\") {
		if home == "" {
			var err error
			home, err = os.UserHomeDir()
			if err != nil {
				return "", err
			}
		}
		if p == "~" {
			return home, nil
		}
		return filepath.Join(home, p[2:]), nil
	}
	return p, nil
}

// DefaultPrompt reads a line from stdin with terminal echo disabled.
func DefaultPrompt(prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		b, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
	var line string
	_, err := fmt.Scanln(&line)
	return line, err
}

func loadPrivateKey(path string, promptFn PromptFunc) (ssh.Signer, error) {
	keyBytes, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.ParsePrivateKey(keyBytes)
	if err == nil {
		return signer, nil
	}
	var passErr *ssh.PassphraseMissingError
	if errors.As(err, &passErr) {
		passphrase, pErr := promptFn(fmt.Sprintf("Enter passphrase for SSH key %s: ", path))
		if pErr != nil {
			return nil, pErr
		}
		return ssh.ParsePrivateKeyWithPassphrase(keyBytes, []byte(passphrase))
	}
	return nil, err
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b)
}
