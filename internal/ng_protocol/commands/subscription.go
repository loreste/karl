package commands

import (
	"fmt"
	"net"
	"strings"
	"time"

	"karl/internal"
	ng "karl/internal/ng_protocol"
)

// SubscriptionHandler handles the subscribe request / subscribe answer /
// unsubscribe commands — the forked-media mechanism used by OpenSIPS's siprec
// module to send media to an external SRS.
type SubscriptionHandler struct {
	sessionRegistry *internal.SessionRegistry
	sdpProcessor    *SDPProcessorImpl
	ifaceSelector   *internal.InterfaceSelector
	minPort         int
	maxPort         int
}

// NewSubscriptionHandler creates a new subscription command handler.
func NewSubscriptionHandler(registry *internal.SessionRegistry, config *internal.Config) *SubscriptionHandler {
	minPort, maxPort := 30000, 40000
	if config != nil && config.Sessions != nil {
		if config.Sessions.MinPort > 0 {
			minPort = config.Sessions.MinPort
		}
		if config.Sessions.MaxPort > 0 {
			maxPort = config.Sessions.MaxPort
		}
	}

	return &SubscriptionHandler{
		sessionRegistry: registry,
		sdpProcessor:    NewSDPProcessor(config),
		ifaceSelector:   internal.NewInterfaceSelector(config),
		minPort:         minPort,
		maxPort:         maxPort,
	}
}

// HandleSubscribeRequest handles the "subscribe request" command.
func (h *SubscriptionHandler) HandleSubscribeRequest(req *ng.NGRequest) (*ng.NGResponse, error) {
	if req.CallID == "" {
		return &ng.NGResponse{
			Result:      ng.ResultError,
			ErrorReason: ng.ErrReasonMissingParam + ": call-id",
		}, nil
	}

	flags := ng.ParseFlags(req.Flags)

	// Find the selected legs in the first matching session.
	sessions := h.sessionRegistry.GetSessionByCallID(req.CallID)
	if len(sessions) == 0 {
		return &ng.NGResponse{
			Result:      ng.ResultError,
			ErrorReason: ng.ErrReasonNotFound,
		}, nil
	}

	type sourceRef struct {
		leg *internal.CallLeg
		tag string
	}
	var selected []sourceRef
	session := sessions[0]

	if flags.All {
		if session.CallerLeg != nil {
			selected = append(selected, sourceRef{session.CallerLeg, session.FromTag})
		}
		if session.CalleeLeg != nil {
			selected = append(selected, sourceRef{session.CalleeLeg, session.CalleeLeg.Tag})
		}
	} else {
		tags := req.FromTags
		if len(tags) == 0 && req.FromTag != "" {
			tags = []string{req.FromTag}
		}
		if len(tags) == 0 {
			return &ng.NGResponse{
				Result:      ng.ResultError,
				ErrorReason: ng.ErrReasonMissingParam + ": from-tag or from-tags",
			}, nil
		}
		for _, t := range tags {
			if session.CallerLeg != nil && (strings.EqualFold(session.CallerLeg.Tag, t) || session.FromTag == t) {
				selected = append(selected, sourceRef{session.CallerLeg, session.CallerLeg.Tag})
				continue
			}
			if session.CalleeLeg != nil && (strings.EqualFold(session.CalleeLeg.Tag, t) || session.ToTag == t) {
				selected = append(selected, sourceRef{session.CalleeLeg, session.CalleeLeg.Tag})
				continue
			}
		}
	}

	if len(selected) == 0 {
		return &ng.NGResponse{
			Result:      ng.ResultError,
			ErrorReason: "no matching participant for given tags",
		}, nil
	}

	toTag := req.ToTag
	if toTag == "" {
		toTag = fmt.Sprintf("sub-%s-%d", session.CallID, time.Now().UnixNano())
	}

	// Per the NG protocol, a request for an existing to-tag deletes all
	// existing subscriptions for that to-tag first.
	session.Lock()
	if existing := session.Subscriptions[toTag]; existing != nil {
		session.Subscriptions[toTag].Stop(session)
		delete(session.Subscriptions, toTag)
	}
	session.Unlock()

	// Allocate the subscription's local ports (advertised in the offer SDP)
	bindIP, _ := selectMediaIPs(h.ifaceSelector, nil, flags, req, true)
	if bindIP == "" {
		bindIP = "127.0.0.1"
	}

	// The request path owns this subscription until failure — any error
	// path must tear the sockets down.
	rtpPort, rtcpPort, rtpConn, rtcpConn, err := h.sessionRegistry.AllocateMediaPorts(bindIP, h.minPort, h.maxPort)
	if err != nil {
		return &ng.NGResponse{
			Result:      ng.ResultError,
			ErrorReason: "failed to allocate subscription ports: " + err.Error(),
		}, nil
	}

	sourceTags := make([]string, 0, len(selected))
	sourceLegs := make([]*internal.CallLeg, 0, len(selected))
	for _, ref := range selected {
		sourceTags = append(sourceTags, ref.tag)
		sourceLegs = append(sourceLegs, ref.leg)
	}

	sub := internal.NewMediaSubscription(toTag, req.Label, sourceTags, sourceLegs, net.ParseIP(bindIP), rtpPort, rtcpPort, rtpConn, rtcpConn)

	session.Lock()
	session.Subscriptions[toTag] = sub
	session.Unlock()

	return &ng.NGResponse{
		Result:  ng.ResultOK,
		SDP:     sub.SDP(),
		CallID:  req.CallID,
		FromTag: req.FromTag,
		ToTag:   toTag,
		Extra: map[string]interface{}{
			"from-tags": sourceTags,
			"to-tag":    toTag,
		},
	}, nil
}

// HandleSubscribeAnswer handles the "subscribe answer" command.
func (h *SubscriptionHandler) HandleSubscribeAnswer(req *ng.NGRequest) (*ng.NGResponse, error) {
	if req.CallID == "" {
		return &ng.NGResponse{
			Result:      ng.ResultError,
			ErrorReason: ng.ErrReasonMissingParam + ": call-id",
		}, nil
	}
	if req.ToTag == "" {
		return &ng.NGResponse{
			Result:      ng.ResultError,
			ErrorReason: ng.ErrReasonMissingParam + ": to-tag",
		}, nil
	}
	if req.SDP == "" {
		return &ng.NGResponse{
			Result:      ng.ResultError,
			ErrorReason: ng.ErrReasonMissingParam + ": sdp",
		}, nil
	}

	sessions := h.sessionRegistry.GetSessionByCallID(req.CallID)
	if len(sessions) == 0 {
		return &ng.NGResponse{
			Result:      ng.ResultError,
			ErrorReason: ng.ErrReasonNotFound,
		}, nil
	}

	var session *internal.MediaSession
	var sub *internal.MediaSubscription
	for _, s := range sessions {
		s.Lock()
		if s.Subscriptions != nil {
			if candidate := s.Subscriptions[req.ToTag]; candidate != nil {
				session = s
				sub = candidate
			}
		}
		s.Unlock()
		if sub != nil {
			break
		}
	}
	if sub == nil {
		return &ng.NGResponse{
			Result:      ng.ResultError,
			ErrorReason: "subscription not found: " + req.ToTag,
		}, nil
	}

	// Parse the sink's answer SDP
	parsedSDP, err := h.sdpProcessor.Parse(req.SDP)
	if err != nil {
		return &ng.NGResponse{
			Result:      ng.ResultError,
			ErrorReason: "invalid answer SDP: " + err.Error(),
		}, nil
	}
	if parsedSDP.ConnectionIP == "" || parsedSDP.MediaPort == 0 {
		return &ng.NGResponse{
			Result:      ng.ResultError,
			ErrorReason: "answer SDP is missing the sink endpoint",
		}, nil
	}

	// Validate the answer accepts the codecs offered by Karl (full acceptance
	// is the default per the rtpengine NG protocol).
	if err := validateAnswerCodecs(sub, codecsToInternal(parsedSDP.Codecs)); err != nil {
		return &ng.NGResponse{
			Result:      ng.ResultError,
			ErrorReason: err.Error(),
		}, nil
	}

	sub.SetSink(net.ParseIP(parsedSDP.ConnectionIP), parsedSDP.MediaPort, parsedSDP.RTCPPort)

	// Register the forwarding fanout.
	if err := sub.RegisterFanout(session); err != nil {
		return &ng.NGResponse{
			Result:      ng.ResultError,
			ErrorReason: err.Error(),
		}, nil
	}

	return &ng.NGResponse{
		Result: ng.ResultOK,
		CallID: req.CallID,
		ToTag:  req.ToTag,
	}, nil
}

// HandleUnsubscribe handles the "unsubscribe" command.
func (h *SubscriptionHandler) HandleUnsubscribe(req *ng.NGRequest) (*ng.NGResponse, error) {
	if req.CallID == "" {
		return &ng.NGResponse{
			Result:      ng.ResultError,
			ErrorReason: ng.ErrReasonMissingParam + ": call-id",
		}, nil
	}
	if req.ToTag == "" {
		return &ng.NGResponse{
			Result:      ng.ResultError,
			ErrorReason: ng.ErrReasonMissingParam + ": to-tag",
		}, nil
	}

	sessions := h.sessionRegistry.GetSessionByCallID(req.CallID)
	if len(sessions) == 0 {
		return &ng.NGResponse{
			Result:      ng.ResultError,
			ErrorReason: ng.ErrReasonNotFound,
		}, nil
	}

	for _, s := range sessions {
		s.Lock()
		sub := s.Subscriptions[req.ToTag]
		if sub != nil {
			delete(s.Subscriptions, req.ToTag)
			s.Unlock()
			sub.Stop(s)
			return &ng.NGResponse{
				Result: ng.ResultOK,
				CallID: req.CallID,
				ToTag:  req.ToTag,
			}, nil
		}
		s.Unlock()
	}

	return &ng.NGResponse{
		Result:      ng.ResultError,
		ErrorReason: "subscription not found: " + req.ToTag,
	}, nil
}

// codecsToInternal converts the commands-local CodecInfo from SDP parsing
// into the internal type used by CallLeg.
func codecsToInternal(codecs []CodecInfo) []internal.CodecInfo {
	out := make([]internal.CodecInfo, 0, len(codecs))
	for _, c := range codecs {
		out = append(out, internal.CodecInfo{
			PayloadType: c.PayloadType,
			Name:        c.Name,
			ClockRate:   c.ClockRate,
			Channels:    c.Channels,
			Fmtp:        c.Fmtp,
		})
	}
	return out
}

// validateAnswerCodecs checks that every codec advertised in the subscription
// offer is present in the answer SDP (full acceptance is the default per the
// rtpengine NG protocol).
func validateAnswerCodecs(sub *internal.MediaSubscription, answerCodecs []internal.CodecInfo) error {
	offer := make(map[int]bool)
	for _, leg := range sub.SourceLegs {
		if leg == nil {
			continue
		}
		for _, c := range leg.Codecs {
			offer[int(c.PayloadType)] = true
		}
	}
	if len(offer) == 0 {
		return nil
	}

	answer := make(map[int]bool)
	for _, c := range answerCodecs {
		answer[int(c.PayloadType)] = true
	}
	for pt := range offer {
		if !answer[pt] {
			return fmt.Errorf("answer SDP does not accept payload type %d", pt)
		}
	}
	return nil
}
