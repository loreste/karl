package internal

import (
	"fmt"
	"log"
	"net"
	"strings"
	"time"
)

// MediaSubscription represents a forked-media subscription established via
// the subscribe request / subscribe answer / unsubscribe NG commands
// (rtpengine subscribe / RFC 7865 SRS fork). Media from the selected source
// legs is forwarded to the subscription's sink (e.g. a SIPREC SRS endpoint).
type MediaSubscription struct {
	ToTag      string
	Label      string
	SourceTags []string
	SourceLegs []*CallLeg

	LocalIP       net.IP
	LocalPort     int
	LocalRTCPPort int
	Conn          *net.UDPConn
	RTCPConn      *net.UDPConn

	SinkIP       net.IP
	SinkPort     int
	SinkRTCPPort int

	CreatedAt time.Time
	stopped   bool
}

// NewMediaSubscription creates a subscription with the given sockets bound.
func NewMediaSubscription(toTag, label string, sourceTags []string, sourceLegs []*CallLeg, localIP net.IP, localPort, localRTCPPort int, conn, rtcpConn *net.UDPConn) *MediaSubscription {
	return &MediaSubscription{
		ToTag:         toTag,
		Label:         label,
		SourceTags:    sourceTags,
		SourceLegs:    sourceLegs,
		LocalIP:       localIP,
		LocalPort:     localPort,
		LocalRTCPPort: localRTCPPort,
		Conn:          conn,
		RTCPConn:      rtcpConn,
		CreatedAt:     time.Now(),
	}
}

// IsSourceLeg reports whether leg is one of the selected source legs.
func (s *MediaSubscription) IsSourceLeg(leg *CallLeg) bool {
	if leg == nil {
		return false
	}
	for _, src := range s.SourceLegs {
		if src == leg {
			return true
		}
	}
	return false
}

// LocalIPString returns the advertise IP as a string.
func (s *MediaSubscription) LocalIPString() string {
	if s.LocalIP == nil {
		return "127.0.0.1"
	}
	return s.LocalIP.String()
}

// SDP generates the sendonly offer SDP advertising the subscription to the
// sink. One media section is emitted per selected source leg.
func (s *MediaSubscription) SDP() string {
	var sb strings.Builder
	sb.WriteString("v=0\r\n")
	sb.WriteString(fmt.Sprintf("o=karl %d 1 IN IP4 %s\r\n", time.Now().Unix(), s.LocalIPString()))
	sb.WriteString("s=Karl Media Server\r\n")
	sb.WriteString(fmt.Sprintf("c=IN IP4 %s\r\n", s.LocalIPString()))
	sb.WriteString("t=0 0\r\n")
	for _, leg := range s.SourceLegs {
		if leg == nil {
			continue
		}
		sb.WriteString(s.mediaSection(leg))
	}
	return sb.String()
}

// mediaSection renders one m= section for a single source leg.
func (s *MediaSubscription) mediaSection(leg *CallLeg) string {
	var sb strings.Builder

	codecs := leg.Codecs
	protocol := "RTP/AVP"
	if leg.SRTPParams != nil && leg.SRTPParams.DTLS {
		protocol = "UDP/TLS/RTP/SAVPF"
	} else if leg.SRTPParams != nil {
		protocol = "RTP/SAVP"
	}

	sb.WriteString(fmt.Sprintf("m=audio %d %s", s.LocalPort, protocol))
	if len(codecs) > 0 {
		for _, c := range codecs {
			sb.WriteString(fmt.Sprintf(" %d", c.PayloadType))
		}
	} else {
		sb.WriteString(" 0")
	}
	sb.WriteString("\r\n")

	if len(codecs) == 0 {
		sb.WriteString("a=rtpmap:0 PCMU/8000\r\n")
	}
	for _, c := range codecs {
		if c.Channels > 1 {
			sb.WriteString(fmt.Sprintf("a=rtpmap:%d %s/%d/%d\r\n", c.PayloadType, c.Name, c.ClockRate, c.Channels))
		} else {
			sb.WriteString(fmt.Sprintf("a=rtpmap:%d %s/%d\r\n", c.PayloadType, c.Name, c.ClockRate))
		}
		if c.Fmtp != "" {
			sb.WriteString(fmt.Sprintf("a=fmtp:%d %s\r\n", c.PayloadType, c.Fmtp))
		}
	}

	sb.WriteString(fmt.Sprintf("a=rtcp:%d\r\n", s.LocalRTCPPort))
	sb.WriteString("a=sendonly\r\n")
	return sb.String()
}

// SetSink records the sink address from the subscribe answer SDP.
func (s *MediaSubscription) SetSink(ip net.IP, port, rtcpPort int) {
	s.SinkIP = ip
	s.SinkPort = port
	s.SinkRTCPPort = rtcpPort
}

// Ready reports whether the sink is set and sockets are bound.
func (s *MediaSubscription) Ready() bool {
	return s.Conn != nil && s.SinkIP != nil && s.SinkPort > 0
}

// RegisterFanout registers this subscription on the relay so that packets
// from the selected source legs are written to the sink. It is called after
// the subscribe answer is received.
func (s *MediaSubscription) RegisterFanout(session *MediaSession) error {
	if session == nil || session.Relay == nil {
		return fmt.Errorf("session has no relay (call not established)")
	}
	if !s.Ready() {
		return fmt.Errorf("subscription sink is not set (subscribe answer not received)")
	}
	session.Relay.AddMediaListener(s.ToTag, func(sess *MediaSession, sender *CallLeg, payload []byte) {
		if !s.IsSourceLeg(sender) {
			return
		}
		s.write(payload)
	})
	return nil
}

// RemoveFanout stops forwarding (idempotent).
func (s *MediaSubscription) RemoveFanout(session *MediaSession) {
	if session == nil || session.Relay == nil {
		return
	}
	session.Relay.RemoveMediaListener(s.ToTag)
}

// Stop stops the subscription: removes the fanout and closes sockets.
func (s *MediaSubscription) Stop(session *MediaSession) {
	s.RemoveFanout(session)
	if s.Conn != nil {
		s.Conn.Close()
		s.Conn = nil
	}
	if s.RTCPConn != nil {
		s.RTCPConn.Close()
		s.RTCPConn = nil
	}
	s.stopped = true
}

// IsStopped reports whether this subscription has been stopped.
func (s *MediaSubscription) IsStopped() bool {
	return s.stopped
}

// writePayload writes an RTP/RTCP packet to the sink address.
func (s *MediaSubscription) write(payload []byte) {
	if !s.Ready() {
		return
	}
	addr := &net.UDPAddr{IP: s.SinkIP, Port: s.SinkPort}
	if _, err := s.Conn.WriteToUDP(payload, addr); err != nil {
		log.Printf("Subscription %s: forward to sink failed: %v", s.ToTag, err)
	}
}
