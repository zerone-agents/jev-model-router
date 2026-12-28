package provider

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/zerone-agents/jev-model-router/internal/failurecapture"
	"github.com/zerone-agents/jev-model-router/internal/jsoncheck"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

const maxResponsesToMessagesInterleavedBytes = 4 << 20

func completeMessagesViaResponses(ctx *schemas.BifrostContext, client *bifrost.Bifrost, target routing.Target, p *PreparedMessages) (json.RawMessage, error) {
	body, err := buildResponsesBodyFromMessages(target, p)
	if err != nil {
		return nil, err
	}
	record := failurecapture.BeginNative(ctx, body)
	out, failure := client.Passthrough(ctx, schemas.OpenAI, nativeResponsesTransportRequest(target.Provider.Endpoint(), target.Model.UpstreamName, body))
	if ctx.Err() != nil || failure != nil {
		return nil, anthropicUpstreamError(ctx, failure)
	}
	if out == nil {
		return nil, nativeError(502)
	}
	failurecapture.RecordSDKHeaders(record, out.Headers)
	record(out.StatusCode, "application/json", out.Body, "complete")
	if out.StatusCode != 200 {
		err := nativeReportedError(out.StatusCode, out.Body, upstreamSecret(ctx)).(*routing.UpstreamError)
		addUpstreamRequestID(ctx, err.Details, out.Headers)
		err.RetryAfter = retryAfterHeaders(out.Headers)
		return nil, err
	}
	return convertResponsesToMessages(out.Body, target.Model.ID)
}

func streamMessagesViaResponses(ctx *schemas.BifrostContext, client *bifrost.Bifrost, target routing.Target, p *PreparedMessages, release func()) (MessageStream, error) {
	body, err := buildResponsesBodyFromMessages(target, p)
	if err != nil {
		ctx.Cancel()
		release()
		return nil, err
	}
	record := failurecapture.BeginNative(ctx, body)
	raw, failure := client.PassthroughStream(ctx, schemas.OpenAI, nativeResponsesTransportRequest(target.Provider.Endpoint(), target.Model.UpstreamName, body))
	if failure != nil {
		err := anthropicUpstreamError(ctx, failure)
		ctx.Cancel()
		release()
		return nil, err
	}
	return &responsesToMessagesStream{
		ctx:              ctx,
		transport:        &nativeTransportReader{ctx: ctx, ch: raw, record: record},
		record:           record,
		externalModel:    target.Model.ID,
		secret:           upstreamSecret(ctx),
		release:          release,
		textBlocks:       map[respTextKey]*respToMsgTextBlock{},
		toolBlocks:       map[string]*respToMsgToolBlock{},
		seenCallIDs:      map[string]bool{},
		outputIndexOwner: map[int]string{},
		itemOutputIndex:  map[string]int{},
		doneMsgItems:     map[string]bool{},
		msgItemIDs:       map[string]bool{},
		openIdx:          -1,
	}, nil
}

type respTextKey struct {
	itemID       string
	contentIndex int
}

type respToMsgTextBlock struct {
	key        respTextKey
	anthIndex  int
	started    bool
	stopped    bool
	done       bool
	textBuf    strings.Builder
	pendingBuf strings.Builder
}

type respToMsgToolBlock struct {
	itemID       string
	callID       string
	name         string
	outputIndex  *int
	hasAddedArgs bool
	addedArgsRaw string
	anthIndex    int
	started      bool
	stopped      bool
	done         bool
	argBuf       strings.Builder
	pendingBuf   strings.Builder
	finalArgs    string
}

type responsesToMessagesStream struct {
	ctx           *schemas.BifrostContext
	transport     *nativeTransportReader
	record        func(int, string, []byte, string)
	scanner       *bufio.Scanner
	zip           *gzip.Reader
	externalModel string
	secret        string
	release       func()
	once          sync.Once

	started        bool
	terminalSeen   bool
	terminalStatus string
	terminalReason string
	terminalOutput []json.RawMessage
	usage          responsesToMessagesUsage
	hasUsage       bool
	hasRespID      bool
	respID         string
	frames         int
	finished       bool

	nextAnthIdx   int
	openIdx       int // -1 if no Anthropic content block is currently open on wire
	openIsText    bool
	openTextKey   respTextKey
	openToolID    string
	bufferedBytes int

	textBlocks       map[respTextKey]*respToMsgTextBlock
	toolBlocks       map[string]*respToMsgToolBlock
	toolOrder        []string
	blockOrder       []any // *respToMsgTextBlock or *respToMsgToolBlock
	seenCallIDs      map[string]bool
	outputIndexOwner map[int]string
	itemOutputIndex  map[string]int
	doneMsgItems     map[string]bool
	msgItemIDs       map[string]bool

	queue []MessageEvent
}

func (s *responsesToMessagesStream) initScanner() error {
	if s.scanner != nil {
		return nil
	}
	buffered := bufio.NewReader(&nativeBoundedReader{reader: s.transport, remaining: nativeStreamLimit + 1})
	prefix, err := buffered.Peek(2)
	if err != nil {
		return nativeReaderError(err)
	}
	var source io.Reader = buffered
	if prefix[0] == 0x1f && prefix[1] == 0x8b {
		z, err := gzip.NewReader(buffered)
		if err != nil {
			return nativeError(502)
		}
		s.zip = z
		source = z
	}
	sc := bufio.NewScanner(&nativeBoundedReader{reader: failurecapture.ObserveNativeStream(source, s.record), remaining: nativeStreamLimit + 1})
	sc.Buffer(make([]byte, 8192), nativeFrameLimit+1)
	s.scanner = sc
	return nil
}

func (s *responsesToMessagesStream) enqueue(typ string, payload map[string]any, terminal bool) {
	b, _ := json.Marshal(payload)
	s.queue = append(s.queue, MessageEvent{Type: typ, Data: b, Terminal: terminal})
}

func (s *responsesToMessagesStream) lockResponseID(id string, required bool) error {
	if id == "" {
		if required && s.hasRespID {
			return nativeError(502)
		}
		return nil
	}
	if s.hasRespID && id != s.respID {
		return nativeError(502)
	}
	if !s.hasRespID {
		s.respID = id
		s.hasRespID = true
	}
	return nil
}

func (s *responsesToMessagesStream) bindOutputIndex(itemID string, idx *int) error {
	if idx == nil || itemID == "" {
		return nil
	}
	if *idx < 0 {
		return nativeError(502)
	}
	if owner, exists := s.outputIndexOwner[*idx]; exists && owner != itemID {
		return nativeError(502)
	}
	if prev, exists := s.itemOutputIndex[itemID]; exists && prev != *idx {
		return nativeError(502)
	}
	s.outputIndexOwner[*idx] = itemID
	s.itemOutputIndex[itemID] = *idx
	return nil
}

func (s *responsesToMessagesStream) reconcileTextBlock(tb *respToMsgTextBlock, fullText string) error {
	cur := tb.textBuf.String()
	if tb.stopped {
		if fullText != cur {
			return nativeError(502)
		}
		return nil
	}
	if fullText != cur {
		if strings.HasPrefix(fullText, cur) {
			return s.emitTextDelta(tb, fullText[len(cur):])
		}
		return nativeError(502)
	}
	return nil
}

func (s *responsesToMessagesStream) checkToolIdentity(tb *respToMsgToolBlock, callID, name string, outputIndex *int) error {
	if callID != "" && callID != tb.callID {
		return nativeError(502)
	}
	if name != "" && name != tb.name {
		return nativeError(502)
	}
	if outputIndex != nil {
		if err := s.bindOutputIndex(tb.itemID, outputIndex); err != nil {
			return err
		}
		if tb.outputIndex != nil && *outputIndex != *tb.outputIndex {
			return nativeError(502)
		}
		if tb.outputIndex == nil {
			idx := *outputIndex
			tb.outputIndex = &idx
		}
	}
	return nil
}

func (s *responsesToMessagesStream) ensureMessageStart(id string) {
	if s.started {
		return
	}
	s.started = true
	if id != "" {
		s.respID = id
		s.hasRespID = true
	} else if s.respID == "" {
		s.respID = "msg_responses"
	}
	s.enqueue("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id":            s.respID,
			"type":          "message",
			"role":          "assistant",
			"model":         s.externalModel,
			"content":       []any{},
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage":         map[string]any{},
		},
	}, false)
}

func (s *responsesToMessagesStream) addBuffered(n int) error {
	s.bufferedBytes += n
	if s.bufferedBytes > maxResponsesToMessagesInterleavedBytes {
		return nativeError(502)
	}
	return nil
}

// canOpenBlock enforces unified (output_index, content_index) scheduling across
// both text and tool blocks so no higher block can jump ahead of an unfinished
// or not-yet-arrived lower block.
func (s *responsesToMessagesStream) canOpenBlock(itemID string, isText bool, contentIdx int) bool {
	if s.openIdx != -1 {
		return false
	}
	myOut, hasMyOut := s.itemOutputIndex[itemID]
	if !hasMyOut {
		// Until output_index is bound by an event or terminal output array position,
		// buffer the block so it can never jump ahead of a lower-index item.
		return false
	}
	// Wait for all lower output_index items to finish and close.
	for _, entry := range s.blockOrder {
		switch other := entry.(type) {
		case *respToMsgTextBlock:
			if other.stopped {
				continue
			}
			if otherOut, ok := s.itemOutputIndex[other.key.itemID]; ok && otherOut < myOut {
				return false
			}
		case *respToMsgToolBlock:
			if other.stopped {
				continue
			}
			if otherOut, ok := s.itemOutputIndex[other.itemID]; ok && otherOut < myOut {
				return false
			}
		}
	}
	if !s.terminalSeen {
		for idx := 0; idx < myOut; idx++ {
			owner, exists := s.outputIndexOwner[idx]
			if !exists {
				return false
			}
			// A lower message item may still emit additional content blocks until
			// its output_item.done or terminal reconciliation completes.
			if s.msgItemIDs[owner] && !s.doneMsgItems[owner] {
				return false
			}
		}
	}
	if isText && contentIdx > 0 {
		for c := 0; c < contentIdx; c++ {
			earlier := s.textBlocks[respTextKey{itemID: itemID, contentIndex: c}]
			if earlier == nil {
				if !s.terminalSeen {
					return false
				}
				continue
			}
			if !earlier.stopped {
				return false
			}
		}
	}
	return true
}

func (s *responsesToMessagesStream) openTextBlock(tb *respToMsgTextBlock) {
	if tb.started || !s.canOpenBlock(tb.key.itemID, true, tb.key.contentIndex) {
		return
	}
	tb.anthIndex = s.nextAnthIdx
	s.nextAnthIdx++
	tb.started = true
	s.openIdx = tb.anthIndex
	s.openIsText = true
	s.openTextKey = tb.key
	s.enqueue("content_block_start", map[string]any{
		"type":          "content_block_start",
		"index":         tb.anthIndex,
		"content_block": map[string]any{"type": "text", "text": ""},
	}, false)
	if tb.pendingBuf.Len() > 0 {
		chunk := tb.pendingBuf.String()
		s.bufferedBytes -= len(chunk)
		tb.pendingBuf.Reset()
		s.enqueue("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": tb.anthIndex,
			"delta": map[string]any{"type": "text_delta", "text": chunk},
		}, false)
	}
}

func (s *responsesToMessagesStream) closeTextBlock(tb *respToMsgTextBlock) {
	if tb.stopped || !tb.started {
		return
	}
	tb.stopped = true
	s.enqueue("content_block_stop", map[string]any{
		"type":  "content_block_stop",
		"index": tb.anthIndex,
	}, false)
	if s.openIdx == tb.anthIndex {
		s.openIdx = -1
	}
}

func (s *responsesToMessagesStream) openToolBlock(tb *respToMsgToolBlock) {
	if tb.started || !s.canOpenBlock(tb.itemID, false, 0) {
		return
	}
	tb.anthIndex = s.nextAnthIdx
	s.nextAnthIdx++
	tb.started = true
	s.openIdx = tb.anthIndex
	s.openIsText = false
	s.openToolID = tb.itemID
	s.enqueue("content_block_start", map[string]any{
		"type":          "content_block_start",
		"index":         tb.anthIndex,
		"content_block": map[string]any{"type": "tool_use", "id": tb.callID, "name": tb.name, "input": map[string]any{}},
	}, false)
	if tb.pendingBuf.Len() > 0 {
		chunk := tb.pendingBuf.String()
		s.bufferedBytes -= len(chunk)
		tb.pendingBuf.Reset()
		s.enqueue("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": tb.anthIndex,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": chunk},
		}, false)
	}
}

func (s *responsesToMessagesStream) closeToolBlock(tb *respToMsgToolBlock) error {
	if tb.stopped || !tb.started {
		return nil
	}
	// Validate accumulated tool JSON strictly before emitting stop.
	rawArgs := tb.argBuf.String()
	compact, err := parseStrictJSONObjectRaw([]byte(rawArgs), "function_call.arguments")
	if err != nil {
		return nativeError(502)
	}
	tb.finalArgs = string(compact)
	tb.stopped = true
	s.enqueue("content_block_stop", map[string]any{
		"type":  "content_block_stop",
		"index": tb.anthIndex,
	}, false)
	if s.openIdx == tb.anthIndex {
		s.openIdx = -1
	}
	return nil
}

func (s *responsesToMessagesStream) emitTextDelta(tb *respToMsgTextBlock, delta string) error {
	if tb.stopped || tb.done {
		return nativeError(502)
	}
	tb.textBuf.WriteString(delta)
	if delta == "" {
		return nil
	}
	if !tb.started {
		if err := s.addBuffered(len(delta)); err != nil {
			return err
		}
		tb.pendingBuf.WriteString(delta)
		if s.canOpenBlock(tb.key.itemID, true, tb.key.contentIndex) {
			s.openTextBlock(tb)
		}
		return nil
	}
	if s.openIdx == tb.anthIndex {
		s.enqueue("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": tb.anthIndex,
			"delta": map[string]any{"type": "text_delta", "text": delta},
		}, false)
		return nil
	}
	return nativeError(502)
}

func (s *responsesToMessagesStream) emitToolDelta(tb *respToMsgToolBlock, delta string) error {
	if tb.stopped || tb.done {
		return nativeError(502)
	}
	tb.argBuf.WriteString(delta)
	if delta == "" {
		return nil
	}
	if !tb.started {
		if err := s.addBuffered(len(delta)); err != nil {
			return err
		}
		tb.pendingBuf.WriteString(delta)
		if s.canOpenBlock(tb.itemID, false, 0) {
			s.openToolBlock(tb)
		}
		return nil
	}
	if s.openIdx == tb.anthIndex {
		s.enqueue("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": tb.anthIndex,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": delta},
		}, false)
		return nil
	}
	return nativeError(502)
}

// reconcileToolArgs enforces that missing suffixes may only be emitted before
// content_block_stop. After done/stop, any extension or mismatch fails with 502.
func (s *responsesToMessagesStream) reconcileToolArgs(tb *respToMsgToolBlock, fullArgs string) error {
	compactFull, err := parseStrictJSONObjectRaw([]byte(fullArgs), "function_call.arguments")
	if err != nil {
		return nativeError(502)
	}
	canonFull := string(compactFull)
	if tb.hasAddedArgs && canonFull != tb.addedArgsRaw {
		return nativeError(502)
	}
	if tb.stopped {
		if canonFull != tb.finalArgs {
			return nativeError(502)
		}
		return nil
	}
	cur := tb.argBuf.String()
	if cur == "" {
		return s.emitToolDelta(tb, fullArgs)
	}
	if cur == fullArgs || cur == canonFull {
		return nil
	}
	if strings.HasPrefix(fullArgs, cur) {
		return s.emitToolDelta(tb, fullArgs[len(cur):])
	}
	if strings.HasPrefix(canonFull, cur) {
		return s.emitToolDelta(tb, canonFull[len(cur):])
	}
	return nativeError(502)
}

func (s *responsesToMessagesStream) flushPending() error {
	for {
		if s.openIdx != -1 {
			return nil
		}
		progressed := false
		for _, entry := range s.blockOrder {
			switch b := entry.(type) {
			case *respToMsgTextBlock:
				if b.stopped {
					continue
				}
				if !b.started {
					if b.pendingBuf.Len() == 0 && !b.done {
						continue
					}
					if !s.canOpenBlock(b.key.itemID, true, b.key.contentIndex) {
						continue
					}
					s.openTextBlock(b)
					progressed = true
				}
				if b.started && b.done {
					s.closeTextBlock(b)
					progressed = true
					break
				}
				if b.started {
					return nil
				}
			case *respToMsgToolBlock:
				if b.stopped {
					continue
				}
				if !b.started {
					if !s.canOpenBlock(b.itemID, false, 0) {
						continue
					}
					s.openToolBlock(b)
					progressed = true
				}
				if b.started && b.done {
					if err := s.closeToolBlock(b); err != nil {
						return err
					}
					progressed = true
					break
				}
				if b.started {
					return nil
				}
			}
			if progressed {
				break
			}
		}
		if !progressed {
			return nil
		}
	}
}

func (s *responsesToMessagesStream) getOrCreateTextBlock(itemID string, contentIndex int) *respToMsgTextBlock {
	if itemID != "" {
		s.msgItemIDs[itemID] = true
	}
	key := respTextKey{itemID: itemID, contentIndex: contentIndex}
	if tb := s.textBlocks[key]; tb != nil {
		return tb
	}
	tb := &respToMsgTextBlock{key: key}
	s.textBlocks[key] = tb
	s.blockOrder = append(s.blockOrder, tb)
	return tb
}

func (s *responsesToMessagesStream) processEvent(eventType string, raw []byte) error {
	if s.terminalSeen {
		return nativeError(502)
	}
	if jsoncheck.RejectDuplicateKeys(raw) != nil {
		return nativeError(502)
	}
	var env struct {
		Type         string `json:"type"`
		ItemID       string `json:"item_id"`
		OutputIndex  *int   `json:"output_index"`
		ContentIndex int    `json:"content_index"`
		Delta        string `json:"delta"`
		Text         string `json:"text"`
		Arguments    string `json:"arguments"`
		CallID       string `json:"call_id"`
		Name         string `json:"name"`
		Item         *struct {
			ID          string            `json:"id"`
			Type        string            `json:"type"`
			CallID      string            `json:"call_id"`
			Name        string            `json:"name"`
			Arguments   string            `json:"arguments"`
			OutputIndex *int              `json:"output_index"`
			Content     []json.RawMessage `json:"content"`
		} `json:"item"`
		Part *struct {
			Type string  `json:"type"`
			Text *string `json:"text"`
		} `json:"part"`
		Response *struct {
			ID                string            `json:"id"`
			Status            string            `json:"status"`
			Output            []json.RawMessage `json:"output"`
			Usage             json.RawMessage   `json:"usage"`
			Error             json.RawMessage   `json:"error"`
			IncompleteDetails *struct {
				Reason string `json:"reason"`
			} `json:"incomplete_details"`
		} `json:"response"`
		Usage json.RawMessage `json:"usage"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return nativeError(502)
	}
	if eventType == "" {
		eventType = env.Type
	} else if env.Type != "" && env.Type != eventType {
		return nativeError(502)
	}
	if !s.started && eventType != "response.created" && eventType != "response.failed" && eventType != "error" && eventType != "keepalive" {
		return nativeError(502)
	}

	switch eventType {
	case "response.created", "response.in_progress":
		id := ""
		if env.Response != nil {
			id = env.Response.ID
			if env.Response.Status != "" {
				if eventType == "response.created" && env.Response.Status != "queued" && env.Response.Status != "in_progress" {
					return nativeError(502)
				}
				if eventType == "response.in_progress" && env.Response.Status != "in_progress" {
					return nativeError(502)
				}
			}
		}
		if err := s.lockResponseID(id, false); err != nil {
			return err
		}
		if len(env.Usage) > 0 {
			s.hasUsage = true
			if err := s.usage.applyStart(env.Usage); err != nil {
				return err
			}
		}
		if env.Response != nil && len(env.Response.Usage) > 0 {
			s.hasUsage = true
			if err := s.usage.applyStart(env.Response.Usage); err != nil {
				return err
			}
		}
		s.ensureMessageStart(id)
		return nil

	case "response.output_item.added":
		if env.Item == nil {
			return nativeError(502)
		}
		if env.OutputIndex != nil && env.Item.OutputIndex != nil && *env.OutputIndex != *env.Item.OutputIndex {
			return nativeError(502)
		}
		s.ensureMessageStart("")
		switch env.Item.Type {
		case "message":
			if env.Item.ID != "" && s.doneMsgItems[env.Item.ID] {
				return nativeError(502)
			}
			outIdx := env.OutputIndex
			if outIdx == nil {
				outIdx = env.Item.OutputIndex
			}
			// Bind output_index and mark message identity BEFORE reconciling initial
			// text so out-of-order added items (e.g. m1 before m0) stay buffered.
			if err := s.bindOutputIndex(env.Item.ID, outIdx); err != nil {
				return err
			}
			if env.Item.ID != "" {
				s.msgItemIDs[env.Item.ID] = true
			}
			for contentIdx, rc := range env.Item.Content {
				var part struct {
					Type string  `json:"type"`
					Text *string `json:"text"`
				}
				if json.Unmarshal(rc, &part) != nil || part.Type != "output_text" {
					return nativeError(502)
				}
				tb := s.getOrCreateTextBlock(env.Item.ID, contentIdx)
				if part.Text != nil && *part.Text != "" {
					if err := s.reconcileTextBlock(tb, *part.Text); err != nil {
						return err
					}
				}
			}
			return nil
		case "function_call":
			itemID := strings.TrimSpace(env.Item.ID)
			callID := strings.TrimSpace(env.Item.CallID)
			name := strings.TrimSpace(env.Item.Name)
			if itemID == "" || callID == "" || name == "" {
				return nativeError(502)
			}
			if s.toolBlocks[itemID] != nil || s.seenCallIDs[callID] {
				return nativeError(502)
			}
			var outIdx *int
			if env.OutputIndex != nil {
				v := *env.OutputIndex
				outIdx = &v
			} else if env.Item.OutputIndex != nil {
				v := *env.Item.OutputIndex
				outIdx = &v
			}
			if err := s.bindOutputIndex(itemID, outIdx); err != nil {
				return err
			}
			tb := &respToMsgToolBlock{
				itemID:      itemID,
				callID:      callID,
				name:        name,
				outputIndex: outIdx,
			}
			if env.Item.Arguments != "" {
				compact, err := parseStrictJSONObjectRaw([]byte(env.Item.Arguments), "function_call.arguments")
				if err != nil {
					return nativeError(502)
				}
				tb.hasAddedArgs = true
				tb.addedArgsRaw = string(compact)
			}
			s.toolBlocks[itemID] = tb
			s.toolOrder = append(s.toolOrder, itemID)
			s.blockOrder = append(s.blockOrder, tb)
			s.seenCallIDs[callID] = true
			if s.canOpenBlock(tb.itemID, false, 0) {
				s.openToolBlock(tb)
			}
			return nil
		default:
			// Reject reasoning, built-in tools, unknown output items.
			return nativeError(502)
		}

	case "response.content_part.added":
		if env.Part == nil {
			return nativeError(502)
		}
		s.ensureMessageStart("")
		switch env.Part.Type {
		case "output_text":
			if env.ItemID != "" && s.doneMsgItems[env.ItemID] {
				return nativeError(502)
			}
			if err := s.bindOutputIndex(env.ItemID, env.OutputIndex); err != nil {
				return err
			}
			tb := s.getOrCreateTextBlock(env.ItemID, env.ContentIndex)
			if tb.stopped || tb.done {
				return nativeError(502)
			}
			if s.canOpenBlock(tb.key.itemID, true, tb.key.contentIndex) {
				s.openTextBlock(tb)
			}
			if env.Part.Text != nil && *env.Part.Text != "" {
				return s.reconcileTextBlock(tb, *env.Part.Text)
			}
			return nil
		case "refusal":
			return nativeError(502)
		default:
			return nativeError(502)
		}

	case "response.output_text.delta":
		if env.ItemID != "" && s.doneMsgItems[env.ItemID] {
			return nativeError(502)
		}
		if err := s.bindOutputIndex(env.ItemID, env.OutputIndex); err != nil {
			return err
		}
		s.ensureMessageStart("")
		tb := s.getOrCreateTextBlock(env.ItemID, env.ContentIndex)
		return s.emitTextDelta(tb, env.Delta)

	case "response.output_text.done":
		if env.ItemID != "" && s.doneMsgItems[env.ItemID] {
			return nativeError(502)
		}
		if err := s.bindOutputIndex(env.ItemID, env.OutputIndex); err != nil {
			return err
		}
		s.ensureMessageStart("")
		tb := s.getOrCreateTextBlock(env.ItemID, env.ContentIndex)
		if tb.stopped {
			if env.Text != "" && env.Text != tb.textBuf.String() {
				return nativeError(502)
			}
			return nil
		}
		if err := s.reconcileTextBlock(tb, env.Text); err != nil {
			return err
		}
		tb.done = true
		if s.openIdx == tb.anthIndex && tb.started {
			s.closeTextBlock(tb)
		}
		return s.flushPending()

	case "response.content_part.done":
		if env.ItemID != "" && s.doneMsgItems[env.ItemID] {
			return nativeError(502)
		}
		if err := s.bindOutputIndex(env.ItemID, env.OutputIndex); err != nil {
			return err
		}
		if env.Part != nil {
			if env.Part.Type != "output_text" {
				return nativeError(502)
			}
			if env.Part.Text != nil {
				tb := s.getOrCreateTextBlock(env.ItemID, env.ContentIndex)
				if err := s.reconcileTextBlock(tb, *env.Part.Text); err != nil {
					return err
				}
				tb.done = true
				if s.openIdx == tb.anthIndex && tb.started {
					s.closeTextBlock(tb)
				}
				return s.flushPending()
			}
		}
		return nil

	case "response.function_call_arguments.delta":
		tb := s.toolBlocks[env.ItemID]
		if tb == nil {
			// Tool delta without prior output_item.added is forbidden.
			return nativeError(502)
		}
		if err := s.checkToolIdentity(tb, env.CallID, env.Name, env.OutputIndex); err != nil {
			return err
		}
		return s.emitToolDelta(tb, env.Delta)

	case "response.function_call_arguments.done":
		tb := s.toolBlocks[env.ItemID]
		if tb == nil {
			return nativeError(502)
		}
		if err := s.checkToolIdentity(tb, env.CallID, env.Name, env.OutputIndex); err != nil {
			return err
		}
		if err := s.reconcileToolArgs(tb, env.Arguments); err != nil {
			return err
		}
		tb.done = true
		if s.openIdx == tb.anthIndex && tb.started {
			if err := s.closeToolBlock(tb); err != nil {
				return err
			}
		}
		return s.flushPending()

	case "response.output_item.done":
		if env.Item == nil {
			return nativeError(502)
		}
		if env.OutputIndex != nil && env.Item.OutputIndex != nil && *env.OutputIndex != *env.Item.OutputIndex {
			return nativeError(502)
		}
		switch env.Item.Type {
		case "message":
			if env.Item.ID != "" && s.doneMsgItems[env.Item.ID] {
				return nativeError(502)
			}
			outIdx := env.OutputIndex
			if outIdx == nil {
				outIdx = env.Item.OutputIndex
			}
			if err := s.bindOutputIndex(env.Item.ID, outIdx); err != nil {
				return err
			}
			seenInDone := map[respTextKey]bool{}
			for contentIdx, rc := range env.Item.Content {
				var part struct {
					Type string  `json:"type"`
					Text *string `json:"text"`
				}
				if json.Unmarshal(rc, &part) != nil || part.Type != "output_text" || part.Text == nil {
					return nativeError(502)
				}
				key := respTextKey{itemID: env.Item.ID, contentIndex: contentIdx}
				seenInDone[key] = true
				tb := s.getOrCreateTextBlock(env.Item.ID, contentIdx)
				if err := s.reconcileTextBlock(tb, *part.Text); err != nil {
					return err
				}
				tb.done = true
				if s.openIdx == tb.anthIndex && tb.started {
					s.closeTextBlock(tb)
				}
			}
			for key := range s.textBlocks {
				if key.itemID == env.Item.ID && !seenInDone[key] {
					return nativeError(502)
				}
			}
			if env.Item.ID != "" {
				s.doneMsgItems[env.Item.ID] = true
			}
			return s.flushPending()
		case "function_call":
			tb := s.toolBlocks[env.Item.ID]
			if tb == nil {
				// Tool completed without prior output_item.added is forbidden.
				return nativeError(502)
			}
			outIdx := env.OutputIndex
			if outIdx == nil {
				outIdx = env.Item.OutputIndex
			}
			if err := s.checkToolIdentity(tb, env.Item.CallID, env.Item.Name, outIdx); err != nil {
				return err
			}
			if err := s.reconcileToolArgs(tb, env.Item.Arguments); err != nil {
				return err
			}
			tb.done = true
			if s.openIdx == tb.anthIndex && tb.started {
				if err := s.closeToolBlock(tb); err != nil {
					return err
				}
			}
			return s.flushPending()
		default:
			return nativeError(502)
		}

	case "response.completed", "response.incomplete":
		if env.Response == nil {
			return nativeError(502)
		}
		if err := s.lockResponseID(env.Response.ID, true); err != nil {
			return err
		}
		if eventType == "response.completed" && env.Response.Status != "completed" {
			return nativeError(502)
		}
		if eventType == "response.incomplete" && env.Response.Status != "incomplete" {
			return nativeError(502)
		}
		if eventType == "response.completed" && env.Response.IncompleteDetails != nil && env.Response.IncompleteDetails.Reason != "" {
			return nativeError(502)
		}
		s.ensureMessageStart(env.Response.ID)
		if len(env.Response.Error) > 0 && !isRawNull(env.Response.Error) {
			return nativeError(502)
		}
		s.terminalStatus = env.Response.Status
		if env.Response.IncompleteDetails != nil {
			s.terminalReason = env.Response.IncompleteDetails.Reason
		}
		s.terminalOutput = env.Response.Output
		if len(env.Usage) > 0 {
			s.hasUsage = true
			if err := s.usage.apply(env.Usage); err != nil {
				return err
			}
		}
		if len(env.Response.Usage) > 0 {
			s.hasUsage = true
			if err := s.usage.apply(env.Response.Usage); err != nil {
				return err
			}
		}
		// Mark terminalSeen BEFORE flushing so higher-index blocks are no longer
		// held waiting for lower indices that do not exist in the final response.
		s.terminalSeen = true
		if err := s.reconcileTerminalOutput(); err != nil {
			return err
		}
		return nil

	case "response.failed", "error":
		return responsesReportedError(raw, s.secret)

	case "response.refusal.delta", "response.refusal.done",
		"response.reasoning_text.delta", "response.reasoning_text.done",
		"response.reasoning_summary_text.delta", "response.reasoning_summary_text.done":
		return nativeError(502)

	case "keepalive":
		return nil

	default:
		return nativeError(502)
	}
}

func (s *responsesToMessagesStream) reconcileTerminalOutput() error {
	seenTerminalTools := map[string]bool{}
	seenTerminalMsgs := map[string]bool{}
	seenTerminalTexts := map[respTextKey]bool{}
	for pos, ri := range s.terminalOutput {
		var item struct {
			ID          string            `json:"id"`
			Type        string            `json:"type"`
			CallID      string            `json:"call_id"`
			Name        string            `json:"name"`
			Arguments   *string           `json:"arguments"`
			OutputIndex *int              `json:"output_index"`
			Content     []json.RawMessage `json:"content"`
		}
		if json.Unmarshal(ri, &item) != nil {
			return nativeError(502)
		}
		if item.OutputIndex != nil && *item.OutputIndex != pos {
			return nativeError(502)
		}
		if item.ID != "" {
			if prev, exists := s.itemOutputIndex[item.ID]; exists && prev != pos {
				return nativeError(502)
			}
			p := pos
			if err := s.bindOutputIndex(item.ID, &p); err != nil {
				return err
			}
		}
		switch item.Type {
		case "message":
			if item.ID != "" {
				if seenTerminalMsgs[item.ID] {
					return nativeError(502)
				}
				seenTerminalMsgs[item.ID] = true
			}
			for contentIdx, rc := range item.Content {
				var part struct {
					Type string  `json:"type"`
					Text *string `json:"text"`
				}
				if json.Unmarshal(rc, &part) != nil || part.Type != "output_text" || part.Text == nil {
					return nativeError(502)
				}
				key := respTextKey{itemID: item.ID, contentIndex: contentIdx}
				if item.ID != "" && s.doneMsgItems[item.ID] && s.textBlocks[key] == nil {
					return nativeError(502)
				}
				seenTerminalTexts[key] = true
				tb := s.getOrCreateTextBlock(item.ID, contentIdx)
				if err := s.reconcileTextBlock(tb, *part.Text); err != nil {
					return err
				}
				tb.done = true
			}
		case "function_call":
			// Bidirectional check: reject unknown tools AND duplicate tools in terminal output.
			tb := s.toolBlocks[item.ID]
			if tb == nil || seenTerminalTools[item.ID] {
				return nativeError(502)
			}
			if item.CallID != tb.callID || item.Name != tb.name || item.Arguments == nil {
				return nativeError(502)
			}
			if err := s.checkToolIdentity(tb, item.CallID, item.Name, item.OutputIndex); err != nil {
				return err
			}
			if err := s.reconcileToolArgs(tb, *item.Arguments); err != nil {
				return err
			}
			seenTerminalTools[item.ID] = true
			tb.done = true
		default:
			return nativeError(502)
		}
	}

	// Bidirectional check: every previously added tool must appear in terminal output.
	for _, itemID := range s.toolOrder {
		if !seenTerminalTools[itemID] {
			return nativeError(502)
		}
	}
	// Reverse check: every previously emitted text block (item_id, content_index) must
	// appear in terminal output (reject omitted text blocks and swapped item IDs).
	for key := range s.textBlocks {
		if !seenTerminalTexts[key] {
			return nativeError(502)
		}
	}

	// Mark remaining open blocks done and flush in legal start->delta*->stop order.
	for _, entry := range s.blockOrder {
		switch b := entry.(type) {
		case *respToMsgTextBlock:
			b.done = true
		case *respToMsgToolBlock:
			b.done = true
		}
	}
	if s.openIdx != -1 {
		if s.openIsText {
			tb := s.textBlocks[s.openTextKey]
			if tb != nil {
				s.closeTextBlock(tb)
			}
		} else {
			tb := s.toolBlocks[s.openToolID]
			if tb != nil {
				if err := s.closeToolBlock(tb); err != nil {
					return err
				}
			}
		}
	}
	return s.flushPending()
}

func (s *responsesToMessagesStream) finalizeTerminal() error {
	// Strong post-condition: never emit message_delta/message_stop if any block
	// remains open, unemitted, or has unflushed pending bytes.
	if s.openIdx != -1 {
		return nativeError(502)
	}
	for _, entry := range s.blockOrder {
		switch b := entry.(type) {
		case *respToMsgTextBlock:
			if !b.stopped || b.pendingBuf.Len() > 0 {
				return nativeError(502)
			}
		case *respToMsgToolBlock:
			if !b.stopped || b.pendingBuf.Len() > 0 {
				return nativeError(502)
			}
		}
	}
	stopReason, err := mapResponsesStatusToAnthropicStop(s.terminalStatus, s.terminalReason, len(s.toolBlocks))
	if err != nil {
		return err
	}
	usage := map[string]any{"output_tokens": int64(0)}
	if s.hasUsage {
		built, err := s.usage.build()
		if err != nil {
			return err
		}
		usage = built
	}
	s.enqueue("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": nil},
		"usage": usage,
	}, false)
	s.enqueue("message_stop", map[string]any{"type": "message_stop"}, true)
	return nil
}

func (s *responsesToMessagesStream) Next(ctx context.Context) (MessageEvent, error) {
	for {
		if len(s.queue) > 0 {
			e := s.queue[0]
			s.queue = s.queue[1:]
			return e, nil
		}
		if s.finished {
			return MessageEvent{}, io.EOF
		}
		if ctx.Err() != nil {
			return MessageEvent{}, anthropicUpstreamError(s.ctx, nil)
		}
		if err := s.initScanner(); err != nil {
			return MessageEvent{}, err
		}
		eventType := ""
		var data strings.Builder
		present := false
		size := 0
		gotEvent := false
		for s.scanner.Scan() {
			line := s.scanner.Text()
			size += len(line) + 1
			if size > nativeFrameLimit {
				return MessageEvent{}, nativeError(502)
			}
			if line == "" {
				if !present {
					size = 0
					continue
				}
				gotEvent = true
				s.frames++
				if s.frames > maxMessagesStreamFrames {
					return MessageEvent{}, nativeError(502)
				}
				raw := []byte(data.String())
				if len(raw) == 0 || !json.Valid(raw) {
					return MessageEvent{}, nativeError(502)
				}
				if err := s.processEvent(eventType, raw); err != nil {
					return MessageEvent{}, err
				}
				if s.terminalSeen {
					// Drain to verify clean EOF (no trailing frames after terminal).
					for s.scanner.Scan() {
						tail := s.scanner.Text()
						if tail != "" && !strings.HasPrefix(tail, ":") {
							return MessageEvent{}, nativeError(502)
						}
					}
					if s.scanner.Err() != nil {
						return MessageEvent{}, nativeReaderError(s.scanner.Err())
					}
					if err := s.finalizeTerminal(); err != nil {
						return MessageEvent{}, err
					}
					s.finished = true
				}
				break
			}
			if strings.HasPrefix(line, ":") {
				continue
			}
			field, value, ok := strings.Cut(line, ":")
			if !ok {
				return MessageEvent{}, nativeError(502)
			}
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "event":
				if eventType != "" {
					return MessageEvent{}, nativeError(502)
				}
				eventType = value
				present = true
			case "data":
				if data.Len() > 0 {
					data.WriteByte('\n')
				}
				data.WriteString(value)
				present = true
			case "id", "retry":
				present = true
			default:
				return MessageEvent{}, nativeError(502)
			}
		}
		if s.scanner.Err() != nil {
			return MessageEvent{}, nativeReaderError(s.scanner.Err())
		}
		if !gotEvent && !s.terminalSeen {
			return MessageEvent{}, nativeError(502)
		}
	}
}

func (s *responsesToMessagesStream) Close() error {
	s.once.Do(func() {
		if s.zip != nil {
			_ = s.zip.Close()
		}
		if s.record != nil {
			s.record(0, "", nil, "closed")
		}
		s.ctx.Cancel()
		if s.release != nil {
			s.release()
		}
	})
	return nil
}
