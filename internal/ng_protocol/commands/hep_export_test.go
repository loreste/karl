package commands

import (
	"encoding/binary"
	"net"
	"strings"
	"testing"
	"time"

	"karl/internal"
	ng "karl/internal/ng_protocol"
)

// startHomerUDP starts a UDP listener emulating Homer and returns it with a
// channel that receives HEP3 datagrams.
func startHomerUDP(t *testing.T) (*net.UDPConn, <-chan []byte) {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatalf("failed to start Homer test listener: %v", err)
	}
	t.Cleanup(func() { conn.Close() })

	ch := make(chan []byte, 16)
	go func() {
		buf := make([]byte, 256*1024)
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

func readHEP(t *testing.T, ch <-chan []byte) []byte {
	t.Helper()
	select {
	case data, ok := <-ch:
		if !ok {
			t.Fatal("Homer listener closed unexpectedly")
		}
		return data
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for HEP datagram")
		return nil
	}
}

func TestAnswerHandlerWiresHEPRTCPExport(t *testing.T) {
	conn, ch := startHomerUDP(t)

	registry := internal.NewSessionRegistry(time.Hour)
	defer registry.Stop()

	session := registry.CreateSession("call-hep-wire-1", "tag-a")
	if session == nil {
		t.Fatal("failed to create session")
	}

	sender := &internal.CallLeg{
		Tag:      "tag-a",
		IP:       net.ParseIP("192.0.2.10"),
		RTCPPort: 4000,
	}
	receiver := &internal.CallLeg{
		Tag:      "tag-b",
		IP:       net.ParseIP("198.51.100.20"),
		RTCPPort: 5000,
	}
	session.CallerLeg = sender
	session.CalleeLeg = receiver

	exporter, err := internal.NewHEPExporter(internal.HEPConfig{
		Enabled:    true,
		ServerAddr: conn.LocalAddr().String(),
		CaptureID:  2,
		Proto:      "udp",
	})
	if err != nil {
		t.Fatalf("NewHEPExporter failed: %v", err)
	}
	defer exporter.Close()

	handler := &AnswerHandler{sessionRegistry: registry}
	handler.SetHEPExporter(exporter)
	handler.startMediaRelay(session, &ng.ParsedFlags{})

	relay := session.Relay
	if relay == nil {
		t.Fatal("startMediaRelay did not set session.Relay")
	}
	if relay.OnRTCP == nil {
		t.Fatal("startMediaRelay did not install OnRTCP hook")
	}

	// The relay hook is what the answer handler wires; invoke it with the
	// same signature the relay uses.
	payload := []byte{0x11, 0x22, 0x33, 0x44, 0x55}
	relay.OnRTCP(session, sender, receiver, payload, nil)

	data := readHEP(t, ch)
	if string(data[:4]) != "HEP3" {
		t.Fatal("expected HEP3 magic")
	}
	if uint16(binary.BigEndian.Uint16(data[4:6])) != uint16(len(data)) {
		t.Fatalf("header length %d != total %d", binary.BigEndian.Uint16(data[4:6]), len(data))
	}
	if !strings.Contains(string(data), string(payload)) {
		t.Error("expected HEP payload to contain the RTCP datagram")
	}
	if !strings.Contains(string(data), "call-hep-wire-1") {
		t.Error("expected HEP payload to contain the Call-ID correlation id")
	}
}

func TestAnswerHandlerNoHEPExporterNoHook(t *testing.T) {
	registry := internal.NewSessionRegistry(time.Hour)
	defer registry.Stop()

	session := registry.CreateSession("call-hep-noexport-1", "tag-a")
	session.CallerLeg = &internal.CallLeg{Tag: "tag-a", IP: net.ParseIP("192.0.2.10"), RTCPPort: 4000}
	session.CalleeLeg = &internal.CallLeg{Tag: "tag-b", IP: net.ParseIP("198.51.100.20"), RTCPPort: 5000}

	handler := &AnswerHandler{sessionRegistry: registry}
	// Deliberately no SetHEPExporter
	handler.startMediaRelay(session, &ng.ParsedFlags{})

	if session.Relay == nil {
		t.Fatal("startMediaRelay did not set session.Relay")
	}
	if session.Relay.OnRTCP != nil {
		t.Error("expected OnRTCP hook to be nil when no HEP exporter is set")
	}
}
