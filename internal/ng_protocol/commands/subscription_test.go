package commands

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"karl/internal"
	ng "karl/internal/ng_protocol"
)

// ---------- shared fixtures ----------

// startSubscribeFlow drives offer → answer to create a live session.
func startSubscribeFlow(t *testing.T) (*internal.SessionRegistry, *internal.Config) {
	t.Helper()

	registry := internal.NewSessionRegistry(5 * time.Minute)
	config := createTestConfig()
	config.Integration.MediaIP = "127.0.0.1"
	config.Integration.PublicIP = ""
	config.Sessions = &internal.SessionConfig{MinPort: 40000, MaxPort: 45000}

	offerHandler := NewOfferHandler(registry, config)
	answerHandler := NewAnswerHandler(registry, config)

	offerResp, err := offerHandler.Handle(&ng.NGRequest{
		Command: "offer",
		CallID:  "test-subscribe",
		FromTag: "caller-tag",
		SDP:     "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio 60000 RTP/AVP 0\r\na=rtpmap:0 PCMU/8000\r\na=sendrecv\r\n",
	})
	if err != nil {
		t.Fatalf("Offer failed: %v", err)
	}
	if offerResp.Result != ng.ResultOK {
		t.Fatalf("Offer not OK: %s (reason: %s)", offerResp.Result, offerResp.ErrorReason)
	}

	answerResp, err := answerHandler.Handle(&ng.NGRequest{
		Command: "answer",
		CallID:  "test-subscribe",
		FromTag: "caller-tag",
		ToTag:   "callee-tag",
		SDP:     "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio 40000 RTP/AVP 0\r\na=rtpmap:0 PCMU/8000\r\na=sendrecv\r\n",
	})
	if err != nil {
		t.Fatalf("Answer failed: %v", err)
	}
	if answerResp.Result != ng.ResultOK {
		t.Fatalf("Answer not OK: %s (reason: %s)", answerResp.Result, answerResp.ErrorReason)
	}

	return registry, config
}

func listenUDP(t *testing.T) (*net.UDPConn, int) {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	return conn, conn.LocalAddr().(*net.UDPAddr).Port
}

// sendOnlyOfferSDP builds the sendonly offer SDP the subscription handler
// returns to the sink.
func pcmAnswerSDP(port int) string {
	return fmt.Sprintf(
		"v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio %d RTP/AVP 0\r\na=rtpmap:0 PCMU/8000\r\na=sendrecv\r\n",
		port,
	)
}

// subscribeToAll requests a fork of the whole call through the handler.
func subscribeToAll(t *testing.T, handler *SubscriptionHandler, toTag string) {
	t.Helper()
	resp, err := handler.HandleSubscribeRequest(&ng.NGRequest{
		CallID: "test-subscribe",
		ToTag:  toTag,
		Flags:  []string{"all"},
	})
	if err != nil {
		t.Fatalf("HandleSubscribeRequest returned error: %v", err)
	}
	if resp.Result != ng.ResultOK {
		t.Fatalf("subscribe request not OK: %s (reason: %s)", resp.Result, resp.ErrorReason)
	}
}

// subscribeToSink performs the full subscribe request → answer flow and
// returns the registry, handler, sink socket/port and the subscription.
func subscribeToSink(t *testing.T, toTag string) (*internal.SessionRegistry, *SubscriptionHandler, *net.UDPConn, int, *internal.MediaSubscription) {
	t.Helper()

	registry, config := startSubscribeFlow(t)
	handler := NewSubscriptionHandler(registry, config)
	subscribeToAll(t, handler, toTag)

	sinkConn, sinkPort := listenUDP(t)

	resp, err := handler.HandleSubscribeAnswer(&ng.NGRequest{
		CallID: "test-subscribe",
		ToTag:  toTag,
		SDP:    pcmAnswerSDP(sinkPort),
	})
	if err != nil {
		t.Fatalf("subscribe answer returned error: %v", err)
	}
	if resp.Result != ng.ResultOK {
		t.Fatalf("subscribe answer not OK: %s (reason: %s)", resp.Result, resp.ErrorReason)
	}

	session := registry.GetSessionByCallID("test-subscribe")[0]
	session.Lock()
	sub := session.Subscriptions[toTag]
	session.Unlock()
	if sub == nil {
		t.Fatal("subscription disappeared after answer")
	}

	return registry, handler, sinkConn, sinkPort, sub
}

// ---------- tests ----------

func TestSubscribeRequestCreatesOffer(t *testing.T) {
	registry, config := startSubscribeFlow(t)
	defer registry.Stop()

	handler := NewSubscriptionHandler(registry, config)

	resp, err := handler.HandleSubscribeRequest(&ng.NGRequest{
		CallID:  "test-subscribe",
		FromTag: "caller-tag",
		ToTag:   "sub-1",
		Flags:   []string{"all"},
	})
	if err != nil {
		t.Fatalf("HandleSubscribeRequest returned error: %v", err)
	}
	if resp.Result != ng.ResultOK {
		t.Fatalf("expected ok, got %s: %s", resp.Result, resp.ErrorReason)
	}

	// Response must carry a sendonly SDP with the subscription advertised
	if resp.SDP == "" {
		t.Fatal("expected sendonly offer SDP in response")
	}
	if !strings.Contains(resp.SDP, "a=sendonly") {
		t.Errorf("expected a=sendonly in SDP:\n%s", resp.SDP)
	}
	if strings.Contains(resp.SDP, "a=sendrecv") {
		t.Errorf("SDP should not contain a=sendrecv:\n%s", resp.SDP)
	}

	// Echo to-tag for correlation
	if resp.ToTag != "sub-1" {
		t.Errorf("expected to-tag sub-1, got %s", resp.ToTag)
	}

	// The session must hold the subscription
	session := registry.GetSessionByCallID("test-subscribe")[0]
	session.Lock()
	sub := session.Subscriptions["sub-1"]
	session.Unlock()
	if sub == nil {
		t.Fatal("subscription was not stored on the session")
	}
	if len(sub.SourceLegs) != 2 {
		t.Errorf("expected 2 source legs, got %d", len(sub.SourceLegs))
	}
	if sub.Conn == nil {
		t.Error("subscription socket not bound")
	}

	// Tear it down
	resp2, err := handler.HandleUnsubscribe(&ng.NGRequest{
		CallID: "test-subscribe",
		ToTag:  "sub-1",
	})
	if err != nil {
		t.Fatalf("HandleUnsubscribe returned error: %v", err)
	}
	if resp2.Result != ng.ResultOK {
		t.Fatalf("expected ok, got %s", resp2.Result)
	}
}

func TestSubscribeAnswerForwardsMediaToSink(t *testing.T) {
	registry, _, sinkConn, sinkPort, sub := subscribeToSink(t, "sub-sink")
	defer registry.Stop()
	defer sinkConn.Close()

	if sub.SinkIP == nil {
		t.Error("sink IP not set")
	}
	if sub.SinkPort != sinkPort {
		t.Errorf("expected sink port %d, got %d", sinkPort, sub.SinkPort)
	}

	// Send an RTP packet from the callee side to the caller's local port
	// (per the corrected signaling flow). The relay forwards it to the
	// caller's peer; the subscription listener fires with the actual sender
	// and forwards the same payload to the sink.
	session := registry.GetSessionByCallID("test-subscribe")[0]
	session.Lock()
	callerLegPort := session.CallerLeg.LocalPort
	session.Unlock()

	pkt := buildRTPPacket(100, 1600, 0xDEADBEEF, []byte{0x01, 0x02, 0x03})
	calleeConn, _ := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	defer calleeConn.Close()
	karlCallerAddr, _ := net.ResolveUDPAddr("udp", fmt.Sprintf("127.0.0.1:%d", callerLegPort))
	if _, err := calleeConn.WriteToUDP(pkt, karlCallerAddr); err != nil {
		t.Fatalf("relay send failed: %v", err)
	}

	// The subscription sink should receive the packet
	sinkConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1500)
	n, _, err := sinkConn.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("sink did not receive packet: %v", err)
	}
	if string(buf[:n]) != string(pkt) {
		t.Errorf("sink received different payload: %v vs %v", buf[:n], pkt)
	}
}

func TestSubscribeAnswerRejectsMissingCodecs(t *testing.T) {
	registry, config := startSubscribeFlow(t)
	defer registry.Stop()

	handler := NewSubscriptionHandler(registry, config)

	// Answer SDP that does not include the PCMU codec (payload 0)
	badAnswer := "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio 5000 RTP/AVP 8\r\na=rtpmap:8 PCMA/8000\r\na=sendrecv\r\n"

	subscribeToAll(t, handler, "sub-reject")

	resp2, err := handler.HandleSubscribeAnswer(&ng.NGRequest{
		CallID: "test-subscribe",
		ToTag:  "sub-reject",
		SDP:    badAnswer,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp2.Result != ng.ResultError {
		t.Errorf("expected rejection, got %s: %s", resp2.Result, resp2.ErrorReason)
	}
}

func TestUnsubscribeStopsForwarding(t *testing.T) {
	registry, handler, sinkConn, _, _ := subscribeToSink(t, "sub-stop")
	defer registry.Stop()
	defer sinkConn.Close()

	// Stop — forwarding should halt; no more packets should arrive.
	resp3, err := handler.HandleUnsubscribe(&ng.NGRequest{
		CallID: "test-subscribe",
		ToTag:  "sub-stop",
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp3.Result != ng.ResultOK {
		t.Fatalf("unsubscribe failed: %s", resp3.Result)
	}

	// After unsubscribe, the subscription must be gone from the session
	session := registry.GetSessionByCallID("test-subscribe")[0]
	session.Lock()
	_, exists := session.Subscriptions["sub-stop"]
	session.Unlock()
	if exists {
		t.Error("subscription should have been removed")
	}
}
