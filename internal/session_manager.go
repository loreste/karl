package internal

import (
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// SessionState represents the lifecycle state of a media session
type SessionState string

const (
	SessionStateNew        SessionState = "new"
	SessionStatePending    SessionState = "pending"
	SessionStateActive     SessionState = "active"
	SessionStateHold       SessionState = "hold"
	SessionStateTerminated SessionState = "terminated"
)

// MediaType represents the type of media in a session
type MediaType string

const (
	MediaAudio MediaType = "audio"
	MediaVideo MediaType = "video"
)

// TransportProtocol represents the transport protocol
type TransportProtocol string

const (
	TransportRTP      TransportProtocol = "RTP/AVP"
	TransportRTPS     TransportProtocol = "RTP/SAVP"
	TransportRTPSF    TransportProtocol = "RTP/SAVPF"
	TransportUDPTLSF  TransportProtocol = "UDP/TLS/RTP/SAVPF"
)

// CallLeg represents one side of a call (caller or callee)
type CallLeg struct {
	mu            sync.Mutex // protects IP, Port, LastActivity, and blocking flags
	Tag           string
	Label         string // rtpengine label for leg identification
	IP            net.IP
	Port          int
	RTCPPort      int
	MediaType     MediaType
	Codecs        []CodecInfo
	SSRC          uint32
	Transport     TransportProtocol
	ICECredentials *ICECredentials
	SRTPParams    *SRTPParameters
	LocalIP       net.IP
	LocalPort     int
	LocalRTCPPort int
	Conn          *net.UDPConn
	RTCPConn      *net.UDPConn
	LastActivity  time.Time
	PacketsSent   uint64
	PacketsRecv   uint64
	BytesSent     uint64
	BytesRecv     uint64
	PacketsLost   uint32
	Jitter        float64

	// rtpengine compatible fields
	Interface     string // Network interface name (internal/external)
	AddressFamily string // inet or inet6
	Direction     string // Direction: sendrecv, sendonly, recvonly, inactive

	// Media control flags
	Symmetric       bool // Force symmetric RTP
	StrictSource    bool // Strict source checking
	MediaHandover   bool // Allow media handover
	PortLatching    bool // Port latching enabled

	// Blocking
	MediaBlocked  bool
	DTMFBlocked   bool
	Silenced      bool

	// T.38
	T38Enabled    bool
	T38Gateway    bool

	// SRTP crypto contexts (populated when SDES or DTLS keys are available)
	Crypto *LegCrypto

	// ICE agent for this leg (nil when ICE is not negotiated or removed)
	ICEAgent *ICESessionAgent
}

// SetDTLSKeys creates SRTP/SRTCP crypto contexts from DTLS-extracted keys.
// Called after a DTLS handshake completes to enable encrypted media relay.
func (cl *CallLeg) SetDTLSKeys(localKey, localSalt, remoteKey, remoteSalt []byte) error {
	crypto, err := NewLegCryptoFromKeys(remoteKey, remoteSalt, localKey, localSalt)
	if err != nil {
		return err
	}
	cl.mu.Lock()
	cl.Crypto = crypto
	cl.mu.Unlock()
	return nil
}

// SetRemoteAddr sets the remote IP and port (thread-safe).
func (cl *CallLeg) SetRemoteAddr(ip net.IP, port int) {
	cl.mu.Lock()
	cl.IP = ip
	cl.Port = port
	cl.mu.Unlock()
}

// SnapshotRemoteAddr returns a thread-safe snapshot of the leg's remote address.
func (cl *CallLeg) SnapshotRemoteAddr() (ip net.IP, rtpPort, rtcpPort int) {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	return cloneIP(cl.IP), cl.Port, cl.RTCPPort
}

// SetMediaBlocked sets the media blocked flag (thread-safe).
func (cl *CallLeg) SetMediaBlocked(blocked bool) {
	cl.mu.Lock()
	cl.MediaBlocked = blocked
	cl.mu.Unlock()
}

// CallLegStats holds a snapshot of leg counters (read via atomics).
type CallLegStats struct {
	PacketsSent uint64
	PacketsRecv uint64
	BytesSent   uint64
	BytesRecv   uint64
}

// LoadStats returns a snapshot of the leg's counters using atomic loads.
func (cl *CallLeg) LoadStats() CallLegStats {
	return CallLegStats{
		PacketsSent: atomic.LoadUint64(&cl.PacketsSent),
		PacketsRecv: atomic.LoadUint64(&cl.PacketsRecv),
		BytesSent:   atomic.LoadUint64(&cl.BytesSent),
		BytesRecv:   atomic.LoadUint64(&cl.BytesRecv),
	}
}

// ICECredentials holds ICE authentication credentials
type ICECredentials struct {
	Username string
	Password string
	Lite     bool
}

// SRTPParameters holds SRTP encryption parameters
type SRTPParameters struct {
	CryptoSuite string
	MasterKey   []byte
	MasterSalt  []byte
	DTLS        bool
	Fingerprint string
	Setup       string // actpass, active, passive
}

// CodecInfo represents codec information
type CodecInfo struct {
	PayloadType uint8
	Name        string
	ClockRate   uint32
	Channels    int
	Fmtp        string
}

// SessionStats holds session statistics
type SessionStats struct {
	StartTime         time.Time
	ConnectTime       time.Time
	EndTime           time.Time
	Duration          time.Duration
	CallerPacketsSent uint64
	CallerPacketsRecv uint64
	CallerBytesent    uint64
	CallerBytesRecv   uint64
	CalleePacketsSent uint64
	CalleePacketsRecv uint64
	CalleeBytesent    uint64
	CalleeBytesRecv   uint64
	PacketLossRate    float64
	AvgJitter         float64
	MaxJitter         float64
	RTT               float64
	MOS               float64
}

// MediaSession represents an active media session
type MediaSession struct {
	ID           string
	CallID       string
	FromTag      string
	ToTag        string
	ViaBranch    string
	State        SessionState
	CallerLeg    *CallLeg
	CalleeLeg    *CallLeg
	SSRCToLeg    map[uint32]*CallLeg
	Stats        *SessionStats
	JitterBuf    *JitterBuffer
	FECHandler   *FECHandler
	RTCPHandler  *RTCPSessionHandler
	Recording    *SessionRecording
	CreatedAt    time.Time
	UpdatedAt    time.Time
	Flags        map[string]bool
	Metadata     map[string]string
	mu           sync.RWMutex

	// rtpengine-compatible session fields
	Legs         map[string]*CallLeg // Label -> CallLeg mapping for multi-leg support
	TOS          int                 // TOS/DSCP value (-1 = not set)
	MediaTimeout int                 // Media inactivity timeout in seconds
	DeleteDelay  int                 // Delay before delete in seconds

	// SIPREC support
	SIPREC          bool
	SIPRECMeta      map[string]string

	// Media subscriptions (forked media, SIPREC SRS)
	Subscriptions   map[string]*MediaSubscription

	// Transcoding
	TranscodeCodecs []string
	AlwaysTranscode bool

	// ICE session state
	ICELite       bool
	TrickleICE    bool
	ICEForce      bool
	ICERemove     bool

	// DTLS session state
	DTLSOff     bool
	DTLSPassive bool
	DTLSActive  bool

	// SDES state
	SDESOff  bool
	SDESOnly bool

	// T.38 session state
	T38Enabled  bool
	T38Gateway  bool

	// Loop protection
	LoopProtect bool

	// Media relay (per-session RTP forwarding)
	Relay *MediaRelay

	// Additional media streams (video, application, etc.)
	// Each entry is a stream index → pair of call legs.
	ExtraStreams map[int]*StreamPair
}

// StreamPair holds a caller/callee leg pair for one media stream (e.g., video).
type StreamPair struct {
	CallerLeg *CallLeg
	CalleeLeg *CallLeg
	MediaType MediaType
	Relay     *MediaRelay
}

// SessionRecording holds recording state for a session
type SessionRecording struct {
	Active    bool
	RecordID  string
	StartTime time.Time
	FilePath  string
	Format    string
	Mode      string
}

// Lock acquires the session mutex
func (s *MediaSession) Lock() {
	s.mu.Lock()
}

// Unlock releases the session mutex
func (s *MediaSession) Unlock() {
	s.mu.Unlock()
}

// RLock acquires a read lock on the session mutex
func (s *MediaSession) RLock() {
	s.mu.RLock()
}

// RUnlock releases a read lock on the session mutex
func (s *MediaSession) RUnlock() {
	s.mu.RUnlock()
}

// SessionRegistry manages all active sessions
type SessionRegistry struct {
	sessions      map[string]*MediaSession
	callIDIndex   map[string][]*MediaSession
	fromTagIndex  map[string]*MediaSession
	ssrcIndex     map[uint32]*MediaSession
	mu            sync.RWMutex
	cleanupTicker *time.Ticker
	stopCleanup   chan struct{}
	sessionTTL    time.Duration
	maxSessions    int
	onSessionCreate func(*MediaSession)
	onSessionEnd    func(*MediaSession)
	creationGate    func() bool
	nextMediaPort  atomic.Int32 // hint for AllocateMediaPorts to avoid scanning from bottom
}

// NewSessionRegistry creates a new session registry
func NewSessionRegistry(sessionTTL time.Duration, opts ...func(*SessionRegistry)) *SessionRegistry {
	sr := &SessionRegistry{
		sessions:     make(map[string]*MediaSession),
		callIDIndex:  make(map[string][]*MediaSession),
		fromTagIndex: make(map[string]*MediaSession),
		ssrcIndex:    make(map[uint32]*MediaSession),
		sessionTTL:   sessionTTL,
		stopCleanup:  make(chan struct{}),
	}

	for _, opt := range opts {
		opt(sr)
	}

	// Start cleanup goroutine
	sr.cleanupTicker = time.NewTicker(30 * time.Second)
	go sr.cleanupLoop()

	return sr
}

// WithMaxSessions sets the maximum number of concurrent sessions.
func WithMaxSessions(max int) func(*SessionRegistry) {
	return func(sr *SessionRegistry) { sr.maxSessions = max }
}

// SetSessionCreationGate sets a gate that decides whether new sessions may
// be created. When the gate returns false, CreateSession returns nil.
func (sr *SessionRegistry) SetSessionCreationGate(gate func() bool) {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	sr.creationGate = gate
}

// SetOnSessionCreate sets the callback for session creation.
func (sr *SessionRegistry) SetOnSessionCreate(callback func(*MediaSession)) {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	sr.onSessionCreate = callback
}

// SetOnSessionEnd sets the callback for session termination
func (sr *SessionRegistry) SetOnSessionEnd(callback func(*MediaSession)) {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	sr.onSessionEnd = callback
}

// cleanupLoop removes stale sessions
func (sr *SessionRegistry) cleanupLoop() {
	for {
		select {
		case <-sr.cleanupTicker.C:
			sr.cleanupStaleSessions()
		case <-sr.stopCleanup:
			sr.cleanupTicker.Stop()
			return
		}
	}
}

// cleanupStaleSessions removes sessions that have exceeded TTL.
// Collects stale sessions under the lock, then cleans up outside it
// so Relay.Stop() doesn't block other commands.
func (sr *SessionRegistry) cleanupStaleSessions() {
	sr.mu.Lock()
	var stale []*MediaSession
	now := time.Now()
	for id, session := range sr.sessions {
		session.mu.RLock()
		isStale := session.State == SessionStateTerminated ||
			(session.State != SessionStateActive && now.Sub(session.UpdatedAt) > sr.sessionTTL)
		session.mu.RUnlock()

		if isStale {
			sr.removeIndexesLocked(session)
			delete(sr.sessions, id)
			stale = append(stale, session)
		}
	}
	sr.mu.Unlock()

	for _, session := range stale {
		cleanupSessionResources(session)
	}
}

// CreateSession creates a new media session. Returns nil if the creation
// gate refuses new sessions (e.g. during graceful drain) or the max session
// limit is reached.
func (sr *SessionRegistry) CreateSession(callID, fromTag string) *MediaSession {
	sr.mu.Lock()

	if sr.creationGate != nil && !sr.creationGate() {
		sr.mu.Unlock()
		return nil
	}

	if sr.maxSessions > 0 && len(sr.sessions) >= sr.maxSessions {
		sr.mu.Unlock()
		return nil
	}

	session := &MediaSession{
		ID:           uuid.New().String(),
		CallID:       callID,
		FromTag:      fromTag,
		State:        SessionStateNew,
		SSRCToLeg:    make(map[uint32]*CallLeg),
		Legs:         make(map[string]*CallLeg),
		Stats:        &SessionStats{StartTime: time.Now()},
		Flags:        make(map[string]bool),
		Metadata:     make(map[string]string),
		SIPRECMeta:    make(map[string]string),
		Subscriptions: make(map[string]*MediaSubscription),
		ExtraStreams:  make(map[int]*StreamPair),
		CreatedAt:    time.Now(),
		UpdatedAt:    time.Now(),
		TOS:          -1, // Not set
		MediaTimeout: -1, // Not set
		DeleteDelay:  -1, // Not set
	}

	sr.sessions[session.ID] = session
	sr.callIDIndex[callID] = append(sr.callIDIndex[callID], session)
	sr.fromTagIndex[fromTag] = session
	callback := sr.onSessionCreate
	sr.mu.Unlock()

	if callback != nil {
		callback(session)
	}

	return session
}

// GetSession retrieves a session by ID
func (sr *SessionRegistry) GetSession(sessionID string) (*MediaSession, bool) {
	sr.mu.RLock()
	defer sr.mu.RUnlock()
	session, ok := sr.sessions[sessionID]
	return session, ok
}

// GetSessionByCallID retrieves sessions by Call-ID
func (sr *SessionRegistry) GetSessionByCallID(callID string) []*MediaSession {
	sr.mu.RLock()
	defer sr.mu.RUnlock()
	sessions := sr.callIDIndex[callID]
	result := make([]*MediaSession, len(sessions))
	copy(result, sessions)
	return result
}

// GetSessionByTags retrieves a session by Call-ID and tags.
// Matches from-tag against either stored tag so re-INVITEs and BYEs
// from the callee (whose from-tag is the session's ToTag) find the session.
func (sr *SessionRegistry) GetSessionByTags(callID, fromTag, toTag string) *MediaSession {
	sr.mu.RLock()
	defer sr.mu.RUnlock()

	sessions := sr.callIDIndex[callID]
	for _, session := range sessions {
		session.mu.RLock()
		tagMatch := session.FromTag == fromTag || session.ToTag == fromTag
		toOK := toTag == "" || session.ToTag == toTag || session.FromTag == toTag
		session.mu.RUnlock()
		if tagMatch && toOK {
			return session
		}
	}
	return nil
}

// GetSessionBySSRC retrieves a session by SSRC
func (sr *SessionRegistry) GetSessionBySSRC(ssrc uint32) (*MediaSession, *CallLeg, bool) {
	sr.mu.RLock()
	defer sr.mu.RUnlock()

	session, ok := sr.ssrcIndex[ssrc]
	if !ok {
		return nil, nil, false
	}

	session.mu.RLock()
	leg := session.SSRCToLeg[ssrc]
	session.mu.RUnlock()

	return session, leg, true
}

// UpdateSessionState updates the session state (accepts string to match interface)
func (sr *SessionRegistry) UpdateSessionState(sessionID string, state string) error {
	return sr.UpdateSessionStateTyped(sessionID, SessionState(state))
}

// UpdateSessionStateTyped updates the session state with typed SessionState
func (sr *SessionRegistry) UpdateSessionStateTyped(sessionID string, state SessionState) error {
	sr.mu.RLock()
	session, ok := sr.sessions[sessionID]
	sr.mu.RUnlock()

	if !ok {
		return fmt.Errorf("session not found: %s", sessionID)
	}

	session.mu.Lock()
	oldState := session.State
	session.State = state
	session.UpdatedAt = time.Now()

	if state == SessionStateActive && session.Stats.ConnectTime.IsZero() {
		session.Stats.ConnectTime = time.Now()
	}
	if state == SessionStateTerminated {
		session.Stats.EndTime = time.Now()
		if !session.Stats.ConnectTime.IsZero() {
			session.Stats.Duration = session.Stats.EndTime.Sub(session.Stats.ConnectTime)
		}
	}
	session.mu.Unlock()

	// Trigger callback on termination
	if state == SessionStateTerminated && oldState != SessionStateTerminated {
		sr.mu.RLock()
		callback := sr.onSessionEnd
		sr.mu.RUnlock()
		if callback != nil {
			go callback(session)
		}
	}

	return nil
}

// SetCallerLeg sets the caller leg for a session, closing the old leg's
// sockets if one existed (prevents leaks on re-INVITE).
func (sr *SessionRegistry) SetCallerLeg(sessionID string, leg *CallLeg) error {
	sr.mu.Lock()
	defer sr.mu.Unlock()

	session, ok := sr.sessions[sessionID]
	if !ok {
		return fmt.Errorf("session not found: %s", sessionID)
	}

	session.mu.Lock()
	oldLeg := session.CallerLeg
	session.CallerLeg = leg
	if leg.SSRC != 0 {
		session.SSRCToLeg[leg.SSRC] = leg
		sr.ssrcIndex[leg.SSRC] = session
	}
	session.UpdatedAt = time.Now()
	session.mu.Unlock()

	if oldLeg != nil && oldLeg != leg {
		closeCallLegExcept(oldLeg, leg)
	}

	return nil
}

// SetCalleeLeg sets the callee leg for a session, closing the old leg's
// sockets if one existed (prevents leaks on re-INVITE).
func (sr *SessionRegistry) SetCalleeLeg(sessionID string, leg *CallLeg) error {
	sr.mu.Lock()
	defer sr.mu.Unlock()

	session, ok := sr.sessions[sessionID]
	if !ok {
		return fmt.Errorf("session not found: %s", sessionID)
	}

	session.mu.Lock()
	oldLeg := session.CalleeLeg
	session.CalleeLeg = leg
	session.ToTag = leg.Tag
	if leg.SSRC != 0 {
		session.SSRCToLeg[leg.SSRC] = leg
		sr.ssrcIndex[leg.SSRC] = session
	}
	session.UpdatedAt = time.Now()
	session.mu.Unlock()

	if oldLeg != nil && oldLeg != leg {
		closeCallLegExcept(oldLeg, leg)
	}

	return nil
}

// RegisterSSRC registers an SSRC for a session leg
func (sr *SessionRegistry) RegisterSSRC(sessionID string, ssrc uint32, isCaller bool) error {
	sr.mu.Lock()
	defer sr.mu.Unlock()

	session, ok := sr.sessions[sessionID]
	if !ok {
		return fmt.Errorf("session not found: %s", sessionID)
	}

	session.mu.Lock()
	defer session.mu.Unlock()

	var leg *CallLeg
	if isCaller {
		leg = session.CallerLeg
	} else {
		leg = session.CalleeLeg
	}

	if leg == nil {
		return fmt.Errorf("leg not found for session: %s", sessionID)
	}

	leg.SSRC = ssrc
	session.SSRCToLeg[ssrc] = leg
	sr.ssrcIndex[ssrc] = session

	return nil
}

// DeleteSession removes a session. Indexes are removed under the lock;
// relay stop and connection cleanup happen outside it so other commands
// aren't blocked while goroutines drain.
func (sr *SessionRegistry) DeleteSession(sessionID string) error {
	sr.mu.Lock()
	session, ok := sr.sessions[sessionID]
	if !ok {
		sr.mu.Unlock()
		return fmt.Errorf("session not found: %s", sessionID)
	}
	sr.removeIndexesLocked(session)
	delete(sr.sessions, sessionID)
	sr.mu.Unlock()

	cleanupSessionResources(session)
	return nil
}

// removeIndexesLocked removes a session from all lookup indexes.
// Caller must hold sr.mu write lock.
func (sr *SessionRegistry) removeIndexesLocked(session *MediaSession) {
	sessions := sr.callIDIndex[session.CallID]
	for i, s := range sessions {
		if s.ID == session.ID {
			sr.callIDIndex[session.CallID] = append(sessions[:i], sessions[i+1:]...)
			break
		}
	}
	if len(sr.callIDIndex[session.CallID]) == 0 {
		delete(sr.callIDIndex, session.CallID)
	}
	delete(sr.fromTagIndex, session.FromTag)
	for ssrc := range session.SSRCToLeg {
		delete(sr.ssrcIndex, ssrc)
	}
}

// cleanupSessionResources stops relays and closes connections/ICE agents.
// Must be called outside the registry lock.
func cleanupSessionResources(session *MediaSession) {
	if session.Relay != nil {
		session.Relay.Stop()
	}

	// Stop any forked media subscriptions (SIPREC SRS forks)
	session.mu.Lock()
	subs := make([]*MediaSubscription, 0, len(session.Subscriptions))
	for _, sub := range session.Subscriptions {
		subs = append(subs, sub)
	}
	session.Subscriptions = nil
	session.mu.Unlock()
	for _, sub := range subs {
		sub.Stop(nil)
	}
	for _, sp := range session.ExtraStreams {
		if sp.Relay != nil {
			sp.Relay.Stop()
		}
	}

	session.mu.Lock()
	session.Relay = nil
	for _, leg := range []*CallLeg{session.CallerLeg, session.CalleeLeg} {
		if leg == nil {
			continue
		}
		closeCallLeg(leg)
	}
	session.mu.Unlock()
}

// closeCallLegExcept closes an old leg's resources, skipping any sockets
// that the new leg is reusing (re-INVITE port reuse).
func closeCallLegExcept(old, keep *CallLeg) {
	if old.ICEAgent != nil {
		old.ICEAgent.Close()
	}
	if old.Conn != nil && (keep == nil || old.Conn != keep.Conn) {
		old.Conn.Close()
	}
	if old.RTCPConn != nil && (keep == nil || old.RTCPConn != keep.RTCPConn) {
		old.RTCPConn.Close()
	}
}

// closeCallLeg closes a leg's sockets and ICE agent.
func closeCallLeg(leg *CallLeg) {
	if leg.ICEAgent != nil {
		leg.ICEAgent.Close()
	}
	if leg.Conn != nil {
		leg.Conn.Close()
	}
	if leg.RTCPConn != nil {
		leg.RTCPConn.Close()
	}
}

// ListSessions returns all active sessions
func (sr *SessionRegistry) ListSessions() []*MediaSession {
	sr.mu.RLock()
	defer sr.mu.RUnlock()

	sessions := make([]*MediaSession, 0, len(sr.sessions))
	for _, session := range sr.sessions {
		sessions = append(sessions, session)
	}
	return sessions
}

// GetActiveCount returns the number of active sessions
func (sr *SessionRegistry) GetActiveCount() int {
	sr.mu.RLock()
	defer sr.mu.RUnlock()

	count := 0
	for _, session := range sr.sessions {
		session.mu.RLock()
		if session.State == SessionStateActive {
			count++
		}
		session.mu.RUnlock()
	}
	return count
}

// GetTotalCount returns total number of sessions (all states)
func (sr *SessionRegistry) GetTotalCount() int {
	sr.mu.RLock()
	defer sr.mu.RUnlock()
	return len(sr.sessions)
}

// GetStats returns aggregate statistics
func (sr *SessionRegistry) GetStats() map[string]interface{} {
	sr.mu.RLock()
	defer sr.mu.RUnlock()

	stats := map[string]interface{}{
		"total_sessions":  len(sr.sessions),
		"active_sessions": 0,
		"pending_sessions": 0,
		"terminated_sessions": 0,
	}

	for _, session := range sr.sessions {
		session.mu.RLock()
		switch session.State {
		case SessionStateActive:
			stats["active_sessions"] = stats["active_sessions"].(int) + 1
		case SessionStatePending, SessionStateNew:
			stats["pending_sessions"] = stats["pending_sessions"].(int) + 1
		case SessionStateTerminated:
			stats["terminated_sessions"] = stats["terminated_sessions"].(int) + 1
		}
		session.mu.RUnlock()
	}

	return stats
}

// UpdateLegStats updates statistics for a call leg.
// Uses atomic stores to stay consistent with the atomic adds in media_relay.
func (session *MediaSession) UpdateLegStats(ssrc uint32, packetsSent, packetsRecv uint64, bytesSent, bytesRecv uint64) {
	session.mu.Lock()
	defer session.mu.Unlock()

	leg, ok := session.SSRCToLeg[ssrc]
	if !ok {
		return
	}

	atomic.StoreUint64(&leg.PacketsSent, packetsSent)
	atomic.StoreUint64(&leg.PacketsRecv, packetsRecv)
	atomic.StoreUint64(&leg.BytesSent, bytesSent)
	atomic.StoreUint64(&leg.BytesRecv, bytesRecv)
	leg.mu.Lock()
	leg.LastActivity = time.Now()
	leg.mu.Unlock()
}

// SetFlag sets a session flag
func (session *MediaSession) SetFlag(name string, value bool) {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.Flags[name] = value
}

// GetFlag gets a session flag
func (session *MediaSession) GetFlag(name string) bool {
	session.mu.RLock()
	defer session.mu.RUnlock()
	return session.Flags[name]
}

// SetMetadata sets session metadata
func (session *MediaSession) SetMetadata(key, value string) {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.Metadata[key] = value
}

// GetMetadata gets session metadata
func (session *MediaSession) GetMetadata(key string) string {
	session.mu.RLock()
	defer session.mu.RUnlock()
	return session.Metadata[key]
}

// GetLegByLabel retrieves a leg by its label
func (session *MediaSession) GetLegByLabel(label string) *CallLeg {
	session.mu.RLock()
	defer session.mu.RUnlock()
	return session.Legs[label]
}

// SetLegByLabel sets a leg with a specific label
func (session *MediaSession) SetLegByLabel(label string, leg *CallLeg) {
	session.mu.Lock()
	defer session.mu.Unlock()
	leg.Label = label
	session.Legs[label] = leg
}

// GetLegByTag retrieves a leg by its tag
func (session *MediaSession) GetLegByTag(tag string) *CallLeg {
	session.mu.RLock()
	defer session.mu.RUnlock()
	if session.CallerLeg != nil && session.CallerLeg.Tag == tag {
		return session.CallerLeg
	}
	if session.CalleeLeg != nil && session.CalleeLeg.Tag == tag {
		return session.CalleeLeg
	}
	// Check labeled legs
	for _, leg := range session.Legs {
		if leg.Tag == tag {
			return leg
		}
	}
	return nil
}

// ApplySessionFlags applies flags from ParsedFlags to the session
func (session *MediaSession) ApplySessionFlags(tos, mediaTimeout, deleteDelay int, siprec, t38, t38Gateway, iceLite, trickleICE, iceForce, iceRemove, dtlsOff, dtlsPassive, dtlsActive, sdesOff, sdesOnly, loopProtect, alwaysTranscode bool) {
	session.mu.Lock()
	defer session.mu.Unlock()

	if tos >= 0 {
		session.TOS = tos
	}
	if mediaTimeout >= 0 {
		session.MediaTimeout = mediaTimeout
	}
	if deleteDelay >= 0 {
		session.DeleteDelay = deleteDelay
	}

	session.SIPREC = siprec
	session.T38Enabled = t38
	session.T38Gateway = t38Gateway
	session.ICELite = iceLite
	session.TrickleICE = trickleICE
	session.ICEForce = iceForce
	session.ICERemove = iceRemove
	session.DTLSOff = dtlsOff
	session.DTLSPassive = dtlsPassive
	session.DTLSActive = dtlsActive
	session.SDESOff = sdesOff
	session.SDESOnly = sdesOnly
	session.LoopProtect = loopProtect
	session.AlwaysTranscode = alwaysTranscode
}

// Stop stops the session registry
func (sr *SessionRegistry) Stop() {
	close(sr.stopCleanup)

	sr.mu.Lock()
	all := make([]*MediaSession, 0, len(sr.sessions))
	for id, session := range sr.sessions {
		sr.removeIndexesLocked(session)
		delete(sr.sessions, id)
		all = append(all, session)
	}
	sr.mu.Unlock()

	for _, session := range all {
		cleanupSessionResources(session)
	}
}

// AllocateMediaPorts allocates RTP/RTCP port pairs for a session.
// Starts scanning from a remembered hint so busy ports aren't re-probed
// on every call, and recently freed ports aren't immediately reused.
func (sr *SessionRegistry) AllocateMediaPorts(localIP string, minPort, maxPort int) (rtpPort, rtcpPort int, rtpConn, rtcpConn *net.UDPConn, err error) {
	ip := net.ParseIP(localIP)
	start := int(sr.nextMediaPort.Load())
	if start < minPort || start >= maxPort {
		start = minPort
	}
	// Ensure even start
	if start%2 != 0 {
		start++
	}

	// Scan from hint up to the top of the range, then wrap around to the
	// bottom. When the hint is the range start, the wrap-around scan is a
	// no-op.
	for _, scan := range []struct{ base, end int }{
		{start, maxPort},
		{minPort, start},
	} {
		base := scan.base
		if base%2 != 0 {
			base++
		}
		if base >= scan.end {
			continue
		}
		for port := base; port < scan.end; port += 2 {
			rtpConn, err = net.ListenUDP("udp", &net.UDPAddr{IP: ip, Port: port})
			if err != nil {
				continue
			}
			rtcpConn, err = net.ListenUDP("udp", &net.UDPAddr{IP: ip, Port: port + 1})
			if err != nil {
				rtpConn.Close()
				continue
			}
			sr.nextMediaPort.Store(int32(port + 2))
			return port, port + 1, rtpConn, rtcpConn, nil
		}
	}

	return 0, 0, nil, nil, fmt.Errorf("no available port pair in range %d-%d", minPort, maxPort)
}
