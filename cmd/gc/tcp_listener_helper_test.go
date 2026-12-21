package main

import (
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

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
