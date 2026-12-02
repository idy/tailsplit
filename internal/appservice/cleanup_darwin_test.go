package appservice

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/idy/tailsplit"
)

func TestMacServiceRecoversFromStuckSessionCleanup(t *testing.T) {
	if os.Getenv("TAILSPLIT_TEST_CLEANUP_PROCESS") != "" {
		runCleanupFixture(t)
		return
	}
	directory, err := os.MkdirTemp("/tmp", "tailsplit-cleanup-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	base := filepath.Join(directory, "state")
	path := filepath.Join(directory, "socket")
	expectedUID := strconv.Itoa(os.Getuid())
	config := &tailsplit.Config{}
	saved := []byte("existing device state")
	state := filepath.Join(runtimeDirectory(base, os.Getuid()), "tailscale", "tailscaled.state")

	start := func(mode string) (*exec.Cmd, <-chan error) {
		t.Helper()
		command := exec.Command(os.Args[0], "-test.run=^TestMacServiceRecoversFromStuckSessionCleanup$")
		command.Env = append(os.Environ(), "TAILSPLIT_TEST_CLEANUP_PROCESS="+mode, "TAILSPLIT_TEST_CLEANUP_DIR="+directory)
		log, err := os.Create(filepath.Join(directory, mode+".log"))
		if err != nil {
			t.Fatal(err)
		}
		defer log.Close()
		command.Stdout, command.Stderr = log, log
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = command.Process.Kill() })
		done := make(chan error, 1)
		go func() { done <- command.Wait() }()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := probe(t.Context(), path, expectedUID); err == nil {
				return command, done
			}
			select {
			case err := <-done:
				data, _ := os.ReadFile(log.Name())
				t.Fatalf("helper exited before listening: %v\n%s", err, data)
			case <-time.After(10 * time.Millisecond):
			}
		}
		t.Fatal("helper did not become ready")
		return nil, nil
	}
	assertEvent := func(events *json.Decoder, expected string) {
		t.Helper()
		var event map[string]string
		if err := events.Decode(&event); err != nil || event["event"] != expected {
			t.Fatalf("expected %s, got %v (%v)", expected, event, err)
		}
	}
	_, stuck := start("stuck")
	connection, events := session(t, path, Request{Protocol: Protocol, Op: "start", Config: config,
		Files: Files{TailscaleState: saved}})
	defer connection.Close()
	assertEvent(events, "ready")
	assertSavedStateLocked(t, base)
	time.Sleep(2 * cleanupFixtureTimeout)
	if _, err := probe(t.Context(), path, expectedUID); err != nil {
		t.Fatal("a live session expired before its client disconnected", err)
	}
	_ = connection.Close()
	select {
	case err := <-stuck:
		var exit *exec.ExitError
		log, _ := os.ReadFile(filepath.Join(directory, "stuck.log"))
		if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(log), "start session failed to stop") {
			t.Fatalf("expected the canceled session to time out: %v\n%s", err, log)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled session kept the helper running")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	replacement, _ := start("healthy")
	for range 2 {
		current, events := session(t, path, Request{Protocol: Protocol, Op: "start", Config: config})
		defer current.Close()
		_ = current.SetDeadline(time.Now().Add(5 * time.Second))
		assertEvent(events, "ready")
		if _, err := io.WriteString(current, "s"); err != nil {
			t.Fatal(err)
		}
		assertEvent(events, "stopped")
		if _, err := io.Copy(io.Discard, current); err != nil {
			t.Fatal("healthy session did not finish", err)
		}
	}
	time.Sleep(2 * cleanupFixtureTimeout)
	if _, err := probe(t.Context(), path, expectedUID); err != nil {
		t.Fatalf("replacement helper %d stopped during ordinary cleanup: %v", replacement.Process.Pid, err)
	}
	if data, err := os.ReadFile(state); err != nil || string(data) != string(saved) {
		t.Fatal("recovery did not preserve saved device state", err)
	}
}

const cleanupFixtureTimeout = 300 * time.Millisecond

func runCleanupFixture(t *testing.T) {
	directory := os.Getenv("TAILSPLIT_TEST_CLEANUP_DIR")
	listener, err := net.Listen("unix", filepath.Join(directory, "socket"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	run := func(ctx context.Context, _ tailsplit.Config, output io.Writer) error {
		if _, err := io.WriteString(output, "{\"event\":\"ready\"}\n"); err != nil {
			return err
		}
		<-ctx.Done()
		if os.Getenv("TAILSPLIT_TEST_CLEANUP_PROCESS") == "stuck" {
			select {}
		}
		return nil
	}
	server := &Server{UID: os.Getuid(), Base: filepath.Join(directory, "state"), BuildID: "fixture",
		Run: run, Logout: run, cleanupTimeout: cleanupFixtureTimeout}
	if err := server.Serve(t.Context(), listener); err != nil {
		t.Fatal(err)
	}
}
