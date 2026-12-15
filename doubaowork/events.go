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
	turn             *workTurn
	acknowledged     bool
	matchedQueries   bool
	cursor           workCursor
	ackLocalID       string
	keepConversation bool
	queryIndex       uint64
	buf              []byte
	blocks           map[string]*trackedBlock
	lastChunk        *lastChunkCtx
	finished         bool
	produced         bool
}

type ackMetadata struct {
	ConversationID string `json:"conversation_id"`
	LocalID        string `json:"local_conversation_id"`
	Section        string `json:"section_id"`
	Info           *struct {
		ConversationID string `json:"conversation_id"`
		LocalID        string `json:"local_conversation_id"`
	} `json:"conversation_info"`
}

type ackQuery struct {
	Local    string      `json:"local_message_id"`
	Question string      `json:"question_id"`
	Index    json.Number `json:"message_index"`
}

type messagePosition struct {
	ConversationID string      `json:"conversation_id"`
	MessageID      string      `json:"message_id"`
	UserType       int         `json:"user_type"`
	Section        string      `json:"section_id"`
	Index          json.Number `json:"index_in_conv"`
}

func positiveID(s string) uint64 {
	n, err := strconv.ParseUint(s, 10, 63)
	if err != nil || strconv.FormatUint(n, 10) != s {
		return 0
	}
	return n
}

func (p *doubaoEvents) acceptAck(meta *ackMetadata, list []ackQuery) bool {
	if p.acknowledged || p.produced || p.finished {
		p.keepConversation = true
		return false
	}
	p.acknowledged = true
	if meta == nil {
		meta = &ackMetadata{}
	}
	if info := meta.Info; info != nil {
		if info.ConversationID != "" && info.ConversationID != meta.ConversationID || info.LocalID != "" && meta.LocalID != "" && info.LocalID != meta.LocalID {
			p.keepConversation = true
			return false
		}
		if meta.LocalID == "" {
			meta.LocalID = info.LocalID
		}
	}
	p.cursor = workCursor{id: meta.ConversationID, section: meta.Section}
	p.ackLocalID = meta.LocalID
	t := p.turn
	if t == nil {
		return true
	}
	if len(list) > 0 {
		if len(list) != len(t.queries) {
			return false
		}
		seen := make(map[string]bool, len(list))
		for i, q := range list {
			if q.Local != t.queries[i] || q.Question == "" || seen[q.Question] {
				return false
			}
			seen[q.Question] = true
			p.queryIndex = positiveID(q.Index.String())
		}
		p.matchedQueries = true
	}
	if t.slot == nil || !p.matchedQueries || positiveID(p.cursor.id) == 0 || p.queryIndex <= t.prior.index || meta.LocalID != t.local {
		return false
	}
	if t.prior.id != "" && (p.cursor.id != t.prior.id || p.cursor.section != t.prior.section) {
		return false
	}
	return positiveID(p.cursor.section) != 0 && t.claim(p.cursor.id)
}

func (p *doubaoEvents) matches(id string) bool {
	return id == "" || id == p.cursor.id || (id == "0" && p.cursor.id == "")
}

func (p *doubaoEvents) observePosition(m messagePosition) bool {
	if !p.matches(m.ConversationID) {
		p.keepConversation = true
		return false
	}
	if p.turn == nil || p.turn.slot == nil {
		if m.Section != "" && p.cursor.section == "" {
			p.cursor.section = m.Section
		}
		if m.UserType == 2 && m.Index != "" {
			if n := positiveID(m.Index.String()); n > p.cursor.index {
				p.cursor.index = n
			}
		}
		return true
	}
	if m.Section != "" && m.Section != p.cursor.section {
		return false
	}
	if m.UserType == 2 && m.Index != "" {
		n := positiveID(m.Index.String())
		if n <= p.queryIndex || n < p.cursor.index {
			return false
		}
		p.cursor.index = n
	}
	return true
}

func invalidCursor() []doubaoEvent {
	return []doubaoEvent{{Err: &upstreamFailure{Code: "invalid_conversation_ack", Message: "Unconfirmed or conflicting Doubao Work conversation state", Status: 502}}}
}

// After ReplyFinish, only inert bookkeeping can be idempotent. Never let
// another end frame change the saved cursor, deliver text or finish twice.
func (p *doubaoEvents) endTrailer(kind int, data string) bool {
	if kind < 1 || kind > 3 {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(data), &fields) != nil {
		return false
	}
	for key, raw := range fields {
		switch key {
		case "end_type", "msg_finish_attr", "answer_finish_attr", "reply_finish_attr", "packet_monitor_meta":
		case "conversation_id", "section_id":
			var id string
			if json.Unmarshal(raw, &id) != nil || (key == "conversation_id" && id != p.cursor.id) || (key == "section_id" && id != p.cursor.section) {
				return false
			}
		default:
			return false
		}
	}
	return true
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
	if len(p.buf)+len(chunk) > 8<<20 {
		return []doubaoEvent{{Err: &upstreamFailure{Code: "stream_truncated", Status: 502, Message: "oversized upstream event"}}}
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

func splitWorkFrame(raw []byte) (string, string) {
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
	return eventName, strings.Join(dataLines, "\n")
}

func (p *doubaoEvents) parseFrame(raw []byte) []doubaoEvent {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	eventName, dataStr := splitWorkFrame(raw)
	return p.parseData(eventName, dataStr)
}

func (p *doubaoEvents) parseData(eventName, dataStr string) []doubaoEvent {
	switch eventName {
	case "DOWNLINK_CMD", "AGENT_CMD_CALL", "AGENT_TOOL_CALL", "TOOL_CALL", "COMMAND":
		return []doubaoEvent{{Err: &upstreamFailure{Code: "unsupported_downlink", Status: 502, Message: "Work device and tool events are not supported"}}}
	}
	if eventName == "gateway-error" {
		return []doubaoEvent{{Err: classifyUpstreamBody(http.StatusBadGateway, []byte(dataStr))}}
	}
	if dataStr == "" {
		if eventName == "SSE_ACK" {
			return invalidCursor()
		}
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
		EndType        int              `json:"end_type"`
		Calls          []chatToolCall   `json:"tool_calls"`
		AckMeta        *ackMetadata     `json:"ack_client_meta"`
		Queries        []ackQuery       `json:"query_list"`
		ConversationID string           `json:"conversation_id"`
		Meta           *messagePosition `json:"meta"`
		MessageID      string           `json:"message_id"`
		Message        json.RawMessage  `json:"message"`
		Content        json.RawMessage  `json:"content"`
		PatchOp        []struct {
			PatchObject int `json:"patch_object"`
			PatchType   int `json:"patch_type"`
			PatchValue  struct {
				ContentBlock []sseBlock `json:"content_block"`
			} `json:"patch_value"`
		} `json:"patch_op"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(dataStr), &envelope); err != nil {
		if eventName == "SSE_ACK" || eventName == "FULL_MSG_NOTIFY" || eventName == "STREAM_MSG_NOTIFY" {
			return invalidCursor()
		}
		if eventName == "CHUNK_DELTA" || eventName == "STREAM_CHUNK" || eventName == "SSE_REPLY_END" {
			return []doubaoEvent{{Err: &upstreamFailure{Code: "stream_truncated", Status: 502, Message: "invalid upstream event"}}}
		}
		if eventName == "STREAM_ERROR" {
			return []doubaoEvent{{Err: classifyUpstreamBody(http.StatusBadGateway, []byte(dataStr))}}
		}
		return nil
	}

	var out []doubaoEvent
	if eventName == "STREAM_ERROR" || envelope.ErrorCode != 0 || envelope.Code != 0 || (envelope.ErrorDetails != nil && envelope.ErrorDetails.HasError) {
		return append(out, doubaoEvent{Err: classifyUpstreamBody(http.StatusBadGateway, []byte(dataStr))})
	}
	if eventName == "SSE_ACK" && !p.acceptAck(envelope.AckMeta, envelope.Queries) {
		return invalidCursor()
	}
	if !p.matches(envelope.ConversationID) || (envelope.Meta != nil && !p.matches(envelope.Meta.ConversationID)) {
		p.keepConversation = true
		return invalidCursor()
	}
	if p.turn != nil && p.turn.slot != nil && (!p.acknowledged || p.finished) {
		switch eventName {
		case "FULL_MSG_NOTIFY", "STREAM_MSG_NOTIFY", "STREAM_CHUNK", "CHUNK_DELTA":
			return invalidCursor()
		}
	}
	if len(envelope.Calls) > 0 {
		return []doubaoEvent{{Err: &upstreamFailure{Code: "invalid_tool_call", Status: 502, Message: "Unexpected Work tool call"}}}
	}
	switch eventName {
	case "SSE_REPLY_END":
		if p.finished {
			if p.endTrailer(envelope.EndType, dataStr) {
				return nil
			}
			return []doubaoEvent{{Err: &upstreamFailure{Code: "conflicting_reply_end", Message: "Conflicting Work end marker after reply finish", Status: 502}}}
		}
		if p.turn != nil && p.turn.slot != nil {
			if !p.acknowledged {
				return invalidCursor()
			}
			if envelope.EndType == 3 && p.cursor.index == 0 {
				return []doubaoEvent{{Err: &upstreamFailure{Code: "missing_assistant_position", Message: "Work reply finished before assistant position", Status: 502}}}
			}
		}
		// MsgFinish (1) and AnswerFinish (2) do not terminate a reply.
		if envelope.EndType == 3 {
			p.finished = true
			out = append(out, doubaoEvent{Done: true})
		}
	case "FULL_MSG_NOTIFY":
		var msg struct {
			messagePosition
			ContentBlock []sseBlock      `json:"content_block"`
			Content      json.RawMessage `json:"content"`
		}
		if json.Unmarshal(envelope.Message, &msg) != nil || !p.observePosition(msg.messagePosition) {
			return invalidCursor()
		}
		if msg.UserType == 2 {
			blocks := extractBlocks(msg.ContentBlock, msg.Content)
			out = append(out, p.applyBlocks(msg.MessageID, blocks, 2)...)
		}
	case "STREAM_MSG_NOTIFY":
		if envelope.Meta != nil {
			if !p.observePosition(*envelope.Meta) {
				return invalidCursor()
			}
			if envelope.Meta.UserType == 1 {
				return nil
			}
		}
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
		if (p.lastChunk == nil || p.lastChunk.BlockID == "") && envelope.Text != "" {
			p.produced = true
			out = append(out, doubaoEvent{Content: envelope.Text})
		}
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
		if reasoning {
			out = append(out, doubaoEvent{Reasoning: delta})
		} else {
			p.produced = true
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
	// Never echo raw upstream messages or verification data.
	msg := fmt.Sprintf("upstream status %d (code %d)", fallbackStatus, code)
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
		return &upstreamFailure{
			Code:             "captcha_required",
			Message:          "manual verification required in Doubao Work",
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
