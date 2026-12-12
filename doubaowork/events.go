package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// doubaoEvent is one normalized emission from Doubao's /chat/completion SSE stream.
type doubaoEvent struct {
	Content   string
	Reasoning string
	ConvID    string
	Done      bool
	Err       *upstreamFailure
}

type trackedBlock struct {
	BlockType int
	ParentID  string
	Text      string
}

type lastChunkCtx struct {
	MessageID string
	BlockID   string
	BlockType int
	ParentID  string
}

// doubaoEvents incrementally parses Doubao's patch-based SSE protocol
// (SSE_ACK, FULL_MSG_NOTIFY, STREAM_MSG_NOTIFY, STREAM_CHUNK, CHUNK_DELTA,
// SSE_REPLY_END, STREAM_ERROR, gateway-error) into text/reasoning deltas.
type doubaoEvents struct {
	buf            []byte
	blocks         map[string]*trackedBlock
	lastChunk      *lastChunkCtx
	conversationID string
	finished       bool
	produced       bool
}

func newDoubaoEvents() *doubaoEvents {
	return &doubaoEvents{
		blocks: map[string]*trackedBlock{},
	}
}

func (p *doubaoEvents) feed(chunk []byte) []doubaoEvent {
	if len(chunk) == 0 {
		return nil
	}
	p.buf = append(p.buf, chunk...)
	var out []doubaoEvent
	for {
		start, end := nextSSEBoundary(p.buf)
		if start < 0 {
			break
		}
		raw := p.buf[:start]
		p.buf = p.buf[end:]
		out = append(out, p.parseFrame(raw)...)
	}
	return out
}

func (p *doubaoEvents) flush() []doubaoEvent {
	if len(bytes.TrimSpace(p.buf)) == 0 {
		p.buf = nil
		return nil
	}
	raw := p.buf
	p.buf = nil
	return p.parseFrame(raw)
}

func nextSSEBoundary(b []byte) (int, int) {
	lf := bytes.Index(b, []byte("\n\n"))
	crlf := bytes.Index(b, []byte("\r\n\r\n"))
	cr := bytes.Index(b, []byte("\r\r"))

	start, end := -1, -1
	if crlf >= 0 {
		start, end = crlf, crlf+4
	}
	if cr >= 0 && (start < 0 || cr < start) {
		start, end = cr, cr+2
	}
	if lf >= 0 && (start < 0 || lf < start) {
		start, end = lf, lf+2
	}
	return start, end
}

func (p *doubaoEvents) parseFrame(raw []byte) []doubaoEvent {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	eventName := "message"
	var dataLines []string
	// Normalize CRLF and bare CR to LF before splitting lines.
	normalized := bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	normalized = bytes.ReplaceAll(normalized, []byte("\r"), []byte("\n"))
	for _, lineBytes := range bytes.Split(normalized, []byte("\n")) {
		line := string(lineBytes)
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(line[6:])
		} else if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(line[5:]))
		}
	}
	dataStr := strings.Join(dataLines, "\n")
	if eventName == "gateway-error" {
		return []doubaoEvent{{Err: classifyUpstreamBody(http.StatusBadGateway, []byte(dataStr))}}
	}
	if dataStr == "" {
		return nil
	}

	var envelope struct {
		ErrorCode    int    `json:"error_code"`
		ErrorMsg     string `json:"error_msg"`
		Code         int    `json:"code"`
		ErrorDetails *struct {
			HasError     bool   `json:"has_error"`
			ErrorMessage string `json:"error_message"`
		} `json:"error_details"`
		EndType int `json:"end_type"`
		AckMeta *struct {
			ConversationID string `json:"conversation_id"`
		} `json:"ack_client_meta"`
		ConversationID string `json:"conversation_id"`
		Meta           *struct {
			ConversationID string `json:"conversation_id"`
			MessageID      string `json:"message_id"`
		} `json:"meta"`
		MessageID string          `json:"message_id"`
		Message   json.RawMessage `json:"message"`
		Content   json.RawMessage `json:"content"`
		PatchOp   []struct {
			PatchObject int `json:"patch_object"`
			PatchType   int `json:"patch_type"`
			PatchValue  struct {
				ContentBlock []sseBlock `json:"content_block"`
			} `json:"patch_value"`
		} `json:"patch_op"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(dataStr), &envelope); err != nil {
		if eventName == "STREAM_ERROR" {
			return []doubaoEvent{{Err: classifyUpstreamBody(http.StatusBadGateway, []byte(dataStr))}}
		}
		return nil
	}

	var out []doubaoEvent
	// Capture conversation_id as early as possible so ephemeral cleanup works even on error.
	convID := firstNonEmpty(envelope.ConversationID)
	if convID == "" && envelope.AckMeta != nil {
		convID = strings.TrimSpace(envelope.AckMeta.ConversationID)
	}
	if convID == "" && envelope.Meta != nil {
		convID = strings.TrimSpace(envelope.Meta.ConversationID)
	}
	if convID != "" && p.conversationID == "" {
		p.conversationID = convID
		out = append(out, doubaoEvent{ConvID: convID})
	}

	if eventName == "STREAM_ERROR" || envelope.ErrorCode != 0 || (envelope.ErrorDetails != nil && envelope.ErrorDetails.HasError) {
		return append(out, doubaoEvent{Err: classifyUpstreamBody(http.StatusBadGateway, []byte(dataStr))})
	}

	switch eventName {
	case "SSE_REPLY_END":
		if envelope.EndType == 3 {
			p.finished = true
			out = append(out, doubaoEvent{Done: true})
		}
	case "FULL_MSG_NOTIFY":
		var msg struct {
			UserType       int             `json:"user_type"`
			MessageID      string          `json:"message_id"`
			ConversationID string          `json:"conversation_id"`
			ContentBlock   []sseBlock      `json:"content_block"`
			Content        json.RawMessage `json:"content"`
		}
		if json.Unmarshal(envelope.Message, &msg) == nil {
			if msg.ConversationID != "" && p.conversationID == "" {
				p.conversationID = msg.ConversationID
				out = append(out, doubaoEvent{ConvID: msg.ConversationID})
			}
			if msg.UserType == 2 {
				blocks := extractBlocks(msg.ContentBlock, msg.Content)
				out = append(out, p.applyBlocks(msg.MessageID, blocks, 2)...)
			}
		}
	case "STREAM_MSG_NOTIFY":
		msgID := envelope.MessageID
		if msgID == "" && envelope.Meta != nil {
			msgID = envelope.Meta.MessageID
		}
		blocks := extractBlocks(nil, envelope.Content)
		out = append(out, p.applyBlocks(msgID, blocks, 2)...)
	case "STREAM_CHUNK":
		for _, patch := range envelope.PatchOp {
			if patch.PatchObject != 1 {
				continue
			}
			out = append(out, p.applyBlocks(envelope.MessageID, patch.PatchValue.ContentBlock, patch.PatchType)...)
			if len(patch.PatchValue.ContentBlock) == 1 {
				b := patch.PatchValue.ContentBlock[0]
				p.lastChunk = &lastChunkCtx{
					MessageID: envelope.MessageID,
					BlockID:   b.BlockID,
					BlockType: b.BlockType,
					ParentID:  b.ParentID,
				}
			}
		}
	case "CHUNK_DELTA":
		if p.lastChunk != nil && p.lastChunk.BlockID != "" && envelope.Text != "" {
			deltaBlock := sseBlock{
				BlockID:   p.lastChunk.BlockID,
				BlockType: p.lastChunk.BlockType,
				ParentID:  p.lastChunk.ParentID,
				PatchType: intPtr(1),
				Content: &sseBlockContent{
					TextBlock: &sseTextBlock{Text: stringPtr(envelope.Text)},
				},
			}
			out = append(out, p.applyBlocks(p.lastChunk.MessageID, []sseBlock{deltaBlock}, 1)...)
		}
	}
	return out
}

type sseTextBlock struct {
	Text *string `json:"text"`
}

type sseBlockContent struct {
	TextBlock *sseTextBlock `json:"text_block"`
}

type sseBlock struct {
	BlockID   string           `json:"block_id"`
	BlockType int              `json:"block_type"`
	ParentID  string           `json:"parent_id"`
	PatchType *int             `json:"patch_type"`
	IsDeleted bool             `json:"is_deleted"`
	Content   *sseBlockContent `json:"content"`
}

func extractBlocks(direct []sseBlock, rawContent json.RawMessage) []sseBlock {
	if len(direct) > 0 {
		return direct
	}
	if len(rawContent) == 0 || string(rawContent) == "null" {
		return nil
	}
	var list []sseBlock
	if json.Unmarshal(rawContent, &list) == nil {
		return list
	}
	var obj struct {
		ContentBlock []sseBlock `json:"content_block"`
	}
	if json.Unmarshal(rawContent, &obj) == nil && len(obj.ContentBlock) > 0 {
		return obj.ContentBlock
	}
	var s string
	if json.Unmarshal(rawContent, &s) == nil {
		trimmed := strings.TrimSpace(s)
		if strings.HasPrefix(trimmed, "[") {
			if json.Unmarshal([]byte(trimmed), &list) == nil {
				return list
			}
		}
		if trimmed != "" {
			return []sseBlock{{
				BlockID:   "text_0",
				BlockType: 10000,
				Content:   &sseBlockContent{TextBlock: &sseTextBlock{Text: &s}},
			}}
		}
	}
	return nil
}

func (p *doubaoEvents) applyBlocks(messageID string, blocks []sseBlock, defaultOp int) []doubaoEvent {
	var out []doubaoEvent
	for _, b := range blocks {
		if b.BlockID == "" {
			continue
		}
		key := messageID + ":" + b.BlockID
		prior := p.blocks[key]
		op := defaultOp
		if b.PatchType != nil {
			op = *b.PatchType
		}
		if op == 3 || b.IsDeleted {
			delete(p.blocks, key)
			continue
		}
		if op != 1 && op != 2 {
			continue
		}
		cur := &trackedBlock{}
		if prior != nil {
			*cur = *prior
		}
		if b.BlockType != 0 {
			cur.BlockType = b.BlockType
		}
		if b.ParentID != "" {
			cur.ParentID = b.ParentID
		}
		p.blocks[key] = cur

		if b.Content == nil || b.Content.TextBlock == nil || b.Content.TextBlock.Text == nil {
			continue
		}
		incoming := *b.Content.TextBlock.Text
		var next string
		if op == 1 {
			next = cur.Text + incoming
		} else {
			next = incoming
		}
		if !strings.HasPrefix(next, cur.Text) {
			// Upstream occasionally sends a minor normalization replace; emit only if extending or fresh.
			if cur.Text == "" {
				cur.Text = next
			} else {
				continue
			}
		}
		delta := next[len(cur.Text):]
		cur.Text = next
		if delta == "" {
			continue
		}

		reasoning := p.isReasoningBlock(messageID, cur)
		p.produced = true
		if reasoning {
			out = append(out, doubaoEvent{Reasoning: delta})
		} else {
			out = append(out, doubaoEvent{Content: delta})
		}
	}
	return out
}

func (p *doubaoEvents) isReasoningBlock(messageID string, cur *trackedBlock) bool {
	if cur.BlockType == 10040 {
		return true
	}
	seen := map[string]struct{}{}
	parentID := cur.ParentID
	for parentID != "" {
		if _, cycle := seen[parentID]; cycle {
			break
		}
		seen[parentID] = struct{}{}
		parent := p.blocks[messageID+":"+parentID]
		if parent == nil {
			break
		}
		if parent.BlockType == 10040 {
			return true
		}
		parentID = parent.ParentID
	}
	return false
}

func intPtr(v int) *int          { return &v }
func stringPtr(s string) *string { return &s }

// classifyUpstream maps HTTP status, Retry-After headers, and Doubao gateway
// JSON error codes into structured upstreamFailure values.
func classifyUpstream(status int, headers http.Header, body []byte) *upstreamFailure {
	f := classifyUpstreamBody(status, body)
	if retry := parseRetryAfter(headers); retry > f.RetryAfter {
		f.RetryAfter = retry
	}
	if f.Status == http.StatusTooManyRequests && f.RetryAfter < 15 {
		f.RetryAfter = 15
	}
	return f
}

func classifyUpstreamBody(fallbackStatus int, body []byte) *upstreamFailure {
	var parsed struct {
		Code      int    `json:"code"`
		ErrorCode int    `json:"error_code"`
		Message   string `json:"message"`
		Msg       string `json:"msg"`
		ErrorMsg  string `json:"error_msg"`
		Error     *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		ErrorDetails *struct {
			ErrorMessage string `json:"error_message"`
		} `json:"error_details"`
		Decision json.RawMessage `json:"decision"`
		Extra    *struct {
			Decision json.RawMessage `json:"decision"`
		} `json:"extra"`
	}
	_ = json.Unmarshal(body, &parsed)

	code := parsed.Code
	if code == 0 {
		code = parsed.ErrorCode
	}
	if code == 0 && parsed.Error != nil {
		code = parsed.Error.Code
	}
	msg := firstNonEmpty(parsed.ErrorMsg, parsed.Message, parsed.Msg)
	if msg == "" && parsed.Error != nil {
		msg = strings.TrimSpace(parsed.Error.Message)
	}
	if msg == "" && parsed.ErrorDetails != nil {
		msg = strings.TrimSpace(parsed.ErrorDetails.ErrorMessage)
	}
	if msg == "" {
		snippet := strings.TrimSpace(string(body))
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		msg = firstNonEmpty(snippet, fmt.Sprintf("Doubao Work upstream error (HTTP %d)", fallbackStatus))
	}

	switch code {
	case 710012000, 710012001:
		return &upstreamFailure{
			Code:    "reauth_required",
			Message: "Doubao Work sign-in has expired; sign in again",
			Status:  http.StatusUnauthorized,
		}
	case 710012004:
		return &upstreamFailure{
			Code:             "rate_limited",
			Message:          "Doubao Work rate limit or quota reached: " + msg,
			Status:           http.StatusTooManyRequests,
			Retryable:        true,
			RetryAfter:       30,
			CredentialScoped: true,
		}
	case 710022004:
		rawDecision := parsed.Decision
		if len(rawDecision) == 0 && parsed.Extra != nil {
			rawDecision = parsed.Extra.Decision
		}
		return &upstreamFailure{
			Code:             "captcha_required",
			Message:          captchaHint(msg, rawDecision),
			Status:           http.StatusForbidden,
			RetryAfter:       300,
			CredentialScoped: true,
			CaptchaChallenge: true,
		}
	case 710010202, 710020202:
		return &upstreamFailure{
			Code:    "invalid_request",
			Message: "Doubao Work rejected request parameters: " + msg,
			Status:  http.StatusBadRequest,
		}
	}

	switch fallbackStatus {
	case http.StatusUnauthorized:
		return &upstreamFailure{
			Code:    "reauth_required",
			Message: "Doubao Work sign-in has expired; sign in again",
			Status:  http.StatusUnauthorized,
		}
	case http.StatusTooManyRequests:
		return &upstreamFailure{
			Code:             "rate_limited",
			Message:          "Doubao Work rate limited: " + msg,
			Status:           http.StatusTooManyRequests,
			Retryable:        true,
			RetryAfter:       30,
			CredentialScoped: true,
		}
	case http.StatusForbidden:
		return &upstreamFailure{
			Code:    "forbidden",
			Message: "Doubao Work refused the request: " + msg,
			Status:  http.StatusForbidden,
		}
	case http.StatusBadRequest:
		return &upstreamFailure{
			Code:    "invalid_request",
			Message: "Doubao Work rejected the request: " + msg,
			Status:  http.StatusBadRequest,
		}
	default:
		if fallbackStatus < 400 || fallbackStatus > 599 {
			fallbackStatus = http.StatusBadGateway
		}
		return &upstreamFailure{
			Code:      "upstream_error",
			Message:   msg,
			Status:    fallbackStatus,
			Retryable: fallbackStatus >= 500,
		}
	}
}

func captchaHint(msg string, rawDecision json.RawMessage) string {
	subtype := ""
	if len(rawDecision) > 0 {
		var str string
		if json.Unmarshal(rawDecision, &str) == nil {
			rawDecision = []byte(str)
		}
		var d struct {
			Subtype string `json:"subtype"`
		}
		if json.Unmarshal(rawDecision, &d) == nil {
			subtype = strings.ToLower(strings.TrimSpace(d.Subtype))
		}
	}
	switch {
	case strings.Contains(subtype, "device") || strings.Contains(subtype, "session") || strings.Contains(subtype, "fingerprint"):
		return fmt.Sprintf("%s (Doubao flagged the session/device; re-authenticate this credential)", msg)
	case strings.Contains(subtype, "rate") || strings.Contains(subtype, "frequen") || strings.Contains(subtype, "speed"):
		return fmt.Sprintf("%s (Doubao request-rate risk control; pausing credential for 5 minutes)", msg)
	default:
		return fmt.Sprintf("%s (Doubao requires human verification: send one message on https://www.doubao.com/chat/ to clear the challenge)", msg)
	}
}

func parseRetryAfter(h http.Header) int {
	if h == nil {
		return 0
	}
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0
	}
	if sec, err := strconv.Atoi(v); err == nil && sec > 0 {
		return sec
	}
	return 0
}
