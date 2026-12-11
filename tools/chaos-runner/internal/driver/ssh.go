package driver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/inventory"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// SSHExec executes commands and dials host-local sockets over an authenticated SSH connection.
type SSHExec struct {
	cfg inventory.ConnectionConfig

	mu     sync.Mutex
	client *ssh.Client
	osName string
}

// NewSSHExec creates an SSHExec driver for a host connection config.
func NewSSHExec(cfg inventory.ConnectionConfig) *SSHExec {
	return &SSHExec{cfg: cfg}
}

func (s *SSHExec) ensureClient() (*ssh.Client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client != nil {
		return s.client, nil
	}

	knownHostsPath := expandHome(s.cfg.KnownHosts)
	hostKeyCallback, err := knownhosts.New(knownHostsPath)
	if err != nil {
		return nil, fmt.Errorf("load known_hosts %s: %w", knownHostsPath, err)
	}

	var authMethods []ssh.AuthMethod
	if s.cfg.IdentityFile != "" {
		keyPath := expandHome(s.cfg.IdentityFile)
		keyBytes, err := os.ReadFile(keyPath)
		if err != nil {
			return nil, fmt.Errorf("read ssh identity %s: %w", keyPath, err)
		}
		signer, err := ssh.ParsePrivateKey(keyBytes)
		if err != nil {
			return nil, fmt.Errorf("parse ssh identity %s: %w", keyPath, err)
		}
		authMethods = append(authMethods, ssh.PublicKeys(signer))
	}
	if len(authMethods) == 0 {
		return nil, fmt.Errorf("ssh connection to %s has no usable authentication method", s.cfg.Address)
	}

	addr := s.cfg.Address
	if !strings.Contains(addr, ":") {
		addr += ":22"
	}
	client, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            s.cfg.User,
		Auth:            authMethods,
		HostKeyCallback: hostKeyCallback,
		Timeout:         10 * time.Second,
	})
	if err != nil {
		return nil, fmt.Errorf("ssh dial %s: %w", addr, err)
	}
	s.client = client
	return client, nil
}

// OS returns the remote OS name (probed lazily via uname -s).
func (s *SSHExec) OS() string {
	s.mu.Lock()
	cached := s.osName
	s.mu.Unlock()
	if cached != "" {
		return cached
	}
	res, err := s.Run(context.Background(), Command{Argv: []string{"uname", "-s"}})
	if err != nil {
		return "linux"
	}
	name := strings.ToLower(strings.TrimSpace(res.Stdout))
	if name == "" {
		name = "linux"
	}
	s.mu.Lock()
	s.osName = name
	s.mu.Unlock()
	return name
}

// Close terminates the underlying SSH connection if open.
func (s *SSHExec) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client != nil {
		err := s.client.Close()
		s.client = nil
		return err
	}
	return nil
}

// DialContext opens a TCP connection from the remote host (e.g. to 127.0.0.1:19091).
func (s *SSHExec) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	client, err := s.ensureClient()
	if err != nil {
		return nil, err
	}
	return client.DialContext(ctx, network, addr)
}

// Run executes c on the remote host over an SSH session.
func (s *SSHExec) Run(ctx context.Context, c Command) (Result, error) {
	if len(c.Argv) == 0 {
		return Result{}, errors.New("empty command argv")
	}
	client, err := s.ensureClient()
	if err != nil {
		return Result{ExitCode: -1}, err
	}
	sess, err := client.NewSession()
	if err != nil {
		// Reconnect once in case the cached connection dropped.
		_ = s.Close()
		client, err = s.ensureClient()
		if err != nil {
			return Result{ExitCode: -1}, err
		}
		sess, err = client.NewSession()
		if err != nil {
			return Result{ExitCode: -1}, err
		}
	}
	defer sess.Close()

	var stdout, stderr bytes.Buffer
	sess.Stdout = &stdout
	sess.Stderr = &stderr
	if c.Stdin != "" {
		sess.Stdin = strings.NewReader(c.Stdin)
	}

	cmdLine := buildRemoteShellCmd(c)
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		done <- sess.Run(cmdLine)
	}()

	select {
	case <-ctx.Done():
		_ = sess.Signal(ssh.SIGTERM)
		_ = sess.Close()
		return Result{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: -1, Duration: time.Since(start)}, ctx.Err()
	case err := <-done:
		res := Result{
			Stdout:   stdout.String(),
			Stderr:   stderr.String(),
			Duration: time.Since(start),
		}
		if err != nil {
			var exitErr *ssh.ExitError
			if errors.As(err, &exitErr) {
				res.ExitCode = exitErr.ExitStatus()
			} else {
				res.ExitCode = -1
			}
			return res, fmt.Errorf("ssh exec %s (exit=%d): %w: %s", strings.Join(c.Argv, " "), res.ExitCode, err, strings.TrimSpace(res.Stderr))
		}
		return res, nil
	}
}

// Spawn starts a detached remote process via nohup setsid and returns its PID.
func (s *SSHExec) Spawn(ctx context.Context, c Command) (string, error) {
	if len(c.Argv) == 0 {
		return "", errors.New("empty command argv")
	}
	inner := buildRemoteShellCmd(c)
	spawnCmd := fmt.Sprintf("nohup setsid %s >/dev/null 2>&1 </dev/null & echo $!", inner)
	res, err := s.Run(ctx, Command{Argv: []string{"sh", "-c", spawnCmd}})
	if err != nil {
		return "", fmt.Errorf("ssh spawn: %w", err)
	}
	pid := strings.TrimSpace(res.Stdout)
	if pid == "" {
		return "", errors.New("ssh spawn returned empty pid")
	}
	return pid, nil
}

// Kill terminates a detached remote PID.
func (s *SSHExec) Kill(ctx context.Context, pid string) error {
	pid = strings.TrimSpace(pid)
	if pid == "" {
		return nil
	}
	cmd := fmt.Sprintf("kill -TERM -%s 2>/dev/null || kill -TERM %s 2>/dev/null || true", shellQuote(pid), shellQuote(pid))
	_, err := s.Run(ctx, Command{Argv: []string{"sh", "-c", cmd}})
	return err
}

func buildRemoteShellCmd(c Command) string {
	var parts []string
	if c.Dir != "" {
		parts = append(parts, "cd "+shellQuote(c.Dir)+" &&")
	}
	for k, v := range c.Env {
		parts = append(parts, fmt.Sprintf("%s=%s", k, shellQuote(v)))
	}
	for _, arg := range c.Argv {
		parts = append(parts, shellQuote(arg))
	}
	return strings.Join(parts, " ")
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func expandHome(p string) string {
	if p == "" || p[0] != '~' {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		return filepath.Join(home, p[2:])
	}
	return p
}
