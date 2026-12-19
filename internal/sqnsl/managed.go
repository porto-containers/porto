package sqnsl

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/porto-containers/porto/internal/config"
	"github.com/porto-containers/porto/internal/process"
)

const (
	managedStartTimeout = 20 * time.Second
	managedStopTimeout  = 10 * time.Second
)

// managedDaemon is a private sqnsl process. Its HOME lives in Porto's state
// directory, so its configuration, catalog and databases never mix with an
// installation the user runs themselves.
type managedDaemon struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func (d *managedDaemon) running() bool {
	select {
	case <-d.done:
		return false
	default:
		return true
	}
}

func (d *managedDaemon) stop() error {
	if !d.running() {
		return nil
	}
	if err := process.Terminate(d.cmd); err != nil && !errors.Is(err, os.ErrProcessDone) {
		log.Printf("stop managed sql-not-so-lite: %v", err)
	}
	select {
	case <-d.done:
		return nil
	case <-time.After(managedStopTimeout):
	}
	if err := process.Kill(d.cmd); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("kill managed sql-not-so-lite: %w", err)
	}
	<-d.done
	return nil
}

func (m *Manager) managedHome() string { return filepath.Join(m.stateDir, "home") }

func (m *Manager) managedDirectory() string {
	return filepath.Join(m.managedHome(), ".sql-not-so-lite")
}

func (m *Manager) endpointPath() string { return filepath.Join(m.stateDir, "endpoint") }

// hasManagedState reports whether a managed daemon ever stored a catalog.
func (m *Manager) hasManagedState() bool {
	_, err := os.Stat(filepath.Join(m.managedDirectory(), "databases", "catalog.sqlite"))
	return err == nil
}

func (m *Manager) startManaged(ctx context.Context, binary string) (*managedDaemon, *client, error) {
	token, err := m.managedToken()
	if err != nil {
		return nil, nil, err
	}
	if err := m.stopOrphan(ctx, binary, token); err != nil {
		return nil, nil, err
	}
	httpPort, grpcPort, err := freePorts()
	if err != nil {
		return nil, nil, err
	}
	databases := filepath.Join(m.managedDirectory(), "databases")
	if err := os.MkdirAll(databases, 0o700); err != nil {
		return nil, nil, err
	}
	configuration := fmt.Sprintf("[server]\ngrpc_port = %d\nhttp_port = %d\nbind_address = \"127.0.0.1\"\nauth_token_file = %s\n\n[scanner]\nscan_root = %s\n",
		grpcPort, httpPort, strconv.Quote(m.tokenPath()), strconv.Quote(databases))
	if err := config.WriteFileAtomic(filepath.Join(m.managedDirectory(), "config.toml"), []byte(configuration), 0o600); err != nil {
		return nil, nil, fmt.Errorf("write managed sql-not-so-lite configuration: %w", err)
	}

	// The daemon outlives the request that started it and stops with Porto.
	cmd, stdout, stderr, err := process.Command(context.Background(), m.managedHome(), binary, "start")
	if err != nil {
		return nil, nil, err
	}
	cmd.Env = m.managedEnvironment()
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("start sql-not-so-lite: %w", err)
	}
	daemon := &managedDaemon{cmd: cmd, done: make(chan struct{})}
	go func() {
		streams := make(chan struct{}, 2)
		for _, stream := range []io.Reader{stdout, stderr} {
			go func() {
				if err := process.Stream(stream, func(line string) error {
					log.Printf("sqnsl: %s", line)
					return nil
				}); err != nil {
					log.Printf("read sqnsl output: %v", err)
					_, _ = io.Copy(io.Discard, stream)
				}
				streams <- struct{}{}
			}()
		}
		<-streams
		<-streams
		if err := cmd.Wait(); err != nil {
			log.Printf("managed sql-not-so-lite exited: %v", err)
		}
		close(daemon.done)
	}()

	connection := newClient("http://"+net.JoinHostPort("127.0.0.1", strconv.Itoa(httpPort)), token)
	if err := waitManaged(ctx, daemon, connection); err != nil {
		return nil, nil, errors.Join(err, daemon.stop())
	}
	if err := config.WriteFileAtomic(m.endpointPath(), []byte(connection.endpoint), 0o600); err != nil {
		return nil, nil, errors.Join(fmt.Errorf("record managed sql-not-so-lite endpoint: %w", err), daemon.stop())
	}
	return daemon, connection, nil
}

func waitManaged(ctx context.Context, daemon *managedDaemon, connection *client) error {
	deadline := time.NewTimer(managedStartTimeout)
	defer deadline.Stop()
	for {
		required, err := connection.authRequired(ctx)
		if err == nil && !required {
			return errors.New("managed sql-not-so-lite started without authentication and was stopped")
		}
		if err == nil {
			if _, err = connection.version(ctx); err == nil {
				return nil
			}
		}
		select {
		case <-daemon.done:
			return errors.New("managed sql-not-so-lite exited during startup; check the Porto daemon log")
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("managed sql-not-so-lite did not become ready: %w", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// stopOrphan stops a managed daemon left by a Porto crash. Accepting the
// private token proves the listener is ours before its PID file is trusted.
func (m *Manager) stopOrphan(ctx context.Context, binary, token string) error {
	data, err := os.ReadFile(m.endpointPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	endpoint, err := NormalizeURL(string(data))
	if err != nil || endpoint == "" {
		return os.Remove(m.endpointPath())
	}
	orphan := newClient(endpoint, token)
	if required, err := orphan.authRequired(ctx); err != nil || !required || !orphan.local() {
		return nil
	}
	if _, err := orphan.version(ctx); err != nil {
		return nil
	}
	stopContext, cancel := context.WithTimeout(ctx, managedStopTimeout)
	defer cancel()
	cmd := process.NewCommand(stopContext, m.managedHome(), binary, "stop")
	cmd.Env = m.managedEnvironment()
	if output, err := cmd.CombinedOutput(); err != nil {
		return commandError("stop previous managed sql-not-so-lite", output, err)
	}
	for {
		if _, err := orphan.version(stopContext); err != nil {
			if stopContext.Err() != nil {
				return errors.New("previous managed sql-not-so-lite did not stop")
			}
			return nil
		}
		select {
		case <-stopContext.Done():
			return errors.New("previous managed sql-not-so-lite did not stop")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// managedEnvironment drops the user's SQNSL_* overrides, which take precedence
// over the private configuration.
func (m *Manager) managedEnvironment() []string {
	environment := []string{}
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "SQNSL_") {
			environment = append(environment, entry)
		}
	}
	return process.WithEnvironment(environment, "HOME="+m.managedHome())
}

func (m *Manager) tokenPath() string { return filepath.Join(m.stateDir, "admin.token") }

func (m *Manager) managedToken() (string, error) {
	token, err := readTokenFile(m.tokenPath())
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		return token, err
	}
	value := make([]byte, 32)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	token = hex.EncodeToString(value)
	if err := config.WriteFileAtomic(m.tokenPath(), []byte(token), 0o600); err != nil {
		return "", fmt.Errorf("write managed sql-not-so-lite token: %w", err)
	}
	return token, nil
}

func readTokenFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read sql-not-so-lite token file: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" || strings.ContainsAny(token, "\r\n\x00") {
		return "", fmt.Errorf("sql-not-so-lite token file %s must contain exactly one token", path)
	}
	return token, nil
}

// freePorts holds both listeners until both ports are known to differ.
func freePorts() (int, int, error) {
	first, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, 0, err
	}
	defer first.Close()
	second, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, 0, err
	}
	defer second.Close()
	return first.Addr().(*net.TCPAddr).Port, second.Addr().(*net.TCPAddr).Port, nil
}
