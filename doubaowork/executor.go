package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	chatCompletionPath  = "/chat/completion"
	deleteConvPath      = "/im/conversation/batch_del_user_conv"
	captchaCooldownTime = 5 * time.Minute
	captchaProbeGap     = 30 * time.Second
)

type credentialGate struct {
	cond   *sync.Cond
	active int
}

var (
	gateMu sync.Mutex
	gates  = map[string]*credentialGate{}
)

func acquire(id string) func() {
	gateMu.Lock()
	g := gates[id]
	if g == nil {
		g = &credentialGate{cond: sync.NewCond(&gateMu)}
		gates[id] = g
	}
	for g.active >= getConfig().MaxConcurrency {
		g.cond.Wait()
	}
	g.active++
	gateMu.Unlock()
	return func() {
		gateMu.Lock()
		g.active--
		g.cond.Broadcast()
		gateMu.Unlock()
	}
}

type challengeState struct {
	until     time.Time
	lastProbe time.Time
}

var (
	challengeMu     sync.Mutex
	challengeStates = map[string]*challengeState{}
)

func challengeKey(authID string, c credential) string {
	if authID != "" {
		return authID
	}
	return c.UID
}

func noteCaptchaChallenge(key string) {
	challengeMu.Lock()
	challengeStates[key] = &challengeState{until: nowFunc().Add(captchaCooldownTime)}
	challengeMu.Unlock()
}

func clearCaptchaChallenges() {
	challengeMu.Lock()
	challengeStates = map[string]*challengeState{}
	challengeMu.Unlock()
}

// checkCaptchaCooldown returns a 403 error if the credential recently triggered
// Doubao's 710022004 human verification challenge. At most once every 30s it
// probes the read-only /alice/user/launch endpoint; if Doubao responds cleanly,
// cooldown clears early.
func checkCaptchaCooldown(key string, sender httpSender, c credential) error {
	now := nowFunc()
	challengeMu.Lock()
	st := challengeStates[key]
	if st == nil || !now.Before(st.until) {
		delete(challengeStates, key)
		challengeMu.Unlock()
		return nil
	}
	shouldProbe := st.lastProbe.IsZero() || now.Sub(st.lastProbe) >= captchaProbeGap
	if shouldProbe {
		st.lastProbe = now
	}
	left := st.until.Sub(now)
	challengeMu.Unlock()

	if shouldProbe {
		if _, _, err := fetchLaunchInfo(sender, c, now); err == nil {
			challengeMu.Lock()
			delete(challengeStates, key)
			challengeMu.Unlock()
			return nil
		}
	}
	secs := int(left.Seconds())
	if secs < 30 {
		secs = 30
	}
	f := &upstreamFailure{
		Code:             "captcha_required",
		Message:          fmt.Sprintf("Doubao Work credential is in risk-control cooldown (~%ds left); complete verification on https://www.doubao.com/chat/", secs),
		Status:           http.StatusForbidden,
		RetryAfter:       secs,
		CredentialScoped: true,
		CaptchaChallenge: true,
	}
	return decisionError(f)
}

type requestPlan struct {
	Chat        parsedChatRequest
	Model       doubaoModel
	ModelName   string
	EffortLevel int
	Credential  credential
	AuthKey     string
}

func prepareRequest(req pluginapi.ExecutorRequest, sender httpSender) (requestPlan, error) {
	var plan requestPlan
	c, err := readCredential(req.StorageJSON)
	if err != nil {
		return plan, pluginabi.NewError("invalid_auth", "invalid Doubao Work credential", http.StatusUnauthorized)
	}
	modelName := trimModelPrefix(req.Model)
	if modelName == "" {
		return plan, pluginabi.NewError("invalid_request", "model is required", http.StatusBadRequest)
	}
	chat, err := parseChatRequest(req.Payload)
	if err != nil {
		return plan, pluginabi.NewError("invalid_request", err.Error(), http.StatusBadRequest)
	}
	if chat.HasImageInput {
		return plan, pluginabi.NewError("invalid_request", "Doubao Work text-only plugin does not support image attachments", http.StatusBadRequest)
	}
	m, ok := findModel(sender, c, modelName)
	if !ok {
		return plan, pluginabi.NewError("unknown_model", unknownModelMessage(sender, c, modelName), http.StatusBadRequest)
	}
	_, level, err := selectEffort(m, chat.ReasoningEffort)
	if err != nil {
		return plan, pluginabi.NewError("invalid_request", err.Error(), http.StatusBadRequest)
	}
	authKey := challengeKey(req.AuthID, c)
	if err := checkCaptchaCooldown(authKey, sender, c); err != nil {
		return plan, err
	}
	return requestPlan{
		Chat:        chat,
		Model:       m,
		ModelName:   modelName,
		EffortLevel: level,
		Credential:  c,
		AuthKey:     authKey,
	}, nil
}

func (p requestPlan) httpRequest() (pluginapi.HTTPRequest, error) {
	now := nowFunc()
	body, err := buildUpstreamBody(p.Credential, p.Chat, p.Model, p.EffortLevel, now.UnixMilli())
	if err != nil {
		return pluginapi.HTTPRequest{}, pluginabi.NewError("invalid_request", err.Error(), http.StatusBadRequest)
	}
	endpoint := webHost + chatCompletionPath + "?" + p.Credential.webQueryParams().Encode()
	headers := p.Credential.webHeaders(endpoint, map[string]string{
		"Content-Type": "application/json",
		"Accept":       "text/event-stream",
	}, now)
	return pluginapi.HTTPRequest{
		Method:  "POST",
		URL:     endpoint,
		Headers: headers,
		Body:    body,
	}, nil
}

// deleteConversation deletes the ephemeral Doubao conversation created for one
// API call so agent usage does not clutter the user's Doubao sidebar.
func deleteConversation(sender httpSender, c credential, convID string) {
	convID = strings.TrimSpace(convID)
	if convID == "" || sender == nil {
		return
	}
	now := nowFunc()
	endpoint := webHost + deleteConvPath + "?" + c.webQueryParams().Encode()
	body, _ := json.Marshal(map[string]any{
		"cmd":                  4171,
		"conversation_type":    3,
		"conversation_id_list": []string{convID},
	})
	_, _ = sender.Do(pluginapi.HTTPRequest{
		Method:  "POST",
		URL:     endpoint,
		Headers: c.webHeaders(endpoint, map[string]string{"Content-Type": "application/json"}, now),
		Body:    body,
	})
}

// execute serves one non-streaming OpenAI chat completion.
func execute(req pluginapi.ExecutorRequest, sender httpSender) (pluginapi.ExecutorResponse, error) {
	plan, err := prepareRequest(req, sender)
	if err != nil {
		return pluginapi.ExecutorResponse{}, err
	}
	release := acquire(plan.AuthKey)
	defer release()

	httpReq, err := plan.httpRequest()
	if err != nil {
		return pluginapi.ExecutorResponse{}, err
	}
	resp, err := sender.Do(httpReq)
	if err != nil {
		return pluginapi.ExecutorResponse{}, pluginabi.NewError("transport_error", "Doubao Work upstream transport failed", http.StatusServiceUnavailable)
	}
	contentType := strings.ToLower(resp.Headers.Get("Content-Type"))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || (!strings.Contains(contentType, "text/event-stream") && !bytes.Contains(resp.Body, []byte("data:"))) {
		f := classifyUpstream(resp.StatusCode, resp.Headers, resp.Body)
		if f.CaptchaChallenge {
			noteCaptchaChallenge(plan.AuthKey)
		}
		return pluginapi.ExecutorResponse{}, decisionError(f)
	}

	parser := newDoubaoEvents()
	events := append(parser.feed(resp.Body), parser.flush()...)
	defer func() {
		if parser.conversationID != "" {
			deleteConversation(sender, plan.Credential, parser.conversationID)
		}
	}()

	var content strings.Builder
	var reasoning strings.Builder
	for _, ev := range events {
		if ev.Err != nil {
			if ev.Err.CaptchaChallenge {
				noteCaptchaChallenge(plan.AuthKey)
			}
			return pluginapi.ExecutorResponse{}, decisionError(ev.Err)
		}
		content.WriteString(ev.Content)
		reasoning.WriteString(ev.Reasoning)
	}
	if !parser.produced {
		return pluginapi.ExecutorResponse{}, pluginabi.NewError("empty_stream", "Doubao Work returned no reply content", http.StatusBadGateway)
	}
	payload, failure := buildCompletionResponse(plan.ModelName, plan.Chat, content.String(), reasoning.String())
	if failure != nil {
		return pluginapi.ExecutorResponse{}, decisionError(failure)
	}
	return pluginapi.ExecutorResponse{
		Payload: payload,
		Headers: http.Header{"Content-Type": {"application/json"}},
		Metadata: map[string]any{
			"upstream_model": plan.Model.Key,
		},
	}, nil
}

type hostStreamResponse struct {
	StatusCode int         `json:"status_code"`
	Headers    http.Header `json:"headers"`
	StreamID   string      `json:"stream_id"`
}

type hostReadResponse struct {
	Payload []byte `json:"payload"`
	Error   string `json:"error"`
	Done    bool   `json:"done"`
}

func readHostStream(id string) (hostReadResponse, error) {
	var r hostReadResponse
	if err := hostRPC("host.http.stream_read", map[string]any{"stream_id": id}, &r); err != nil {
		return r, errors.New("upstream stream read failed")
	}
	if r.Error != "" {
		return r, errors.New("upstream stream failed")
	}
	return r, nil
}

func closeHostStream(id string) {
	_ = hostRPC("host.http.stream_close", map[string]any{"stream_id": id}, nil)
}

func emitStreamChunk(id string, payload []byte) error {
	return hostRPC("host.stream.emit", map[string]any{"stream_id": id, "payload": payload}, nil)
}

func closeStream(id, message string) {
	_ = hostRPC("host.stream.close", map[string]any{"stream_id": id, "error": message}, nil)
}

func closeStreamWithError(id, message string, err error) {
	var detail *pluginabi.Error
	_ = errors.As(err, &detail)
	if detail == nil {
		closeStreamHook(id, message)
		return
	}
	_ = hostRPC("host.stream.close", map[string]any{"stream_id": id, "error": message, "error_detail": detail}, nil)
}

func readWholeStream(id string) ([]byte, error) {
	defer closeHostStreamHook(id)
	var out []byte
	for {
		r, err := readStreamChunk(id)
		if err != nil {
			return nil, err
		}
		out = append(out, r.Payload...)
		if len(out) > 1<<20 {
			return nil, errors.New("upstream error body too large")
		}
		if r.Done {
			return out, nil
		}
	}
}

// Streaming seams overridden in unit tests.
var (
	readStreamChunk     = readHostStream
	closeHostStreamHook = closeHostStream
	emitStreamFrame     = emitStreamChunk
	closeStreamHook     = closeStream
	closeStreamErrHook  = closeStreamWithError
	openHTTPStream      = openUpstreamStream
)

func openUpstreamStream(plan requestPlan, callbackID string) (hostStreamResponse, error) {
	var response hostStreamResponse
	httpReq, err := plan.httpRequest()
	if err != nil {
		return response, err
	}
	err = hostRPC("host.http.do_stream", map[string]any{"host_callback_id": callbackID, "request": httpReq}, &response)
	return response, err
}

type streamPump struct {
	source string
	target string
	plan   requestPlan
	sender httpSender
	parser *doubaoEvents
	writer *streamAnswer
}

func (p *streamPump) deliver(events []doubaoEvent) bool {
	for _, ev := range events {
		if ev.Err != nil {
			if ev.Err.CaptchaChallenge {
				noteCaptchaChallenge(p.plan.AuthKey)
			}
			closeStreamErrHook(p.target, ev.Err.Message, decisionError(ev.Err))
			return false
		}
		for _, frame := range p.writer.frames(ev) {
			if emitStreamFrame(p.target, frame) != nil {
				closeStreamHook(p.target, "client stream closed")
				return false
			}
		}
	}
	return true
}

func (p *streamPump) finish() {
	if !p.deliver(p.parser.flush()) {
		return
	}
	frames, failure := p.writer.finishFrames()
	if failure != nil {
		closeStreamErrHook(p.target, failure.Message, decisionError(failure))
		return
	}
	for _, frame := range frames {
		if emitStreamFrame(p.target, frame) != nil {
			closeStreamHook(p.target, "client stream closed")
			return
		}
	}
	closeStreamHook(p.target, "")
}

func (p *streamPump) run() {
	for {
		r, err := readStreamChunk(p.source)
		if err != nil {
			if len(r.Payload) > 0 && !p.deliver(p.parser.feed(r.Payload)) {
				return
			}
			if p.parser.finished {
				p.finish()
			} else {
				closeStreamHook(p.target, "Doubao Work stream failed")
			}
			return
		}
		if !p.deliver(p.parser.feed(r.Payload)) {
			return
		}
		if r.Done {
			p.finish()
			return
		}
	}
}

// executeStream opens the upstream SSE stream, peeks initial frames so gateway
// errors (401/403/429) surface with their real HTTP status before committing
// a 200 stream, then pumps frames asynchronously and deletes the ephemeral
// conversation when done.
func executeStream(req pluginapi.ExecutorRequest, callbackID, streamID string, sender httpSender) (map[string]any, error) {
	if streamID == "" {
		return nil, pluginabi.NewError("invalid_request", "stream ID required", http.StatusBadRequest)
	}
	plan, err := prepareRequest(req, sender)
	if err != nil {
		return nil, err
	}
	release := acquire(plan.AuthKey)
	response, err := openHTTPStream(plan, callbackID)
	if err != nil {
		release()
		return nil, pluginabi.NewError("transport_error", "Doubao Work upstream stream failed", http.StatusServiceUnavailable)
	}
	if response.StreamID == "" {
		release()
		return nil, pluginabi.NewError("transport_error", "Doubao Work upstream stream unavailable", http.StatusServiceUnavailable)
	}
	contentType := strings.ToLower(response.Headers.Get("Content-Type"))
	if response.StatusCode < 200 || response.StatusCode >= 300 || strings.Contains(contentType, "application/json") {
		raw, readErr := readWholeStream(response.StreamID)
		release()
		if readErr != nil {
			return nil, pluginabi.NewError("transport_error", "Doubao Work upstream stream failed", http.StatusServiceUnavailable)
		}
		f := classifyUpstream(response.StatusCode, response.Headers, raw)
		if f.CaptchaChallenge {
			noteCaptchaChallenge(plan.AuthKey)
		}
		return nil, decisionError(f)
	}

	parser := newDoubaoEvents()
	writer := newStreamAnswer(plan.ModelName, plan.Chat)

	var pending []doubaoEvent
	sourceDone := false
	hasContentOrErr := false
	for attempt := 0; attempt < 16 && !hasContentOrErr; attempt++ {
		r, readErr := readStreamChunk(response.StreamID)
		if readErr != nil {
			if len(r.Payload) > 0 {
				pending = append(pending, parser.feed(r.Payload)...)
			}
			if parser.finished {
				pending = append(pending, parser.flush()...)
				sourceDone = true
				break
			}
			closeHostStreamHook(response.StreamID)
			if parser.conversationID != "" {
				deleteConversation(sender, plan.Credential, parser.conversationID)
			}
			release()
			return nil, pluginabi.NewError("transport_error", "Doubao Work upstream stream failed", http.StatusServiceUnavailable)
		}
		pending = append(pending, parser.feed(r.Payload)...)
		for _, ev := range pending {
			if ev.Err != nil || ev.Content != "" || ev.Reasoning != "" || ev.Done {
				hasContentOrErr = true
				break
			}
		}
		if r.Done {
			pending = append(pending, parser.flush()...)
			sourceDone = true
			break
		}
	}
	for _, ev := range pending {
		if ev.Err != nil {
			closeHostStreamHook(response.StreamID)
			if parser.conversationID != "" {
				deleteConversation(sender, plan.Credential, parser.conversationID)
			}
			if ev.Err.CaptchaChallenge {
				noteCaptchaChallenge(plan.AuthKey)
			}
			release()
			return nil, decisionError(ev.Err)
		}
	}

	pump := &streamPump{
		source: response.StreamID,
		target: streamID,
		plan:   plan,
		sender: sender,
		parser: parser,
		writer: writer,
	}
	go func() {
		defer release()
		defer func() {
			if pump.parser.conversationID != "" {
				deleteConversation(pump.sender, pump.plan.Credential, pump.parser.conversationID)
			}
		}()
		defer closeHostStreamHook(pump.source)
		if !pump.deliver(pending) {
			return
		}
		if sourceDone {
			pump.finish()
			return
		}
		pump.run()
	}()

	headers := http.Header{"Content-Type": {"text/event-stream; charset=utf-8"}}
	return map[string]any{"headers": headers}, nil
}

// countTokens is not supported: Doubao Work exposes no verified token-count endpoint.
func countTokens() (pluginapi.ExecutorResponse, error) {
	return pluginapi.ExecutorResponse{}, pluginabi.NewError("not_supported", "Doubao Work does not provide a verified token-count endpoint", http.StatusNotImplemented)
}
