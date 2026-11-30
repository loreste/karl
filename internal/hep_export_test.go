package internal

import (
	"encoding/binary"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

)

// startHomerUDP starts a UDP listener that emulates a Homer server and
// receives one datagrams of HEP3 payloads on the channel returned.
func startHomerUDP(t *testing.T) (*net.UDPConn, <-chan []byte) {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatalf("failed to start Homer test listener: %v", err)
	}
	t.Cleanup(func() { conn.Close() })

	ch := make(chan []byte, 16)
	go func() {
		buf := make([]byte, 256 * 1024)
		for {
			n, _, err := conn.ReadFromUDP(buf)
			if err != nil {
				close(ch)
				return
			}
			data := make([]byte, n)
			copy(data, buf[:n])
			ch <- data
		}
	}()

	return conn, ch
}

// readOne waits for one HEP datagram from the Homer listener.
func readOne(t *testing.T, ch <-chan []byte) []byte {
	t.Helper()
	select {
	case data, ok := <-ch:
		if !ok {
			t.Fatal("Homer listener closed unexpectedly")
		}
		return data
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for HEP datagram from Homer listener")
		return nil
	}
}

// validateHEP3 checks header and chunk-length consistency of a HEP3 message.
func validateHEP3(t *testing.T, data []byte) {
	t.Helper()

	if len(data) < 6 {
		t.Fatalf("HEP message too short: %d bytes", len(data))
	}
	if string(data[:4]) != "HEP3" {
		t.Fatalf("expected HEP3 magic, got %q", string(data[:4]))
	}
	if uint16(binary.BigEndian.Uint16(data[4:6])) != uint16(len(data)) {
		t.Fatalf("header length %d does not match total %d", binary.BigEndian.Uint16(data[4:6]), len(data))
	}

	// Walk the chunk stream to verify lengths stay in bounds
	off := 6
	for off < len(data) {
		if off+6 > len(data) {
			t.Fatalf("chunk header truncated at offset %d", off)
		}
		chunkLen := int(binary.BigEndian.Uint16(data[off+4 : off+6]))
		if chunkLen < 6 || off+chunkLen > len(data) {
			t.Fatalf("bad chunk length %d at offset %d (total %d)", chunkLen, off, len(data))
		}
		off += chunkLen
	}
	if off != len(data) {
		t.Fatalf("chunk stream did not consume exactly the message: %d != %d", off, len(data))
	}
}

func TestHEPExportSendSIPValidMessage(t *testing.T) {
	conn, ch := startHomerUDP(t)

	exporter, err := NewHEPExporter(HEPConfig{
		Enabled:    true,
		ServerAddr: conn.LocalAddr().String(),
		CaptureID:  7,
		Proto:      "udp",
	})
	if err != nil {
		t.Fatalf("NewHEPExporter failed: %v", err)
	}
	defer exporter.Close()

	payload := []byte("REGISTER Karl RTP Engine homer-test")
	err = exporter.SendSIP(
		net.ParseIP("192.0.2.10"), // src
		net.ParseIP("192.0.2.20"), // dst
		5060, 5060,
		payload, "cookie-123",
	)
	if err != nil {
		t.Fatalf("SendSIP failed: %v", err)
	}

	data := readOne(t, ch)
	validateHEP3(t, data)

	if !strings.Contains(string(data), "REGISTER Karl RTP Engine homer-test") {
		t.Error("expected HEP payload to contain the SIP datagram")
	}
	if !strings.Contains(string(data), "cookie-123") {
		t.Error("expected HEP payload to contain the correlation id cookie")
	}
}

func TestHEPExportSendSIPTooLarge(t *testing.T) {
	exporter, err := NewHEPExporter(HEPConfig{
		Enabled:    true,
		ServerAddr: "127.0.0.1:9", // never used; send fails before the wire
		CaptureID:  1,
		Proto:      "udp",
	})
	if err != nil {
		t.Fatalf("NewHEPExporter failed: %v", err)
	}
	defer exporter.Close()

	// 64 KB payload would overflow the uint16 length fields — error, not corruption
	big := make([]byte, 60000)
	for i := range big {
		big[i] = byte(i)
	}

	if err := exporter.SendSIP(
		net.ParseIP("127.0.0.1"), net.ParseIP("127.0.0.2"), 5060, 5060, big, "cookie-big",
	); err == nil {
		t.Fatal("expected size-limit error for oversized payload")
	}
}

func TestHEPExportSendRTCPValidMessage(t *testing.T) {
	conn, ch := startHomerUDP(t)

	exporter, err := NewHEPExporter(HEPConfig{
		Enabled:    true,
		ServerAddr: conn.LocalAddr().String(),
		CaptureID:  3,
		Proto:      "udp",
	})
	if err != nil {
		t.Fatalf("NewHEPExporter failed: %v", err)
	}
	defer exporter.Close()

	payload := []byte{0x11, 0x11, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xaa, 0xbb, 0xcc, 0xdd}
	if err := exporter.SendRTCP(
		net.ParseIP("192.0.2.10"), net.ParseIP("192.0.2.20"), 4000, 4002, payload, "call-hep-001",
	); err != nil {
		t.Fatalf("SendRTCP failed: %v", err)
	}

	data := readOne(t, ch)
	validateHEP3(t, data)

	// The payload opener must be present
	if !strings.Contains(string(data), string(payload)) {
		t.Error("expected HEP payload to contain the RTCP datagram")
	}
}

// ---------- RTCP hook via the media relay ----------

func TestMediaRelayOnRTCPHookFires(t *testing.T) {
	// caller leg receives the packet; receiver-peer is what we forward to
	callerConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer callerConn.Close()
	callerPort := callerConn.LocalAddr().(*net.UDPAddr).Port

	// callee leg writes the forwarded packet out
	calleeConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer calleeConn.Close()

	// the "peer" that originates the RTCP packet — the address the forwarded
	// packet should ultimately reach (the caller's peer)
	peerConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer peerConn.Close()
	peerPort := peerConn.LocalAddr().(*net.UDPAddr).Port

	callerLeg := &CallLeg{
		Tag:      "tag-a",
		IP:       net.ParseIP("127.0.0.1"),
		RTCPPort: peerPort, // caller's peer RTCP port
		RTCPConn: callerConn,
	}
	calleeLeg := &CallLeg{
		Tag:      "tag-b",
		IP:       net.ParseIP("127.0.0.1"),
		RTCPPort: peerPort,
		RTCPConn: calleeConn,
	}

	registry := NewSessionRegistry(time.Hour)
	defer registry.Stop()
	session := registry.CreateSession("call-hep-hook-1", "tag-a")
	session.CallerLeg = callerLeg
	session.CalleeLeg = calleeLeg

	relay := NewMediaRelay(session)

	var mu sync.Mutex
	hookFired := false
	var gotPayload []byte
	var gotSender, gotReceiver *CallLeg
	var gotRemote *net.UDPAddr
	relay.OnRTCP = func(s *MediaSession, sender, receiver *CallLeg, payload []byte, remote *net.UDPAddr) {
		mu.Lock()
		defer mu.Unlock()
		hookFired = true
		gotPayload = make([]byte, len(payload))
		copy(gotPayload, payload)
		gotSender = sender
		gotReceiver = receiver
		gotRemote = remote
	}

	// Start the RTCP direction like Start() would (without the RTP loops)
	relay.wg.Add(1)
	go relay.rtcpReadLoop(callerLeg, calleeLeg)
	defer func() {
		close(relay.stopCh)
		relay.wg.Wait()
	}()

	// Send an RTCP datagram from the peer into the caller's local socket
	payload := []byte{0xC8, 0x11, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xde, 0xad}
	peerConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := peerConn.WriteToUDP(payload, &net.UDPAddr{IP: callerLeg.IP, Port: callerPort}); err != nil {
		t.Fatal(err)
	}

	// Wait for the hook to fire
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		fired := hookFired
		mu.Unlock()
		if fired {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if !hookFired {
		t.Fatal("OnRTCP hook was not called")
	}
	if gotSender != calleeLeg {
		t.Errorf("expected sender to be callee leg (actual source), got %v", gotSender)
	}
	if gotReceiver != callerLeg {
		t.Errorf("expected receiver to be caller leg, got %v", gotReceiver)
	}
	if gotRemote == nil || gotRemote.Port != peerPort {
		t.Errorf("expected remote addr from peer socket (port %d), got %v", peerPort, gotRemote)
	}
	if string(gotPayload) != string(payload) {
		t.Errorf("expected payload %v, got %v", payload, gotPayload)
	}

	// The forwarded packet should arrive at the peer (caller's far end)
	buf := make([]byte, 1500)
	n, _, err := peerConn.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("peer should receive the forwarded packet: %v", err)
	}
	if string(buf[:n]) != string(payload) {
		t.Errorf("expected forwarded payload %v, got %v", payload, buf[:n])
	}
}

// ---------- SIP export via the NG UDP listener ----------

func TestNGSocketListenerExportsSIP(t *testing.T) {
	homerConn, ch := startHomerUDP(t)

	registry := NewSessionRegistry(time.Hour)
	defer registry.Stop()

	// Use a free UDP port for the NG listener
	probe, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	ngPort := probe.LocalAddr().(*net.UDPAddr).Port
	probe.Close()

	config := &Config{
		NGProtocol: &NGProtocolConfig{
			Enabled:    true,
			SocketPath: "", // unix listener disabled/irrelevant for this test
			UDPPort:    ngPort,
		},
	}
	listener := NewNGSocketListener(config, registry)
	defer listener.Stop()

	hopeExporter, err := NewHEPExporter(HEPConfig{
		Enabled:    true,
		ServerAddr: homerConn.LocalAddr().String(),
		CaptureID:  1,
		Proto:      "udp",
	})
	if err != nil {
		t.Fatalf("NewHEPExporter failed: %v", err)
	}
	defer hopeExporter.Close()

	listener.SetHEPExporter(hopeExporter)

	if err := listener.startUDPListener(ngPort); err != nil {
		t.Fatalf("failed to start NG UDP listener: %v", err)
	}

	// Send a minimal NG message (ping) from a proxy address
	msg := []byte("abc123 d7:command4:pinge")
	proxyConn, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: ngPort})
	if err != nil {
		t.Fatal(err)
	}
	defer proxyConn.Close()
	if _, err := proxyConn.Write(msg); err != nil {
		t.Fatal(err)
	}

	// The Homer listener should receive a SIP export of the datagram
	data := readOne(t, ch)
	validateHEP3(t, data)
	if !strings.Contains(string(data), "d7:command4:ping") {
		t.Error("expected HEP payload to contain the NG datagram")
	}
	if !strings.Contains(string(data), "abc123") {
		t.Error("expected HEP payload to contain the cookie correlation id")
	}
}
