package internal

import (
	"encoding/binary"
	"fmt"
	"net"
	"sync"
	"time"
)

// HEP protocol constants (HEPv3 / EEP — RFC draft)
const (
	hepVersion    = 3
	hepHeaderLen  = 6 // "HEP3" + length (2 bytes)
	hepProtoSIP   = 0x01
	hepProtoRTCP  = 0x05

	// Chunk type IDs
	chunkIPProtoFamily = 0x0001
	chunkIPProtoID     = 0x0002
	chunkSrcIPv4       = 0x0003
	chunkDstIPv4       = 0x0004
	chunkSrcIPv6       = 0x0005
	chunkDstIPv6       = 0x0006
	chunkSrcPort       = 0x0007
	chunkDstPort       = 0x0008
	chunkTimeSec       = 0x0009
	chunkTimeUSec      = 0x000a
	chunkProtoType     = 0x000b
	chunkCaptureID     = 0x000c
	chunkPayload       = 0x000f
	chunkCorrelationID = 0x0011
)

// HEPConfig holds Homer/HEP exporter configuration.
type HEPConfig struct {
	Enabled     bool   `json:"hep_enabled"`
	ServerAddr  string `json:"hep_server"`   // e.g. "homer:9060"
	CaptureID   uint32 `json:"hep_capture_id"`
	Proto       string `json:"hep_proto"`     // "udp" (default) or "tcp"
}

// HEPExporter sends HEPv3 packets to a Homer capture server.
type HEPExporter struct {
	config HEPConfig
	conn   net.Conn
	mu     sync.Mutex
}

// NewHEPExporter creates a HEP exporter. The connection to Homer is established
// lazily on first send (or re-established after a failure), so a Homer outage
// at startup does not disable capture until the process restarts.
func NewHEPExporter(config HEPConfig) (*HEPExporter, error) {
	if config.ServerAddr == "" {
		return nil, fmt.Errorf("HEP server address is required")
	}
	return &HEPExporter{config: config}, nil
}

// connect establishes the underlying connection to Homer. For UDP this is a
// lightweight resolve — no handshake — so it succeeds even if Homer is
// unreachable, letting sends fail at write time and redial later.
func (h *HEPExporter) connect() error {
	proto := h.config.Proto
	if proto == "" {
		proto = "udp"
	}
	conn, err := net.DialTimeout(proto, h.config.ServerAddr, 5*time.Second)
	if err != nil {
		return fmt.Errorf("HEP connect failed: %w", err)
	}
	h.conn = conn
	return nil
}

// ensureConnected returns an error if no live connection is currently
// established (after one attempt to re-establish it).
func (h *HEPExporter) ensureConnected() error {
	if h.conn != nil {
		return nil
	}
	return h.connect()
}

// SendSIP sends a SIP message as HEPv3.
func (h *HEPExporter) SendSIP(srcIP, dstIP net.IP, srcPort, dstPort uint16, payload []byte, correlationID string) error {
	return h.send(srcIP, dstIP, srcPort, dstPort, hepProtoSIP, payload, correlationID)
}

// SendRTCP sends an RTCP report as HEPv3.
func (h *HEPExporter) SendRTCP(srcIP, dstIP net.IP, srcPort, dstPort uint16, payload []byte, correlationID string) error {
	return h.send(srcIP, dstIP, srcPort, dstPort, hepProtoRTCP, payload, correlationID)
}

func (h *HEPExporter) send(srcIP, dstIP net.IP, srcPort, dstPort uint16, protoType byte, payload []byte, correlationID string) error {
	var chunks []byte
	isIPv6 := srcIP.To4() == nil

	var ipFamily byte = 2 // AF_INET
	if isIPv6 {
		ipFamily = 10 // AF_INET6
	}

	chunks = append(chunks, makeChunkU8(chunkIPProtoFamily, ipFamily)...)
	chunks = append(chunks, makeChunkU8(chunkIPProtoID, 17)...) // UDP
	if isIPv6 {
		chunks = append(chunks, makeChunk(chunkSrcIPv6, srcIP.To16())...)
		chunks = append(chunks, makeChunk(chunkDstIPv6, dstIP.To16())...)
	} else {
		chunks = append(chunks, makeChunk(chunkSrcIPv4, srcIP.To4())...)
		chunks = append(chunks, makeChunk(chunkDstIPv4, dstIP.To4())...)
	}
	chunks = append(chunks, makeChunkU16(chunkSrcPort, srcPort)...)
	chunks = append(chunks, makeChunkU16(chunkDstPort, dstPort)...)

	now := time.Now()
	chunks = append(chunks, makeChunkU32(chunkTimeSec, uint32(now.Unix()))...)
	chunks = append(chunks, makeChunkU32(chunkTimeUSec, uint32(now.Nanosecond()/1000))...)
	chunks = append(chunks, makeChunkU8(chunkProtoType, protoType)...)
	chunks = append(chunks, makeChunkU32(chunkCaptureID, h.config.CaptureID)...)

	if correlationID != "" {
		chunks = append(chunks, makeChunk(chunkCorrelationID, []byte(correlationID))...)
	}
	chunks = append(chunks, makeChunk(chunkPayload, payload)...)

	// HEP3 header: "HEP3" + total length (2 bytes)
	// Both the header length field and each chunk's length field are uint16,
	// so the message must not exceed 65535 bytes or it would be silently
	// truncated / corrupted on the wire.
	totalLen := 4 + 2 + len(chunks)
	if totalLen > 0xFFFF {
		return fmt.Errorf("HEP message too large: %d bytes (max %d)", totalLen, 0xFFFF)
	}
	msg := make([]byte, totalLen)
	copy(msg, "HEP3")
	binary.BigEndian.PutUint16(msg[4:6], uint16(totalLen))
	copy(msg[6:], chunks)

	h.mu.Lock()
	defer h.mu.Unlock()

	// Reconnect at most once per send — transient failures are expected
	// and should not block the call path.
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if err := h.ensureConnected(); err != nil {
			return err
		}

		_, err := h.conn.Write(msg)
		if err == nil {
			return nil
		}

		// Connection is dead or write failed — drop it and retry once
		lastErr = err
		if h.conn != nil {
			h.conn.Close()
			h.conn = nil
		}
	}
	return lastErr
}

// Close closes the HEP connection.
func (h *HEPExporter) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conn != nil {
		err := h.conn.Close()
		h.conn = nil
		return err
	}
	return nil
}

func makeChunk(vendorType uint16, data []byte) []byte {
	// vendor (2) + type (2) + length (2) + data
	chunk := make([]byte, 6+len(data))
	binary.BigEndian.PutUint16(chunk[0:2], 0x0000) // generic vendor
	binary.BigEndian.PutUint16(chunk[2:4], vendorType)
	binary.BigEndian.PutUint16(chunk[4:6], uint16(6+len(data)))
	copy(chunk[6:], data)
	return chunk
}

func makeChunkU8(vendorType uint16, val byte) []byte {
	return makeChunk(vendorType, []byte{val})
}

func makeChunkU16(vendorType uint16, val uint16) []byte {
	b := make([]byte, 2)
	binary.BigEndian.PutUint16(b, val)
	return makeChunk(vendorType, b)
}

func makeChunkU32(vendorType uint16, val uint32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, val)
	return makeChunk(vendorType, b)
}
