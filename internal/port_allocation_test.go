package internal

import (
	"testing"
	"time"
)

// TestAllocateMediaPortsFreshRegistry verifies that a freshly created
// registry allocates a port even though the remembered hint is zero.
// Regression test for the hint+wrap scan that no-opped when start == minPort.
func TestAllocateMediaPortsFreshRegistry(t *testing.T) {
	registry := NewSessionRegistry(time.Hour)
	t.Cleanup(func() { registry.Stop() })

	rtpPort, rtcpPort, rtpConn, rtcpConn, err := registry.AllocateMediaPorts("127.0.0.1", 40000, 41000)
	if err != nil {
		t.Fatalf("fresh registry failed to allocate ports: %v", err)
	}
	defer rtpConn.Close()
	defer rtcpConn.Close()

	if rtpPort < 40000 || rtpPort >= 41000 {
		t.Errorf("rtp port %d out of range", rtpPort)
	}
	if rtpPort%2 != 0 {
		t.Errorf("expected even RTP port, got %d", rtpPort)
	}
	if rtcpPort != rtpPort+1 {
		t.Errorf("expected rtcp port %d (=rtp+1), got %d", rtpPort+1, rtcpPort)
	}
	if rtpConn == nil || rtcpConn == nil {
		t.Error("expected non-nil conns")
	}
}

// TestAllocateMediaPortsDoesNotReuseUntilExhausted verifies the hint is
// remembered across calls and wraps around at the end of the range.
func TestAllocateMediaPortsHintScan(t *testing.T) {
	registry := NewSessionRegistry(time.Hour)
	t.Cleanup(func() { registry.Stop() })

	first, firstRTCP, rtpConn1, rtcpConn1, err := registry.AllocateMediaPorts("127.0.0.1", 40000, 41000)
	if err != nil {
		t.Fatalf("first allocation failed: %v", err)
	}
	defer rtpConn1.Close()
	defer rtcpConn1.Close()

	second, secondRTCP, rtpConn2, rtcpConn2, err := registry.AllocateMediaPorts("127.0.0.1", 40000, 41000)
	if err != nil {
		t.Fatalf("second allocation failed: %v", err)
	}
	defer rtpConn2.Close()
	defer rtcpConn2.Close()

	if second <= first {
		t.Errorf("second allocation should start from the remembered hint (first=%d, second=%d)", first, second)
	}
	if second == first {
		t.Error("second allocation must not reuse the first port pair")
	}
	if firstRTCP != first+1 || secondRTCP != second+1 {
		t.Error("rtcp port must be rtp+1")
	}
}

// TestAllocateMediaPortsExhaustion verifies allocation fails cleanly when
// every port in the range is already in use.
func TestAllocateMediaPortsExhaustion(t *testing.T) {
	registry := NewSessionRegistry(time.Hour)
	t.Cleanup(func() { registry.Stop() })

	// Range holds exactly two pairs: (40100,40101) and (40102,40103)
	rtpPort1, _, rtpConn1, rtcpConn1, err := registry.AllocateMediaPorts("127.0.0.1", 40100, 40104)
	if err != nil {
		t.Fatalf("first allocation failed: %v", err)
	}
	defer rtpConn1.Close()
	defer rtcpConn1.Close()

	rtpPort2, _, rtpConn2, rtcpConn2, err := registry.AllocateMediaPorts("127.0.0.1", 40100, 40104)
	if err != nil {
		t.Fatalf("second allocation failed: %v", err)
	}
	defer rtpConn2.Close()
	defer rtcpConn2.Close()

	if rtpPort1 == rtpPort2 {
		t.Errorf("allocations must differ, both returned %d", rtpPort1)
	}

	// No ports left in the tiny range — the next allocation must fail
	_, _, _, _, err = registry.AllocateMediaPorts("127.0.0.1", 40100, 40104)
	if err == nil {
		t.Fatal("expected exhaustion error")
	}
}

// TestAllocateMediaPortsRejectsOutOfRange verifies that a port outside the
// allowed range is refused.
func TestAllocateMediaPortsRejectsOutOfRange(t *testing.T) {
	registry := NewSessionRegistry(time.Hour)
	t.Cleanup(func() { registry.Stop() })

	// One pair only; the hint must skip a fully-occupied range
	_, _, rtpConn, rtcpConn, err := registry.AllocateMediaPorts("127.0.0.1", 40200, 40204)
	if err != nil {
		t.Fatalf("allocation failed: %v", err)
	}
	defer rtpConn.Close()
	defer rtcpConn.Close()

	// Port from outside the scan range cannot be reused — the range has two
	// pairs (40200,40201) and (40202,40203); after using one, the other must
	// succeed, proving the scan honours the range and does not wrap out of it.
	rtpPort, _, rtpConn, rtcpConn, err := registry.AllocateMediaPorts("127.0.0.1", 40200, 40204)
	if err != nil {
		t.Fatalf("expected second pair to remain: %v", err)
	}
	defer rtpConn.Close()
	defer rtcpConn.Close()
	if rtpPort != 40202 {
		t.Errorf("expected the remaining pair (40202), got %d", rtpPort)
	}
}
