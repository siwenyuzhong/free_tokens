package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// TestStopNothingSpawned: Stop without a spawned serve must be a silent
// no-op and safe to call repeatedly (probe-succeeded setups never spawned).
func TestStopNothingSpawned(t *testing.T) {
	p := NewFreeCodeBridge(FreeCodeBridgeConfig{ID: "test"})
	p.Stop()
	p.Stop()
}

// TestStopKillsSpawnedChild: Stop terminates a child we spawned, returns,
// and the child is actually gone and reaped afterwards.
func TestStopKillsSpawnedChild(t *testing.T) {
	p := NewFreeCodeBridge(FreeCodeBridgeConfig{ID: "test"})
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Skipf("sleep unavailable: %v", err)
	}
	s := &spawnedServe{cmd: cmd, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(s.done)
	}()
	p.spawned = s

	stopped := make(chan struct{})
	go func() {
		p.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not return")
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := cmd.Process.Signal(syscall.Signal(0)); err != nil {
			break // gone (or released after reap)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := cmd.Process.Signal(syscall.Signal(0)); err == nil {
		t.Fatal("child still alive after Stop")
	}
	select {
	case <-s.done:
	default:
		t.Fatal("done not closed: child not reaped")
	}
}

// TestStopAfterChildExited: once the child exited and was reaped, Stop must
// return immediately and never signal — the pid may already belong to
// somebody else.
func TestStopAfterChildExited(t *testing.T) {
	p := NewFreeCodeBridge(FreeCodeBridgeConfig{ID: "test"})
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Skipf("true unavailable: %v", err)
	}
	s := &spawnedServe{cmd: cmd, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(s.done)
	}()
	<-s.done // exited and reaped before Stop runs
	p.spawned = s

	done := make(chan struct{})
	go func() {
		p.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop hung after child already exited")
	}
	select {
	case <-s.done:
	default:
		t.Fatal("done closed expected")
	}
}

// TestCallJSONHungServeIsBounded: a serve that accepts the connection but
// never answers must fail the individual request promptly instead of pinning
// the gateway goroutine forever.
func TestCallJSONHungServeIsBounded(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block
	}))
	// Unblock the handler before closing the server, otherwise Close waits
	// forever on the still-running request.
	defer func() {
		close(block)
		srv.Close()
	}()

	p := NewFreeCodeBridge(FreeCodeBridgeConfig{ID: "test", Endpoint: srv.URL})
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := p.callJSON(ctx, http.MethodGet, "/api/model", nil, nil)
	if err == nil {
		t.Fatal("expected an error from a hung serve")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("callJSON did not return promptly: %v", elapsed)
	}
}
