package internal

import (
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"
)

// MediaRelay handles per-session RTP/RTCP forwarding between two call legs.
type MediaRelay struct {
	session   *MediaSession
	stopCh    chan struct{}
	stopOnce  sync.Once
	wg        sync.WaitGroup
	OnPacket  func(session *MediaSession, srcLeg *CallLeg, packet []byte)
	OnTimeout func(session *MediaSession)
	// OnRTCP is called for each forwarded RTCP packet, after SRTCP processing.
	// sender is the leg whose peer originated the packet (the RTCP source);
	// receiver is the leg whose peer will receive the forwarded packet;
	// remote is the observed source address of the received packet (may be nil).
	OnRTCP func(session *MediaSession, sender, receiver *CallLeg, payload []byte, remote *net.UDPAddr)

	// listeners are fanout hooks invoked for each forwarded packet.
	// The listener is called for the sender leg's packets only.
	listenersMu sync.RWMutex
	listeners   []SubscriptionListener
}

// NewMediaRelay creates a relay for the given session.
func NewMediaRelay(session *MediaSession) *MediaRelay {
	return &MediaRelay{
		session: session,
		stopCh:  make(chan struct{}),
	}
}

// SubscriptionListener is invoked for each successfully forwarded packet.
// sender is the leg whose peer originated the packet.
type SubscriptionListener struct {
	ID  string // unique id (e.g. the subscription tag) — used for removal
	Fn  func(session *MediaSession, sender *CallLeg, payload []byte)
}

// AddMediaListener registers a fanout listener for forwarded packets.
// The listener is only invoked after the packet has been forwarded
// successfully.
func (r *MediaRelay) AddMediaListener(id string, fn func(session *MediaSession, sender *CallLeg, payload []byte)) {
	if fn == nil || id == "" {
		return
	}
	r.listenersMu.Lock()
	defer r.listenersMu.Unlock()
	r.listeners = append(r.listeners, SubscriptionListener{ID: id, Fn: fn})
}

// HasMediaListeners returns true if any fanout listeners are registered.
func (r *MediaRelay) HasMediaListeners() bool {
	r.listenersMu.RLock()
	defer r.listenersMu.RUnlock()
	return len(r.listeners) > 0
}

// RemoveMediaListener removes a fanout listener by id (idempotent).
func (r *MediaRelay) RemoveMediaListener(id string) {
	r.listenersMu.Lock()
	defer r.listenersMu.Unlock()
	for i, existing := range r.listeners {
		if existing.ID == id {
			r.listeners = append(r.listeners[:i], r.listeners[i+1:]...)
			return
		}
	}
}

// DispatchSubscriptionListeners invokes the fanout listeners with the given
// sender leg and packet payload.
func (r *MediaRelay) DispatchSubscriptionListeners(sender *CallLeg, payload []byte) {
	r.listenersMu.RLock()
	listeners := make([]SubscriptionListener, len(r.listeners))
	copy(listeners, r.listeners)
	r.listenersMu.RUnlock()

	for _, l := range listeners {
		l.Fn(r.session, sender, payload)
	}
}

// Start launches forwarding goroutines for both directions.
func (r *MediaRelay) Start() {
	s := r.session
	s.mu.RLock()
	caller := s.CallerLeg
	callee := s.CalleeLeg
	mediaTimeout := s.MediaTimeout
	s.mu.RUnlock()

	if caller == nil || callee == nil || caller.Conn == nil || callee.Conn == nil {
		log.Printf("MediaRelay: cannot start, missing legs/conns for session %s", s.ID)
		return
	}

	// RTP forwarding
	r.wg.Add(2)
	go r.readLoop(caller, callee)
	go r.readLoop(callee, caller)

	// RTCP forwarding (if both legs have RTCP sockets)
	if caller.RTCPConn != nil && callee.RTCPConn != nil {
		r.wg.Add(2)
		go r.rtcpReadLoop(caller, callee)
		go r.rtcpReadLoop(callee, caller)
	}

	if mediaTimeout > 0 {
		r.wg.Add(1)
		go r.timeoutLoop(time.Duration(mediaTimeout) * time.Second)
	}

	log.Printf("MediaRelay started for session %s (caller %s:%d → callee %s:%d)",
		s.ID, caller.LocalIP, caller.LocalPort, callee.LocalIP, callee.LocalPort)
}

// readLoop reads from src leg's socket and forwards to src's remote address
// via dst's socket. Packets arriving on src's socket come from dst's peer;
// they are forwarded to src's peer (the other end of the call).
func (r *MediaRelay) readLoop(src, dst *CallLeg) {
	defer r.wg.Done()
	defer func() {
		if rv := recover(); rv != nil {
			log.Printf("MediaRelay: panic in readLoop for session %s: %v", r.session.ID, rv)
		}
	}()

	buf := make([]byte, 1500)
	cryptoBuf := make([]byte, 1520) // extra space for SRTP auth tag
	latched := false

	// Expected sender is dst's peer (address from SDP); used by strict-source.
	dst.mu.Lock()
	expectedIP := cloneIP(dst.IP)
	expectedPort := dst.Port
	dst.mu.Unlock()

	for {
		select {
		case <-r.stopCh:
			return
		default:
		}

		src.Conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		n, remoteAddr, err := src.Conn.ReadFromUDP(buf)
		if err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				continue
			}
			select {
			case <-r.stopCh:
				return
			default:
				return
			}
		}

		// --- NAT / source validation ---

		// Strict source: reject packets not from the SDP-declared address
		if src.StrictSource && remoteAddr != nil {
			if expectedIP != nil && expectedPort != 0 {
				if !remoteAddr.IP.Equal(expectedIP) || remoteAddr.Port != expectedPort {
					continue // silently drop
				}
			}
		}

		// Port latching / symmetric RTP: learn actual sender address.
		// Store on dst so the OTHER readLoop (which forwards to dst's peer)
		// uses the latched address.
		if (dst.Symmetric || dst.PortLatching) && remoteAddr != nil {
			if !latched {
				dst.mu.Lock()
				dst.IP = remoteAddr.IP
				dst.Port = remoteAddr.Port
				dst.mu.Unlock()
				latched = true
			} else if dst.MediaHandover {
				// Media handover: allow re-latch when source changes
				dst.mu.Lock()
				currentIP := dst.IP
				currentPort := dst.Port
				dst.mu.Unlock()
				if !remoteAddr.IP.Equal(currentIP) || remoteAddr.Port != currentPort {
					dst.mu.Lock()
					dst.IP = remoteAddr.IP
					dst.Port = remoteAddr.Port
					dst.mu.Unlock()
					log.Printf("MediaRelay: media-handover re-latch for session %s: %s", r.session.ID, remoteAddr)
				}
			}
		}

		// Media blocking: check the actual sender's (dst's) flags.
		// Snapshot Crypto pointers under lock to avoid racing with SetDTLSKeys.
		dst.mu.Lock()
		blocked := dst.MediaBlocked
		silenced := dst.Silenced
		dstCrypto := dst.Crypto
		dst.mu.Unlock()
		src.mu.Lock()
		srcCrypto := src.Crypto
		src.mu.Unlock()
		if blocked {
			continue
		}

		// --- SRTP decryption (incoming from dst's peer) ---
		// Packets arriving on src's socket were sent by dst's peer, encrypted
		// with the key Karl advertised for src's modified SDP. Decrypt with
		// the src leg's DecryptCtx.
		pkt := buf[:n]
		if srcCrypto != nil && srcCrypto.DecryptCtx != nil && n >= 12 {
			decrypted, decErr := srcCrypto.DecryptCtx.DecryptRTP(cryptoBuf[:0], pkt, nil)
			if decErr != nil {
				continue
			}
			pkt = decrypted
			n = len(decrypted)
		}

		// Silencing: zero payload but keep RTP header (first 12 bytes)
		if silenced && n > 12 {
			for i := 12; i < n; i++ {
				pkt[i] = 0
			}
		}

		// --- SRTP encryption (outgoing to src's peer) ---
		// Karl re-encrypts forwarding packets with the key the receiver
		// advertises in Karl's modified answer SDP (i.e. the receiver side's
		// SDP). The receiver's side is the dst leg: dstCrypto is the context
		// used for forwarding here.
		if dstCrypto != nil && dstCrypto.EncryptCtx != nil && n >= 12 {
			var hdr rtp.Header
			if _, parseErr := hdr.Unmarshal(pkt[:n]); parseErr == nil {
				encrypted, encErr := dstCrypto.EncryptCtx.EncryptRTP(cryptoBuf[:0], pkt[:n], &hdr)
				if encErr == nil {
					pkt = encrypted
					n = len(encrypted)
				}
			}
		}

		// Forward to src's peer via dst's socket
		src.mu.Lock()
		fwdIP := src.IP
		fwdPort := src.Port
		src.mu.Unlock()
		if fwdIP == nil || fwdPort == 0 {
			continue
		}

		fwdAddr := &net.UDPAddr{IP: fwdIP, Port: fwdPort}
		if _, writeErr := dst.Conn.WriteToUDP(pkt[:n], fwdAddr); writeErr != nil {
			atomic.AddUint32(&dst.PacketsLost, 1)
			continue
		}

		// Stats
		atomic.AddUint64(&src.PacketsRecv, 1)
		atomic.AddUint64(&src.BytesRecv, uint64(n))
		atomic.AddUint64(&dst.PacketsSent, 1)
		atomic.AddUint64(&dst.BytesSent, uint64(n))
		dst.mu.Lock()
		dst.LastActivity = time.Now()
		dst.mu.Unlock()

		// Packet hook (recording, metrics) — dst is the actual sender
		if r.OnPacket != nil {
			hook := make([]byte, n)
			copy(hook, pkt[:n])
			r.OnPacket(r.session, dst, hook)
		}

		// Subscription fanout (SIPREC subscribe)
		if r.HasMediaListeners() {
			hook := make([]byte, n)
			copy(hook, pkt[:n])
			r.DispatchSubscriptionListeners(dst, hook)
		}
	}
}

// rtcpReadLoop forwards RTCP packets between legs with optional SRTCP encrypt/decrypt.
// Same direction logic as readLoop: packets on src's RTCP socket come from dst's peer
// and are forwarded to src's peer via dst's RTCP socket.
func (r *MediaRelay) rtcpReadLoop(src, dst *CallLeg) {
	defer r.wg.Done()
	defer func() {
		if rv := recover(); rv != nil {
			log.Printf("MediaRelay: panic in rtcpReadLoop for session %s: %v", r.session.ID, rv)
		}
	}()

	buf := make([]byte, 1500)
	cryptoBuf := make([]byte, 1520)

	for {
		select {
		case <-r.stopCh:
			return
		default:
		}

		src.RTCPConn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		n, remoteAddr, err := src.RTCPConn.ReadFromUDP(buf)
		if err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				continue
			}
			select {
			case <-r.stopCh:
				return
			default:
				return
			}
		}

		pkt := buf[:n]

		// Snapshot Crypto pointers under lock
		dst.mu.Lock()
		dstCrypto := dst.Crypto
		dst.mu.Unlock()
		src.mu.Lock()
		srcCrypto := src.Crypto
		src.mu.Unlock()

		// SRTCP decryption (from dst's peer) — packets on src's RTCP socket were
		// sent by dst's peer encrypted with the key Karl advertised for src's
		// modified SDP.
		if srcCrypto != nil && srcCrypto.SRTCPDecryptCtx != nil && n >= 8 {
			decrypted, decErr := srcCrypto.SRTCPDecryptCtx.DecryptRTCP(cryptoBuf[:0], pkt, nil)
			if decErr == nil {
				pkt = decrypted
				n = len(decrypted)
			}
		}

		// SRTCP encryption (to src's peer) — re-encrypt with the key Karl
		// advertised for dst's modified SDP.
		if dstCrypto != nil && dstCrypto.SRTCPEncryptCtx != nil && n >= 8 {
			encrypted, encErr := dstCrypto.SRTCPEncryptCtx.EncryptRTCP(cryptoBuf[:0], pkt[:n], nil)
			if encErr == nil {
				pkt = encrypted
				n = len(encrypted)
			}
		}

		// Forward to src's peer via dst's RTCP socket
		src.mu.Lock()
		fwdIP := src.IP
		fwdRTCPPort := src.RTCPPort
		src.mu.Unlock()
		if fwdIP == nil || fwdRTCPPort == 0 {
			continue
		}

		fwdAddr := &net.UDPAddr{IP: fwdIP, Port: fwdRTCPPort}
		if _, err := dst.RTCPConn.WriteToUDP(pkt[:n], fwdAddr); err != nil {
			atomic.AddUint32(&dst.PacketsLost, 1)
			continue
		}

		// HEP/Homer export hook — dst is the actual sender of the packet
		if r.OnRTCP != nil {
			hook := make([]byte, n)
			copy(hook, pkt[:n])
			r.OnRTCP(r.session, dst, src, hook, remoteAddr)
		}

		// Subscription fanout (SIPREC subscribe) — RTCP too
		if r.HasMediaListeners() {
			hook := make([]byte, n)
			copy(hook, pkt[:n])
			r.DispatchSubscriptionListeners(dst, hook)
		}
	}
}

// timeoutLoop monitors media activity and fires OnTimeout if both legs are idle.
func (r *MediaRelay) timeoutLoop(timeout time.Duration) {
	defer r.wg.Done()
	defer func() {
		if rv := recover(); rv != nil {
			log.Printf("MediaRelay: panic in timeoutLoop for session %s: %v", r.session.ID, rv)
		}
	}()

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-r.stopCh:
			return
		case <-ticker.C:
			s := r.session
			s.mu.RLock()
			caller := s.CallerLeg
			callee := s.CalleeLeg
			s.mu.RUnlock()

			if caller == nil || callee == nil {
				continue
			}

			now := time.Now()
			caller.mu.Lock()
			callerIdle := !caller.LastActivity.IsZero() && now.Sub(caller.LastActivity) > timeout
			caller.mu.Unlock()
			callee.mu.Lock()
			calleeIdle := !callee.LastActivity.IsZero() && now.Sub(callee.LastActivity) > timeout
			callee.mu.Unlock()

			if callerIdle && calleeIdle {
				log.Printf("MediaRelay: media timeout for session %s", r.session.ID)
				// Signal other goroutines to stop without waiting (avoids
				// deadlock since we're inside a wg-tracked goroutine).
				r.stopOnce.Do(func() { close(r.stopCh) })
				// Run callback outside this goroutine so it can call
				// Relay.Stop() → wg.Wait() without blocking on us.
				if r.OnTimeout != nil {
					go r.OnTimeout(s)
				}
				return
			}
		}
	}
}

// Stop shuts down the relay and waits for goroutines to exit.
func (r *MediaRelay) Stop() {
	r.stopOnce.Do(func() {
		close(r.stopCh)
	})
	r.wg.Wait()
}

func cloneIP(ip net.IP) net.IP {
	if ip == nil {
		return nil
	}
	dup := make(net.IP, len(ip))
	copy(dup, ip)
	return dup
}
