package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/bazeltest"
)

func skipSlowCmdGCTest(t *testing.T, reason string) {
	t.Helper()
	if testing.Short() || strings.TrimSpace(os.Getenv("GC_FAST_UNIT")) != "0" {
		if strings.TrimSpace(os.Getenv("GC_FAST_UNIT")) == "" && !strings.Contains(reason, "test-cmd-gc-process") {
			reason += "; set GC_FAST_UNIT=0 or run make test-cmd-gc-process for full process coverage"
		}
		t.Skip(reason)
	}
}

// sanitizedBaseEnv returns os.Environ() with every GC_*/BEADS_* entry
// filtered out, followed by the given extras. Use this to build the
// `Env` for any exec.Cmd that runs the real gc-beads-bd lifecycle script
// or gc subcommands — inheriting os.Environ() raw lets GC_CITY_RUNTIME_DIR,
// GC_PACK_STATE_DIR, GC_DOLT_STATE_FILE, and friends point the child at
// the user's real registered city instead of the test's t.TempDir(),
// which silently overwrites user state on every run.
// Regression for gastownhall/gascity#938.
func sanitizedBaseEnv(extra ...string) []string {
	// Re-exec'd helper binaries must not inherit the bazel test-runner state
	// the parent owns: with the shard filter the go test runner would assign
	// the helper test to a different shard than the one requesting it and
	// exit with "no tests to run", surfacing as a readiness-pipe EOF in the
	// parent (#6638); with the coverage output path concurrent helpers would
	// clobber the parent's profile.
	base := bazeltest.HelperProcessEnv(os.Environ())
	filtered := make([]string, 0, len(base))
	for _, kv := range base {
		if strings.HasPrefix(kv, "GC_") || strings.HasPrefix(kv, "BEADS_") {
			continue
		}
		filtered = append(filtered, kv)
	}
	filtered = append(filtered,
		managedDoltTestModeEnv+"=1",
		managedDoltTestParentPIDEnv+"="+strconv.Itoa(os.Getpid()),
	)
	return append(filtered, extra...)
}

// writeTestScript creates a shell script that exits with the given code.
// If stderrMsg is non-empty, the script writes it to stderr before exiting.
func writeTestScript(t *testing.T, _ string, exitCode int, stderrMsg string) string {
	t.Helper()
	content := "#!/bin/sh\n"
	if stderrMsg != "" {
		content += "echo '" + stderrMsg + "' >&2\n"
	}
	content += "exit " + itoa(exitCode) + "\n"
	return writeNamedTestScript(t, "test-beads.sh", content)
}

func writeNamedTestScript(t *testing.T, name, content string) string {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, name)
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

func writeManagedBdTestScript(t *testing.T, content string) string {
	t.Helper()
	return writeNamedTestScript(t, "gc-beads-bd.sh", content)
}

func itoa(n int) string {
	return []string{"0", "1", "2"}[n]
}

func listenOnRandomPort(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	return ln
}

func reserveRandomTCPPort(t *testing.T) int {
	t.Helper()
	ln := listenOnRandomPort(t)
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func startTCPListenerProcess(t *testing.T, port int) *exec.Cmd {
	t.Helper()
	cmd, _ := startOwnedTCPListenerProcess(t, port, "")
	return cmd
}

// startTCPListenerProcessOnFreePort starts the emulated listener on a port
// the listener itself picks, so no other process can take the port between
// choosing it and binding it. It returns the process and that port.
func startTCPListenerProcessOnFreePort(t *testing.T) (*exec.Cmd, int) {
	t.Helper()
	return startOwnedTCPListenerProcess(t, 0, "")
}

// tcpListenerScript binds 127.0.0.1:<argv[1]> (0 = any free port), changes
// into argv[2] when it is not empty, and prints the bound port on stdout
// once it is listening. That line is the readiness signal: it proves the
// listener process itself owns the port. Dialling the port could not prove
// that, because a stranger that took a reserved port also answers a dial.
const tcpListenerScript = `
import os
import signal
import socket
import sys
import time
port = int(sys.argv[1])
if sys.argv[2]:
    os.chdir(sys.argv[2])
sock = socket.socket()
sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
sock.bind(("127.0.0.1", port))
sock.listen(5)
def _stop(*_args):
    raise SystemExit(0)
signal.signal(signal.SIGTERM, _stop)
signal.signal(signal.SIGINT, _stop)
print(sock.getsockname()[1], flush=True)
while True:
    time.sleep(1)
`

const tcpListenerReadyTimeout = 5 * time.Second

// startOwnedTCPListenerProcess starts a python listener on port (0 = free
// port) in dir ("" = inherit) and returns once that process reports the
// port it bound. If the process exits first (for example because another
// process holds the port), the test fails with the listener's own stderr.
func startOwnedTCPListenerProcess(t *testing.T, port int, dir string) (*exec.Cmd, int) {
	t.Helper()
	skipSlowCmdGCTest(t, "spawns a TCP listener process to emulate managed dolt; run make test-cmd-gc-process for full coverage")
	cmd, bound, err := launchOwnedTCPListener(port, dir, tcpListenerReadyTimeout)
	if cmd != nil {
		t.Cleanup(func() {
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			_ = cmd.Wait()
		})
	}
	if err != nil {
		t.Fatalf("%v", err)
		return nil, 0
	}
	return cmd, bound
}

// launchOwnedTCPListener does the work of startOwnedTCPListenerProcess
// without a *testing.T, so the failure path can be tested. On error the
// process (if it started) has already been killed and reaped.
func launchOwnedTCPListener(port int, dir string, timeout time.Duration) (*exec.Cmd, int, error) {
	if dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, 0, fmt.Errorf("MkdirAll(%s): %w", dir, err)
		}
	}
	cmd := exec.Command("python3", "-c", tcpListenerScript, strconv.Itoa(port), dir)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, 0, fmt.Errorf("listener stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, 0, fmt.Errorf("start listener process: %w", err)
	}
	bound, readErr := readListenerBoundPort(stdout, timeout)
	if readErr == nil && port != 0 && bound != port {
		readErr = fmt.Errorf("listener reported port %d, want %d", bound, port)
	}
	if readErr != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return cmd, 0, errors.New(listenerNotReadyMessage(port, dir, readErr, stderr.String()))
	}
	return cmd, bound, nil
}

// readListenerBoundPort reads the one line the listener prints once it is
// listening and parses it as the bound port.
func readListenerBoundPort(stdout io.Reader, timeout time.Duration) (int, error) {
	type result struct {
		port int
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		line, err := bufio.NewReader(stdout).ReadString('\n')
		if err != nil {
			ch <- result{err: fmt.Errorf("listener exited before it reported a bound port: %w", err)}
			return
		}
		p, err := strconv.Atoi(strings.TrimSpace(line))
		if err != nil {
			ch <- result{err: fmt.Errorf("listener readiness line %q is not a port: %w", strings.TrimSpace(line), err)}
			return
		}
		ch <- result{port: p}
	}()
	select {
	case r := <-ch:
		return r.port, r.err
	case <-time.After(timeout):
		return 0, fmt.Errorf("listener did not report a bound port within %s", timeout)
	}
}

func listenerNotReadyMessage(port int, dir string, readErr error, stderr string) string {
	where := ""
	if dir != "" {
		where = " in " + dir
	}
	what := "a free port"
	if port != 0 {
		what = fmt.Sprintf("port %d (another process may have taken it after reserveRandomTCPPort closed it)", port)
	}
	return fmt.Sprintf("listener process%s did not bind %s: %v; listener stderr: %s", where, what, readErr, strings.TrimSpace(stderr))
}

func writeDoltState(cityPath string, state doltRuntimeState) error {
	stateDir := filepath.Join(cityPath, ".gc", "runtime", "packs", "dolt")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return err
	}
	data := fmt.Sprintf(`{"running":%t,"pid":%d,"port":%d,"data_dir":%q,"started_at":%q}`,
		state.Running, state.PID, state.Port, state.DataDir, state.StartedAt)
	return os.WriteFile(filepath.Join(stateDir, "dolt-state.json"), []byte(data), 0o644)
}

// A listener whose port another process already holds must fail with that
// reason and its own stderr, not report ready because the stranger answers
// a dial (ga-2rh8sc).
func TestOwnedTCPListenerFailsWithReasonWhenPortIsTaken(t *testing.T) {
	skipSlowCmdGCTest(t, "spawns a TCP listener process; run make test-cmd-gc-process for full coverage")
	stranger := listenOnRandomPort(t)
	defer func() { _ = stranger.Close() }()
	port := stranger.Addr().(*net.TCPAddr).Port

	cmd, bound, err := launchOwnedTCPListener(port, "", 5*time.Second)
	if err == nil {
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		t.Fatalf("launchOwnedTCPListener on a held port succeeded (bound %d); want a bind failure", bound)
	}
	if cmd != nil && cmd.ProcessState == nil {
		t.Fatalf("listener process was not reaped after the failure")
	}
	msg := err.Error()
	for _, want := range []string{
		"did not bind port " + strconv.Itoa(port),
		"another process may have taken it",
		"exited before it reported a bound port",
		"in use",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
}

func TestOwnedTCPListenerOnFreePortReportsTheBoundPort(t *testing.T) {
	cmd, port := startTCPListenerProcessOnFreePort(t)
	if cmd == nil || port <= 0 {
		t.Fatalf("startTCPListenerProcessOnFreePort = (%v, %d), want a process and a port", cmd, port)
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
	if err != nil {
		t.Fatalf("dial reported port %d: %v", port, err)
	}
	_ = conn.Close()
}
