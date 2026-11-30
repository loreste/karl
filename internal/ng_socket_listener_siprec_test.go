package internal

import (
	"encoding/xml"
	"strings"
	"sync"
	"testing"
	"time"

	ng "karl/internal/ng_protocol"
)

// ---------- shared fixtures and helpers ----------

// newSIPRECFixture creates an NGSocketListener wired to a session registry
// and a SIPREC recorder rooted in a temp dir.
func newSIPRECFixture(t *testing.T) (*NGSocketListener, *SessionRegistry, *SIPRECRecorder) {
	t.Helper()

	registry := NewSessionRegistry(time.Hour)
	t.Cleanup(func() { registry.Stop() })

	recorder := NewSIPRECRecorder(&RecordingConfig{
		Enabled:  true,
		BasePath: t.TempDir(),
		Format:   "wav",
		Mode:     "mixed",
	})

	listener := NewNGSocketListener(&Config{}, registry)
	listener.SetSIPRECRecorder(recorder)

	return listener, registry, recorder
}

func req(callID string) *ng.NGRequest {
	return &ng.NGRequest{CallID: callID}
}

func mustOK(t *testing.T, resp *ng.NGResponse, msg string) {
	t.Helper()
	if resp == nil || resp.Result != ng.ResultOK {
		reason := ""
		if resp != nil {
			reason = resp.ErrorReason
		}
		t.Fatalf("%s: expected ok, got %v (reason: %s)", msg, resp, reason)
	}
}

func mustError(t *testing.T, resp *ng.NGResponse, reason, msg string) {
	t.Helper()
	if resp == nil || resp.Result != ng.ResultError {
		t.Fatalf("%s: expected error, got %v", msg, resp)
	}
	if reason != "" && resp.ErrorReason != reason {
		t.Fatalf("%s: expected reason %q, got %q", msg, reason, resp.ErrorReason)
	}
}

// mustData extracts the test-visible recorder/registry from the listener.
func fixture(f *NGSocketListener) (*SessionRegistry, *SIPRECRecorder) {
	return f.sessionRegistry, f.siprecRecorder
}

// startThroughListener creates the NG session, flags it for SIPREC and drives
// start recording. Returns the NG session and the SIPREC session.
func startThroughListener(t *testing.T, listener *NGSocketListener, callID, fromTag string) (*MediaSession, *SIPRECSession) {
	t.Helper()
	registry, _ := fixture(listener)

	session := registry.CreateSession(callID, fromTag)
	if session == nil {
		t.Fatal("failed to create session")
	}
	session.SIPREC = true

	resp, err := listener.handleStartRecording(req(callID))
	if err != nil {
		t.Fatalf("handleStartRecording returned error: %v", err)
	}
	mustOK(t, resp, "start recording")

	_, recorder := fixture(listener)
	sessions := recorder.GetSessionByCallID(callID)
	if len(sessions) != 1 {
		t.Fatalf("expected 1 SIPREC session after start, got %d", len(sessions))
	}
	return session, sessions[0]
}

// ---------- base coverage ----------

func TestHandleStartRecordingCreatesSIPRECSession(t *testing.T) {
	listener, registry, recorder := newSIPRECFixture(t)
	session := registry.CreateSession("call-sip-001", "from-tag-1")
	session.SIPREC = true
	session.SetMetadata("siprec-user", "alice")
	session.SetMetadata("siprec-calledTo", "bob")
	session.SIPRECMeta = map[string]string{"held-by": "meetme"}

	resp, err := listener.handleStartRecording(req("call-sip-001"))
	if err != nil {
		t.Fatalf("handleStartRecording returned error: %v", err)
	}
	mustOK(t, resp, "start recording")

	if !session.GetFlag("recording") {
		t.Error("expected session recording flag to be set")
	}

	sessions := recorder.GetSessionByCallID("call-sip-001")
	if len(sessions) != 1 {
		t.Fatalf("expected 1 SIPREC session, got %d", len(sessions))
	}
	siprecSession := sessions[0]

	if siprecSession.CallID != "call-sip-001" {
		t.Errorf("expected call-id call-sip-001, got %s", siprecSession.CallID)
	}
	if siprecSession.Status != SIPRECStatusActive {
		t.Errorf("expected status active, got %s", siprecSession.Status)
	}
	if siprecSession.Metadata["user"] != "alice" {
		t.Errorf("expected siprec user metadata alice, got %q", siprecSession.Metadata["user"])
	}
	if siprecSession.Metadata["calledTo"] != "bob" {
		t.Errorf("expected siprec calledTo metadata bob, got %q", siprecSession.Metadata["calledTo"])
	}
	if siprecSession.Metadata["held-by"] != "meetme" {
		t.Errorf("expected SIPRECMeta held-by meetme, got %q", siprecSession.Metadata["held-by"])
	}

	if resp.Extra["siprec-session-id"] != siprecSession.ID {
		t.Errorf("expected response to carry siprec-session-id %s, got %v", siprecSession.ID, resp.Extra["siprec-session-id"])
	}
	if session.GetMetadata("siprec_session_id") != siprecSession.ID {
		t.Errorf("expected session metadata siprec_session_id %s, got %s", siprecSession.ID, session.GetMetadata("siprec_session_id"))
	}
}

func TestHandleStartRecordingWithoutSIPRECFlag(t *testing.T) {
	listener, registry, recorder := newSIPRECFixture(t)
	session := registry.CreateSession("call-nosip-002", "from-tag-2")
	session.SIPREC = false

	resp, err := listener.handleStartRecording(req("call-nosip-002"))
	if err != nil {
		t.Fatalf("handleStartRecording returned error: %v", err)
	}
	mustOK(t, resp, "start recording")

	if len(recorder.GetSessionByCallID("call-nosip-002")) != 0 {
		t.Error("expected no SIPREC session when SIPREC flag is off")
	}
	if _, ok := resp.Extra["siprec-session-id"]; ok {
		t.Error("expected no siprec-session-id in response")
	}
}

func TestHandleStartRecordingNotFound(t *testing.T) {
	listener, _, _ := newSIPRECFixture(t)

	resp, err := listener.handleStartRecording(req("call-missing"))
	if err != nil {
		t.Fatalf("handleStartRecording returned error: %v", err)
	}
	mustError(t, resp, ng.ErrReasonNotFound, "start recording")
}

func TestHandleStopRecordingStopsSIPRECSession(t *testing.T) {
	listener, _, recorder := newSIPRECFixture(t)
	session, siprecSession := startThroughListener(t, listener, "call-stop-003", "from-tag-3")

	resp, err := listener.handleStopRecording(req("call-stop-003"))
	if err != nil {
		t.Fatalf("handleStopRecording returned error: %v", err)
	}
	mustOK(t, resp, "stop recording")

	if session.GetFlag("recording") {
		t.Error("expected recording flag cleared")
	}

	stopped, ok := recorder.GetSession(siprecSession.ID)
	if !ok {
		t.Fatal("SIPREC session should still exist after stop")
	}
	if stopped.Status != SIPRECStatusComplete {
		t.Errorf("expected status complete, got %s", stopped.Status)
	}
	if session.GetMetadata("siprec_session_id") != "" {
		t.Error("expected siprec_session_id metadata to be cleared")
	}
}

func TestHandlePauseRecordingPausesSIPRECSession(t *testing.T) {
	listener, _, recorder := newSIPRECFixture(t)
	session, siprecSession := startThroughListener(t, listener, "call-pause-004", "from-tag-4")

	resp, err := listener.handlePauseRecording(req("call-pause-004"))
	if err != nil {
		t.Fatalf("handlePauseRecording returned error: %v", err)
	}
	mustOK(t, resp, "pause recording")

	if !session.GetFlag("recording_paused") {
		t.Error("expected recording_paused flag to be set")
	}

	paused, ok := recorder.GetSession(siprecSession.ID)
	if !ok {
		t.Fatal("SIPREC session should still exist after pause")
	}
	if paused.Status != SIPRECStatusPaused {
		t.Errorf("expected status paused, got %s", paused.Status)
	}
}

func TestHandleSIPRECReturnsSessionInfo(t *testing.T) {
	listener, registry, recorder := newSIPRECFixture(t)
	session := registry.CreateSession("call-query-005", "from-tag-5")
	session.SIPREC = true
	session.SetMetadata("siprec-user", "alice")

	if _, err := listener.handleStartRecording(req("call-query-005")); err != nil {
		t.Fatalf("start failed: %v", err)
	}
	siprecSession := recorder.GetSessionByCallID("call-query-005")[0]

	resp, err := listener.handleSIPREC(req("call-query-005"))
	if err != nil {
		t.Fatalf("handleSIPREC returned error: %v", err)
	}
	mustOK(t, resp, "siprec")

	if resp.Extra["siprec-session-id"] != siprecSession.ID {
		t.Errorf("expected siprec-session-id %s, got %v", siprecSession.ID, resp.Extra["siprec-session-id"])
	}
	if resp.Extra["call-id"] != "call-query-005" {
		t.Errorf("expected call-id call-query-005, got %v", resp.Extra["call-id"])
	}
	if resp.Extra["status"] != string(SIPRECStatusActive) {
		t.Errorf("expected status active, got %v", resp.Extra["status"])
	}

	xmlStr, ok := resp.Extra["metadata-xml"].(string)
	if !ok {
		t.Fatalf("expected metadata-xml string, got %T", resp.Extra["metadata-xml"])
	}
	var doc struct {
		XMLName xml.Name `xml:"recording"`
	}
	if err := xml.Unmarshal([]byte(xmlStr), &doc); err != nil {
		t.Fatalf("metadata-xml is not valid XML: %v\n%s", err, xmlStr)
	}
	if doc.XMLName.Local != "recording" {
		t.Errorf("expected root element recording, got %s", doc.XMLName.Local)
	}
	if !strings.Contains(xmlStr, siprecSession.SessionID) {
		t.Errorf("metadata XML should contain session id %s:\n%s", siprecSession.SessionID, xmlStr)
	}
}

func TestHandleSIPRECWithoutRecorder(t *testing.T) {
	registry := NewSessionRegistry(time.Hour)
	t.Cleanup(func() { registry.Stop() })
	listener := NewNGSocketListener(&Config{}, registry)
	// Deliberately no SetSIPRECRecorder

	session := registry.CreateSession("call-norec-006", "from-tag-6")
	session.SIPREC = true

	resp, err := listener.handleSIPREC(req("call-norec-006"))
	if err != nil {
		t.Fatalf("handleSIPREC returned error: %v", err)
	}
	mustError(t, resp, "SIPREC not available", "siprec")
}

func TestHandleSIPRECNotFound(t *testing.T) {
	listener, _, _ := newSIPRECFixture(t)

	resp, err := listener.handleSIPREC(req("call-ghost-007"))
	if err != nil {
		t.Fatalf("handleSIPREC returned error: %v", err)
	}
	mustError(t, resp, ng.ErrReasonNotFound, "siprec")
}

func TestHandleSIPRECMissingCallID(t *testing.T) {
	listener, _, _ := newSIPRECFixture(t)

	resp, err := listener.handleSIPREC(&ng.NGRequest{})
	if err != nil {
		t.Fatalf("handleSIPREC returned error: %v", err)
	}
	mustError(t, resp, ng.ErrReasonMissingParam+": call-id", "siprec")
}

func TestHandleDeleteStopsSIPRECSession(t *testing.T) {
	listener, registry, recorder := newSIPRECFixture(t)
	_, siprecSession := startThroughListener(t, listener, "call-delete-008", "from-tag-8")

	resp, err := listener.handleDelete(req("call-delete-008"))
	if err != nil {
		t.Fatalf("handleDelete returned error: %v", err)
	}
	mustOK(t, resp, "delete")

	if sessions := recorder.GetSessionByCallID("call-delete-008"); len(sessions) != 0 {
		t.Error("expected SIPREC session to be removed after delete")
	}
	if _, ok := recorder.GetSession(siprecSession.ID); ok {
		t.Error("expected SIPREC session to be removed")
	}
	if remaining := registry.GetSessionByCallID("call-delete-008"); len(remaining) != 0 {
		t.Errorf("expected NG session deleted, got %d remaining", len(remaining))
	}
}

func TestCollectSIPRECMetadata(t *testing.T) {
	listener, registry, _ := newSIPRECFixture(t)
	session := registry.CreateSession("call-meta-009", "from-tag-9")
	session.SIPREC = true
	session.SetMetadata("siprec-user", "alice")
	session.SetMetadata("siprec-calledTo", "bob")
	session.SetMetadata("other-key", "ignored")
	session.SIPRECMeta = map[string]string{
		"user":     "override-should-not-leak-over-prefixed", // prefixed wins
		"call-leg": "leg-a",
	}

	metadata := listener.collectSIPRECMetadata(session)

	if metadata["user"] != "alice" {
		t.Errorf("expected siprec- prefixed metadata to win, got %q", metadata["user"])
	}
	if metadata["calledTo"] != "bob" {
		t.Errorf("expected calledTo bob, got %q", metadata["calledTo"])
	}
	if metadata["call-leg"] != "leg-a" {
		t.Errorf("expected call-leg leg-a, got %q", metadata["call-leg"])
	}
	if _, ok := metadata["other-key"]; ok {
		t.Error("expected non siprec- prefixed keys to be excluded")
	}
}

func TestSIPRECRecorderNilConfig(t *testing.T) {
	recorder := NewSIPRECRecorder(nil)
	if recorder == nil {
		t.Fatal("NewSIPRECRecorder(nil) returned nil")
	}

	session, err := recorder.StartRecording("call-nil-010", map[string]string{"user": "alice"})
	if err != nil {
		t.Fatalf("StartRecording failed with default config: %v", err)
	}
	if session == nil {
		t.Fatal("expected session")
	}
	if session.Recording == nil {
		t.Fatal("expected recording info to be initialized")
	}
	if session.Recording.FilePath == "" {
		t.Error("expected file path to be set from default config")
	}
	if session.Recording.Format == "" || session.Recording.Mode == "" {
		t.Error("expected default format/mode to be set")
	}
}

func TestSIPRECRecorderCloseStopsActiveSessions(t *testing.T) {
	recorder := NewSIPRECRecorder(&RecordingConfig{
		Enabled:  true,
		BasePath: t.TempDir(),
		Format:   "wav",
		Mode:     "mixed",
	})

	session, err := recorder.StartRecording("call-close-011", map[string]string{"user": "alice"})
	if err != nil {
		t.Fatalf("StartRecording failed: %v", err)
	}
	if err := recorder.PauseRecording(session.ID); err != nil {
		t.Fatalf("PauseRecording failed: %v", err)
	}

	recorder.Close()

	closed, ok := recorder.GetSession(session.ID)
	if !ok {
		t.Fatal("expected session to still exist after Close")
	}
	if closed.Status != SIPRECStatusComplete {
		t.Errorf("expected status complete after Close, got %s", closed.Status)
	}
	if closed.Recording.Active {
		t.Error("expected recording to be inactive after Close")
	}
}

func TestHandleStartRecordingDefaultCommand(t *testing.T) {
	listener, _, _ := newSIPRECFixture(t)

	for _, cmd := range []string{ng.CmdStartRecording, ng.CmdStopRecording, ng.CmdPauseRecording, ng.CmdSIPREC} {
		if _, ok := listener.handlers[cmd]; !ok {
			t.Errorf("expected handler registered for %s", cmd)
		}
	}
}

// ---------- edge cases ----------

func TestHandleStartRecordingTwiceDoesNotOrphanSession(t *testing.T) {
	listener, _, recorder := newSIPRECFixture(t)
	session, siprecSession := startThroughListener(t, listener, "call-twice-012", "from-tag-12")

	resp, err := listener.handleStartRecording(req("call-twice-012"))
	if err != nil {
		t.Fatalf("handleStartRecording returned error: %v", err)
	}
	mustError(t, resp, "SIPREC session already active for call-id", "second start recording")

	sessions := recorder.GetSessionByCallID("call-twice-012")
	if len(sessions) != 1 {
		t.Fatalf("expected 1 SIPREC session after double start, got %d", len(sessions))
	}
	if sessions[0].ID != siprecSession.ID {
		t.Errorf("expected the original session to survive, got %s", sessions[0].ID)
	}
	if session.GetMetadata("siprec_session_id") != siprecSession.ID {
		t.Error("expected metadata siprec_session_id to remain unchanged")
	}
}

func TestHandleStartRecordingWithStaleMetadata(t *testing.T) {
	listener, registry, recorder := newSIPRECFixture(t)
	session := registry.CreateSession("call-stale-013", "from-tag-13")
	session.SIPREC = true
	session.SetMetadata("siprec_session_id", "siprec-stale-999")

	resp, err := listener.handleStartRecording(req("call-stale-013"))
	if err != nil {
		t.Fatalf("handleStartRecording returned error: %v", err)
	}
	mustOK(t, resp, "start recording with stale metadata")

	sessions := recorder.GetSessionByCallID("call-stale-013")
	if len(sessions) != 1 {
		t.Fatalf("expected 1 fresh SIPREC session, got %d", len(sessions))
	}
	if session.GetMetadata("siprec_session_id") != sessions[0].ID {
		t.Errorf("expected metadata refreshed to %s, got %s", sessions[0].ID, session.GetMetadata("siprec_session_id"))
	}
}

func TestHandleStartRecordingFlagOnWithoutRecorder(t *testing.T) {
	registry := NewSessionRegistry(time.Hour)
	t.Cleanup(func() { registry.Stop() })
	listener := NewNGSocketListener(&Config{}, registry)
	// Deliberately no SetSIPRECRecorder — recorder is nil

	session := registry.CreateSession("call-norec2-014", "from-tag-14")
	session.SIPREC = true

	resp, err := listener.handleStartRecording(req("call-norec2-014"))
	if err != nil {
		t.Fatalf("handleStartRecording returned error: %v", err)
	}
	mustOK(t, resp, "start recording without recorder")

	if !session.GetFlag("recording") {
		t.Error("expected recording flag to be set")
	}
	if _, ok := resp.Extra["siprec-session-id"]; ok {
		t.Error("expected no siprec-session-id without recorder")
	}
}

func TestHandleStartRecordingEmptyMetadata(t *testing.T) {
	listener, _, recorder := newSIPRECFixture(t)
	_, siprecSession := startThroughListener(t, listener, "call-empty-015", "from-tag-15")

	if siprecSession.Status != SIPRECStatusActive {
		t.Errorf("expected status active, got %s", siprecSession.Status)
	}
	if len(siprecSession.Metadata) != 0 {
		t.Errorf("expected empty metadata, got %v", siprecSession.Metadata)
	}
	if len(recorder.GetSessionByCallID("call-empty-015")) != 1 {
		t.Error("expected exactly one SIPREC session for the call")
	}
}

func TestHandlePauseRecordingWithoutSIPRECSession(t *testing.T) {
	listener, registry, _ := newSIPRECFixture(t)
	session := registry.CreateSession("call-pause-noop-016", "from-tag-16")
	session.SIPREC = false

	resp, err := listener.handleStartRecording(req("call-pause-noop-016"))
	if err != nil {
		t.Fatalf("handleStartRecording returned error: %v", err)
	}
	mustOK(t, resp, "start recording")

	resp, err = listener.handlePauseRecording(req("call-pause-noop-016"))
	if err != nil {
		t.Fatalf("handlePauseRecording returned error: %v", err)
	}
	mustOK(t, resp, "pause recording without SIPREC session")
}

func TestHandlePauseRecordingTwiceFails(t *testing.T) {
	listener, _, recorder := newSIPRECFixture(t)
	_, siprecSession := startThroughListener(t, listener, "call-pause-twice-017", "from-tag-17")

	resp, err := listener.handlePauseRecording(req("call-pause-twice-017"))
	if err != nil {
		t.Fatalf("handlePauseRecording returned error: %v", err)
	}
	mustOK(t, resp, "first pause")

	resp, err = listener.handlePauseRecording(req("call-pause-twice-017"))
	if err != nil {
		t.Fatalf("handlePauseRecording returned error: %v", err)
	}
	mustError(t, resp, "cannot pause session in status: paused", "second pause must fail")

	paused, ok := recorder.GetSession(siprecSession.ID)
	if !ok {
		t.Fatal("session should still exist")
	}
	if paused.Status != SIPRECStatusPaused {
		t.Errorf("expected status paused, got %s", paused.Status)
	}
}

func TestHandleStopRecordingTwiceIsIdempotent(t *testing.T) {
	listener, _, recorder := newSIPRECFixture(t)
	session, siprecSession := startThroughListener(t, listener, "call-stop-twice-018", "from-tag-18")

	resp, err := listener.handleStopRecording(req("call-stop-twice-018"))
	if err != nil {
		t.Fatalf("handleStopRecording returned error: %v", err)
	}
	mustOK(t, resp, "first stop")

	resp, err = listener.handleStopRecording(req("call-stop-twice-018"))
	if err != nil {
		t.Fatalf("handleStopRecording returned error: %v", err)
	}
	mustOK(t, resp, "second stop must succeed")

	stopped, ok := recorder.GetSession(siprecSession.ID)
	if !ok {
		t.Fatal("session should still exist")
	}
	if stopped.Status != SIPRECStatusComplete {
		t.Errorf("expected status complete, got %s", stopped.Status)
	}
	if session.GetMetadata("siprec_session_id") != "" {
		t.Error("expected metadata to remain cleared")
	}
}

func TestHandleStopRecordingWithStaleMetadata(t *testing.T) {
	listener, registry, _ := newSIPRECFixture(t)
	session := registry.CreateSession("call-stale-019", "from-tag-19")
	session.SIPREC = true
	session.SetMetadata("siprec_session_id", "siprec-stale-777")

	resp, err := listener.handleStopRecording(req("call-stale-019"))
	if err != nil {
		t.Fatalf("handleStopRecording returned error: %v", err)
	}
	mustOK(t, resp, "stop recording with stale metadata")
	if session.GetMetadata("siprec_session_id") != "" {
		t.Error("expected stale metadata to be cleared")
	}
}

func TestHandleSIPRECPicksLatestSession(t *testing.T) {
	listener, registry, recorder := newSIPRECFixture(t)
	session := registry.CreateSession("call-latest-020", "from-tag-20")
	session.SIPREC = true

	older, err := recorder.StartRecording("call-latest-020", nil)
	if err != nil {
		t.Fatal(err)
	}
	newer, err := recorder.StartRecording("call-latest-020", nil)
	if err != nil {
		t.Fatal(err)
	}
	newer.StartTime = older.StartTime.Add(time.Hour)
	// Simulate the listener tracking the newer session
	session.SetMetadata("siprec_session_id", newer.ID)

	resp, err := listener.handleSIPREC(req("call-latest-020"))
	if err != nil {
		t.Fatalf("handleSIPREC returned error: %v", err)
	}
	mustOK(t, resp, "siprec query")

	if resp.Extra["siprec-session-id"] != newer.ID {
		t.Errorf("expected latest session %s, got %v", newer.ID, resp.Extra["siprec-session-id"])
	}
}

func TestHandleDeleteWithoutRecorder(t *testing.T) {
	registry := NewSessionRegistry(time.Hour)
	t.Cleanup(func() { registry.Stop() })
	listener := NewNGSocketListener(&Config{}, registry)
	// No recorder wired

	session := registry.CreateSession("call-del-norec-021", "from-tag-21")
	session.SIPREC = true

	resp, err := listener.handleDelete(req("call-del-norec-021"))
	if err != nil {
		t.Fatalf("handleDelete returned error: %v", err)
	}
	mustOK(t, resp, "delete without recorder")
	if remaining := registry.GetSessionByCallID("call-del-norec-021"); len(remaining) != 0 {
		t.Error("expected NG session to be deleted")
	}
}

func TestHandleDeleteMultipleSessionsSameCall(t *testing.T) {
	listener, registry, recorder := newSIPRECFixture(t)
	registry.CreateSession("call-multi-022", "from-tag-a")
	registry.CreateSession("call-multi-022", "from-tag-b")

	// First start creates the SIPREC session for the call
	session := registry.GetSessionByCallID("call-multi-022")[0]
	session.SIPREC = true

	resp, err := listener.handleStartRecording(req("call-multi-022"))
	if err != nil {
		t.Fatalf("handleStartRecording returned error: %v", err)
	}
	mustOK(t, resp, "start recording")
	if len(recorder.GetSessionByCallID("call-multi-022")) != 1 {
		t.Fatalf("expected 1 SIPREC session, got %d", len(recorder.GetSessionByCallID("call-multi-022")))
	}

	resp, err = listener.handleDelete(req("call-multi-022"))
	if err != nil {
		t.Fatalf("handleDelete returned error: %v", err)
	}
	mustOK(t, resp, "delete")

	if remaining := registry.GetSessionByCallID("call-multi-022"); len(remaining) != 0 {
		t.Errorf("expected all NG sessions deleted, got %d remaining", len(remaining))
	}
	if sessions := recorder.GetSessionByCallID("call-multi-022"); len(sessions) != 0 {
		t.Error("expected SIPREC sessions to be removed after delete")
	}
}

func TestHandleStartAndStopConcurrent(t *testing.T) {
	listener, registry, recorder := newSIPRECFixture(t)
	session := registry.CreateSession("call-race-023", "from-tag-23")
	session.SIPREC = true

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = listener.handleStartRecording(req("call-race-023"))
			_, _ = listener.handleStopRecording(req("call-race-023"))
		}()
	}
	wg.Wait()

	// No data race, no deadlock: metadata must reference a live recorder session
	if id := session.GetMetadata("siprec_session_id"); id != "" {
		if _, ok := recorder.GetSession(id); !ok {
			t.Error("metadata siprec_session_id does not match a recorder session")
		}
	}
}
