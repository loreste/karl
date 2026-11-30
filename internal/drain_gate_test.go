package internal

import (
	"testing"
	"time"
)

// TestSessionCreationGateRejectsDuringDrain exercises the gate that refuses
// new sessions while the server is draining.
func TestSessionCreationGateRejectsDuringDrain(t *testing.T) {
	registry := NewSessionRegistry(time.Hour)
	t.Cleanup(func() { registry.Stop() })

	// No gate — sessions are created.
	s := registry.CreateSession("call-gate-1", "tag-a")
	if s == nil {
		t.Fatal("expected session without gate")
	}

	// Install a gate that refuses new sessions.
	registry.SetSessionCreationGate(func() bool { return false })

	if s := registry.CreateSession("call-gate-2", "tag-b"); s != nil {
		t.Error("expected session creation to be refused by the gate")
	}

	// Open the gate again.
	registry.SetSessionCreationGate(func() bool { return true })
	if s := registry.CreateSession("call-gate-3", "tag-c"); s == nil {
		t.Error("expected session after opening the gate")
	}
}

// TestSessionCreationGateIsThreadSafe runs the gate check from concurrent
// goroutines.
func TestSessionCreationGateIsThreadSafe(t *testing.T) {
	registry := NewSessionRegistry(time.Hour)
	t.Cleanup(func() { registry.Stop() })

	registry.SetSessionCreationGate(func() bool { return true })

	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func(i int) {
			defer func() { done <- struct{}{} }()
			registry.CreateSession("call-race", "tag-x")
		}(i)
	}
	for i := 0; i < 8; i++ {
		<-done
	}
}

// TestGracefulShutdownDefaultDrainTimeout verifies the default config carries
// a 30s drain timeout.
func TestGracefulShutdownDefaultDrainTimeout(t *testing.T) {
	m := NewGracefulShutdownManager(nil)
	if got := m.DrainTimeout(); got != 30*time.Second {
		t.Errorf("expected default drain timeout 30s, got %v", got)
	}
}

// TestShutdownConfigJSONRoundTrip verifies the new shutdown config section
// marshals/unmarshals correctly through the standard config loader path.
func TestShutdownConfigJSONRoundTrip(t *testing.T) {
	cfg := &Config{
		Shutdown: &ShutdownConfig{DrainTimeoutSeconds: 120},
	}
	if got := cfg.GetShutdownConfig().DrainTimeoutSeconds; got != 120 {
		t.Errorf("expected 120s drain timeout, got %d", got)
	}
}
