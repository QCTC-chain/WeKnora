package openai_compat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// sseStream serializes one streaming completion response: OpenAI chunk
// frames, heartbeat comments, and the terminal [DONE] sentinel. All writes
// go through one mutex because bus handlers (agent goroutine) and the
// heartbeat ticker (own goroutine) interleave.
//
// Frame grammar (docs §4.2):
//
//	: keep-alive                    (comment line, pre-first-delta only)
//	data: {"id":…,"choices":[{"delta":{…}}]}
//	data: [DONE]
type sseStream struct {
	c       *gin.Context
	id      string
	model   string
	created int64

	// M2-6 telemetry: startedAt + agentID feed the TTFB histogram on the
	// first content frame (keep-alive frames do not count).
	startedAt time.Time
	agentID   string
	ttfbDone  bool

	mu             sync.Mutex
	contentStarted bool
	closed         bool
}

func newSSEStream(c *gin.Context, model string) *sseStream {
	return &sseStream{
		c:         c,
		id:        "chatcmpl-" + uuid.New().String(),
		model:     model,
		created:   time.Now().Unix(),
		startedAt: time.Now(),
		agentID:   "unknown",
	}
}

// setHeaders installs the SSE response headers plus the gateway trace
// headers. Call once before the first frame; gin writes the status with it.
func (s *sseStream) setHeaders(agentID, sessionID string) {
	if agentID != "" {
		s.agentID = agentID
	}
	header := s.c.Writer.Header()
	header.Set("Content-Type", "text/event-stream")
	header.Set("Cache-Control", "no-cache")
	header.Set("X-Accel-Buffering", "no")
	if agentID != "" {
		header.Set("X-WeKnora-Agent-Id", agentID)
	}
	if sessionID != "" {
		header.Set("X-WeKnora-Session-Id", sessionID)
	}
	header.Set("X-WeKnora-Gateway-Version", GatewayVersion)
}

// writeFrame emits one raw SSE frame. Returns false once the client is gone
// or the stream is closed; later writes become cheap no-ops.
func (s *sseStream) writeFrame(frame string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	if _, err := s.c.Writer.WriteString(frame); err != nil {
		s.closed = true
		return false
	}
	s.c.Writer.Flush()
	return true
}

// heartbeat emits the keep-alive comment line. It is skipped once real
// content has flowed (docs §9: the heartbeat only guards the silent warm-up)
// and after the stream closes.
func (s *sseStream) heartbeat() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.contentStarted {
		return
	}
	if _, err := s.c.Writer.WriteString(": keep-alive\n\n"); err == nil {
		s.c.Writer.Flush()
	}
}

// chunk writes one chat.completion.chunk frame. A non-empty content or
// reasoning delta marks the content as started, ending the heartbeat window.
func (s *sseStream) chunk(delta *Delta, finish string, usage *Usage, meta *CompletionMeta) bool {
	if delta != nil && (delta.Content != "" || delta.ReasoningContent != "") {
		s.mu.Lock()
		s.contentStarted = true
		if !s.ttfbDone {
			s.ttfbDone = true
			gatewayMetrics.observeTTFB(protoOpenAI, s.agentID, time.Since(s.startedAt))
		}
		s.mu.Unlock()
	}
	payload := ChatCompletionChunk{
		ID:      s.id,
		Object:  "chat.completion.chunk",
		Created: s.created,
		Model:   s.model,
		Choices: []ChunkChoice{{Index: 0, Delta: delta, FinishReason: finish}},
		Usage:   usage,
		Meta:    meta,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return false
	}
	return s.writeFrame("data: " + string(body) + "\n\n")
}

// streamError writes the mid-stream failure frame (docs §4.3): once 200 and
// the SSE content type are out, failures travel as data frames.
func (s *sseStream) streamError(message string) {
	body, err := json.Marshal(ErrorEnvelope{Error: ErrorBody{
		Message: message,
		Type:    "server_error",
	}})
	if err != nil {
		return
	}
	s.writeFrame("data: " + string(body) + "\n\n")
}

// finish closes the stream: terminal chunk (finish_reason + usage + meta)
// followed by the [DONE] sentinel.
func (s *sseStream) finish(usage *Usage, meta *CompletionMeta) {
	s.chunk(&Delta{}, FinishStop, usage, meta)
	s.writeFrame("data: [DONE]\n\n")
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
}

// close stops further writes (disconnect paths that skip finish).
func (s *sseStream) close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
}

// turnStream is the protocol-facing stream the shared gateway turn runner
// writes to. Two implementations exist: sseStream (OpenAI chunk grammar,
// M1) and anthropicStream (Anthropic Messages SSE grammar, M2-5). The
// streamTranslator and runGatewayTurnStream are protocol-agnostic and talk
// only to this interface.
type turnStream interface {
	// setHeaders installs SSE response headers + gateway trace headers.
	setHeaders(agentID, sessionID string)
	// beginAssistant emits the protocol's assistant-channel start frame.
	beginAssistant()
	// contentLine writes one status/tool/citation text line.
	contentLine(line string)
	// reasoningDelta streams uncollapsed reasoning thought.
	reasoningDelta(text string)
	// collapsedThought streams a collapsed thought (<think>…</think>).
	collapsedThought(text string)
	// errorFrame writes a mid-stream failure frame.
	errorFrame(message string)
	// finishFrame writes the terminal frame(s) with usage + meta.
	finishFrame(usage *Usage, meta *CompletionMeta)
	// bridgeToolCalls emits the M3-1 client tool calls of a suspension
	// (OpenAI delta.tool_calls / Anthropic tool_use blocks).
	bridgeToolCalls(calls []outboundCall)
	// finishBridge closes the stream after bridgeToolCalls with the
	// protocol's tool-call stop reason.
	finishBridge(usage *Usage, meta *CompletionMeta)
	// close stops further writes (disconnect paths).
	close()
	// heartbeatTick emits the keep-alive (pre-content only).
	heartbeatTick()
}

// --- sseStream as a turnStream (OpenAI grammar) ---

func (s *sseStream) beginAssistant() { s.chunk(&Delta{Role: "assistant"}, "", nil, nil) }
func (s *sseStream) contentLine(line string) {
	s.chunk(&Delta{Content: line}, "", nil, nil)
}
func (s *sseStream) reasoningDelta(text string) {
	s.chunk(&Delta{ReasoningContent: text}, "", nil, nil)
}
func (s *sseStream) collapsedThought(text string) {
	s.chunk(&Delta{Content: "<think>" + text + "</think>"}, "", nil, nil)
}
func (s *sseStream) errorFrame(message string) { s.streamError(message) }
func (s *sseStream) finishFrame(usage *Usage, meta *CompletionMeta) {
	s.finish(usage, meta)
}
func (s *sseStream) heartbeatTick() { s.heartbeat() }

// bridgeToolCalls emits one chat.completion.chunk per client tool call; the
// caller streams them in model order before finishBridge.
func (s *sseStream) bridgeToolCalls(calls []outboundCall) {
	for i, call := range calls {
		s.chunk(&Delta{ToolCalls: []OutToolCallDelta{{
			Index: i, ID: call.WireID, Type: "function",
			Function: &OutFnCall{Name: call.WireToolName(), Arguments: call.Arguments},
		}}}, "", nil, nil)
	}
}

// finishBridge closes the stream with finish_reason "tool_calls".
func (s *sseStream) finishBridge(usage *Usage, meta *CompletionMeta) {
	s.chunk(&Delta{}, FinishToolCalls, usage, meta)
	s.writeFrame("data: [DONE]\n\n")
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
}

// startHeartbeat runs the keep-alive ticker until stop is closed. The ticker
// goroutine owns no state: s.heartbeat() no-ops once content started.
func startHeartbeat(stream turnStream, interval time.Duration, stop <-chan struct{}) {
	if interval <= 0 {
		interval = config.DefaultGatewayHeartbeatInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			stream.heartbeatTick()
		case <-stop:
			return
		}
	}
}

// streamTranslator turns internal agent events into SSE frames (docs §8) and
// mirrors the aggregator's accumulation so the assistant row is persisted
// with exactly what the client saw (plus the citation block).
type streamTranslator struct {
	stream turnStream

	// thoughtMode / progressMode come from the gateway config (docs §8):
	// reasoning|collapse|drop and text|drop.
	thoughtMode  string
	progressMode string

	// stripTags removes inline WeKnora citation tags (<kb/>, <web/>) from
	// the answer body (gateway.strip_citation_tags, default on) so
	// OpenAI-compatible clients get clean Markdown; the appended source
	// list carries the citations. The stripper holds chunk-boundary
	// fragments between feed calls (guarded by mu).
	stripTags bool
	stripper  citationTagStripper

	// brand rewrites the product name in the reasoning channel; answerBrand
	// does the same for the final-answer stream, so every client-visible text
	// channel is white-labelled. Each channel needs its own hold-back state.
	brand       brandRewriter
	answerBrand brandRewriter

	// pendingTool holds the tool name of a tool_call whose result has not
	// arrived yet (docs §8: same-name consecutive events merge into ONE
	// line, sent once). The line is emitted when the result lands, as
	// "[工具] name → result-summary"; a new different call flushes the
	// pending one as "调用中" first.
	pendingTool string

	mu          sync.Mutex
	answer      strings.Builder
	refs        []*types.SearchResult
	finalAnswer string
	usage       *Usage
	failed      error

	// M2-6 telemetry: internal rounds (complete.TotalSteps), the sampled
	// event journal (audit_payload retention) and translation-drop counts.
	startedAt time.Time
	rounds    int
	journal   []turnJournalEntry

	// M3-1 tool bridge: the external_tool_call prompt the run raised, and
	// whether the run actually suspended on it (complete.Suspended).
	bridgeReq     *bridgeSuspension
	bridgeSuspend *types.PromptSuspension

	done     chan struct{} // answer finished or failure arrived
	complete chan struct{} // complete event or failure arrived
	doneOnce sync.Once
	compOnce sync.Once
}

// turnJournalEntry is one sampled event-flow record (audit_payload §6).
type turnJournalEntry struct {
	// T is ms since the translator started.
	T     int64  `json:"t_ms"`
	Event string `json:"event"`
	Note  string `json:"note,omitempty"`
	Drops int    `json:"drops,omitempty"`
}

// turnTelemetry is the per-turn observability payload the stream runner
// hands back to the completion handler (metrics + audit event log).
type turnTelemetry struct {
	Rounds int `json:"rounds"`
	Drops  int `json:"drops"`
	// AnswerRunes is the client-visible answer size (amplification input).
	AnswerRunes int                `json:"answer_runes,omitempty"`
	Events      []turnJournalEntry `json:"events,omitempty"`
}

// gatewayJournalMax caps the sampled event journal; beyond it only a drop
// summary survives.
const gatewayJournalMax = 40

// journalDrop records a drop-flavored event-flow entry (counts toward the
// telemetry drop total).
func (t *streamTranslator) journalDrop(name, note string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.journalLocked(name, note)
	if n := len(t.journal); n > 0 {
		dropped(&t.journal[n-1])
	}
}

// journalEvent records one event-flow entry (oldest-first, capped).
func (t *streamTranslator) journalEvent(name, note string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.journalLocked(name, note)
}

// journalLocked appends when the caller already holds t.mu.
func (t *streamTranslator) journalLocked(name, note string) {
	entry := turnJournalEntry{
		T:     time.Since(t.startedAt).Milliseconds(),
		Event: name,
		Note:  firstLine(note),
	}
	if len(entry.Note) > 160 {
		entry.Note = string([]rune(entry.Note)[:160])
	}
	if len(t.journal) < gatewayJournalMax {
		t.journal = append(t.journal, entry)
		return
	}
	// Over the cap: keep the newest entries instead of growing.
	t.journal = append(t.journal[:gatewayJournalMax-1], entry)
}

func newStreamTranslator(stream turnStream, thoughtMode, progressMode string, stripCitationTags bool) *streamTranslator {
	return &streamTranslator{
		stream:       stream,
		thoughtMode:  thoughtMode,
		progressMode: progressMode,
		stripTags:    stripCitationTags,
		startedAt:    time.Now(),
		done:         make(chan struct{}),
		complete:     make(chan struct{}),
	}
}

func (t *streamTranslator) closeDone() { t.doneOnce.Do(func() { close(t.done) }) }
func (t *streamTranslator) closeComplete() {
	t.compOnce.Do(func() { close(t.complete) })
}

// content emits one status text line in the answer channel. Tool lines,
// progress notes and appended citations are complete strings, so they are
// rewritten in one pass; the final-answer stream keeps its own chunk-safe
// rewriter (answerBrand).
func (t *streamTranslator) content(line string) {
	line = replaceBrandFold(line)
	if strings.TrimSpace(line) == "" {
		return
	}
	t.stream.contentLine(line)
}

// thoughtText rewrites one reasoning chunk (flushing on Done) under the
// translator lock, so the stream-end flush cannot race with a late event.
func (t *streamTranslator) thoughtText(chunk string, done bool) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := t.brand.feed(chunk)
	if done {
		out += t.brand.flush()
	}
	return out
}

// flushThought releases a reasoning fragment still held back for the
// product-name rewrite when a run ends without the thought Done marker. It is
// a no-op when nothing is held or reasoning is dropped.
func (t *streamTranslator) flushThought() {
	if t == nil || t.thoughtMode == config.GatewayThoughtModeDrop {
		return
	}
	t.mu.Lock()
	content := t.brand.flush()
	t.mu.Unlock()
	if content == "" {
		return
	}
	if t.thoughtMode == config.GatewayThoughtModeCollapse {
		t.content("<think>" + content + "</think>")
		return
	}
	t.stream.reasoningDelta(content)
}

// flushAnswer releases a final-answer fragment still held back for the
// product-name rewrite when the run ends without the answer Done marker.
func (t *streamTranslator) flushAnswer() {
	t.mu.Lock()
	content := t.answerBrand.flush()
	if content != "" {
		t.answer.WriteString(content)
	}
	t.mu.Unlock()
	if content != "" {
		t.stream.contentLine(content)
	}
}

// register wires the translator onto the bus. Unknown/ignored event classes
// (chat.*, plan/step, compaction, memory, artifacts…) simply have no handler.
func (t *streamTranslator) register(bus *event.EventBus) {
	bus.On(event.EventAgentThought, func(_ context.Context, evt event.Event) error {
		data, ok := evt.Data.(event.AgentThoughtData)
		if !ok {
			return nil
		}
		if t.thoughtMode == config.GatewayThoughtModeDrop {
			if strings.TrimSpace(data.Content) == "" {
				return nil
			}
			gatewayMetrics.observeTranslationDrop(dropThoughtDropped)
			t.journalDrop("thought", "dropped(thought_mode=drop)")
			return nil
		}
		// Rewrite before the mode switch: collapse folds the rewritten thought
		// into content, reasoning streams it as a delta.
		content := t.thoughtText(data.Content, data.Done)
		if strings.TrimSpace(content) == "" {
			return nil
		}
		if t.thoughtMode == config.GatewayThoughtModeCollapse {
			t.content("<think>" + content + "</think>")
			return nil
		}
		t.stream.reasoningDelta(content)
		return nil
	})

	toolLine := func(name, status string) string {
		return "[工具] " + name + " → " + status
	}
	bus.On(event.EventAgentToolCall, func(_ context.Context, evt event.Event) error {
		data, ok := evt.Data.(event.AgentToolCallData)
		if !ok {
			return nil
		}
		if t.progressMode == config.GatewayProgressModeDrop {
			gatewayMetrics.observeTranslationDrop(dropProgressDropped)
			t.journalDrop("tool_call", data.ToolName+" dropped(progress_mode=drop)")
			return nil
		}
		t.mu.Lock()
		pending := t.pendingTool
		t.pendingTool = data.ToolName
		t.mu.Unlock()
		if pending != "" && pending != data.ToolName {
			gatewayMetrics.observeTranslationDrop(dropToolMerged)
			t.journalDrop("tool_call", pending+" merged into status line")
			t.content(toolLine(pending, "调用中"))
		}
		return nil
	})
	bus.On(event.EventAgentToolResult, func(_ context.Context, evt event.Event) error {
		data, ok := evt.Data.(event.AgentToolResultData)
		if !ok {
			return nil
		}
		if t.progressMode == config.GatewayProgressModeDrop {
			gatewayMetrics.observeTranslationDrop(dropProgressDropped)
			t.journalDrop("tool_result", data.ToolName+" dropped(progress_mode=drop)")
			return nil
		}
		t.mu.Lock()
		pending := t.pendingTool
		t.pendingTool = ""
		t.mu.Unlock()
		status := summarizeToolOutput(data.Output)
		if data.Error != "" {
			status = "失败: " + firstLine(data.Error)
		}
		if pending != "" && pending != data.ToolName {
			// A previous tool never got its result; show it first.
			gatewayMetrics.observeTranslationDrop(dropToolMerged)
			t.journalDrop("tool_call", pending+" merged into status line")
			t.content(toolLine(pending, "调用中"))
		}
		t.content(toolLine(data.ToolName, status))
		return nil
	})
	bus.On(event.EventAgentProgress, func(_ context.Context, evt event.Event) error {
		data, ok := evt.Data.(event.AgentProgressData)
		if !ok {
			return nil
		}
		if t.progressMode == config.GatewayProgressModeDrop {
			gatewayMetrics.observeTranslationDrop(dropProgressDropped)
			t.journalDrop("progress", "dropped(progress_mode=drop)")
			return nil
		}
		t.content(firstLine(data.Content))
		return nil
	})
	bus.On(event.EventAgentCommandOutput, func(_ context.Context, evt event.Event) error {
		data, ok := evt.Data.(event.CommandOutputData)
		if !ok {
			return nil
		}
		if t.progressMode == config.GatewayProgressModeDrop {
			gatewayMetrics.observeTranslationDrop(dropProgressDropped)
			t.journalDrop("command_output", "dropped(progress_mode=drop)")
			return nil
		}
		command := strings.TrimSpace(data.Command)
		if command == "" {
			command = "命令"
		}
		t.content(firstLine("[命令] " + command))
		return nil
	})

	bus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		data, ok := evt.Data.(event.AgentFinalAnswerData)
		if !ok {
			return nil
		}
		t.mu.Lock()
		content := data.Content
		if t.stripTags {
			content = t.stripper.feed(content)
		}
		// White-label the product name before it reaches either the client or
		// the persisted assistant row. The rewriter holds a token split across
		// chunks and releases it on Done.
		content = t.answerBrand.feed(content)
		if data.Done {
			content += t.answerBrand.flush()
		}
		t.answer.WriteString(content)
		if data.IsFallback && strings.TrimSpace(content) != "" {
			// The fallback marker rides the first fallback chunk, mirroring
			// the web stream's fallback note.
			t.answer.WriteString("\n[未命中知识库,以下为模型直答]")
		}
		if data.Done {
			t.closeDone()
		}
		t.mu.Unlock()
		if content != "" {
			// Whitespace-only deltas are real Markdown: the newlines and
			// spaces between blocks often arrive as standalone chunks, and
			// dropping them crams headings and list items onto one line for
			// clients while the persisted answer stays clean. Only skip
			// genuinely empty deltas.
			t.stream.contentLine(content)
		}
		return nil
	})
	bus.On(event.EventAgentReferences, func(_ context.Context, evt event.Event) error {
		data, ok := evt.Data.(event.AgentReferencesData)
		if !ok {
			return nil
		}
		t.mu.Lock()
		t.refs = appendReferences(t.refs, data.References)
		t.mu.Unlock()
		return nil
	})
	bus.On(event.EventAgentComplete, func(_ context.Context, evt event.Event) error {
		data, ok := evt.Data.(event.AgentCompleteData)
		if !ok {
			return nil
		}
		t.mu.Lock()
		if data.FinalAnswer != "" {
			t.finalAnswer = data.FinalAnswer
		}
		if len(data.KnowledgeRefs) > 0 {
			t.refs = appendReferences(t.refs, data.KnowledgeRefs)
		}
		if tu, ok := data.Usage.(*types.TokenUsage); ok && tu != nil {
			t.usage = &Usage{
				PromptTokens:     int64(tu.PromptTokens),
				CompletionTokens: int64(tu.CompletionTokens),
				TotalTokens:      int64(tu.TotalTokens),
			}
		}
		t.rounds = data.TotalSteps
		t.journalLocked("complete", fmt.Sprintf("rounds=%d", data.TotalSteps))
		if susp, ok := data.Suspended.(*types.PromptSuspension); ok && susp != nil &&
			susp.Kind == types.AgentPromptKindExternalToolCall {
			t.bridgeSuspend = susp
		}
		t.closeComplete()
		t.mu.Unlock()
		return nil
	})
	bus.On(event.EventError, func(_ context.Context, evt event.Event) error {
		data, ok := evt.Data.(event.ErrorData)
		if !ok {
			return nil
		}
		t.mu.Lock()
		if t.failed == nil {
			t.failed = errors.New(data.Error)
		}
		t.closeDone()
		t.closeComplete()
		t.mu.Unlock()
		return nil
	})
	// Unattended runs auto-handle prompts; a stray non-bridge prompt folds
	// into a line instead of stalling the stream (docs §8 defensive rule).
	// The M3-1 bridge prompt is captured instead: if the run suspends on it,
	// its calls become the response's tool_calls.
	bus.On(event.EventAgentPromptRequired, func(_ context.Context, evt event.Event) error {
		data, ok := evt.Data.(event.AgentPromptRequiredData)
		if !ok {
			return nil
		}
		if data.Kind == types.AgentPromptKindExternalToolCall {
			var req types.ExternalToolCallPromptRequest
			if err := json.Unmarshal(data.Request, &req); err == nil {
				t.mu.Lock()
				t.bridgeReq = &bridgeSuspension{PromptID: data.PendingID, Calls: req.Calls}
				t.mu.Unlock()
			}
			return nil
		}
		t.content(fmt.Sprintf("[提示] 智能体请求人工输入(%s),网关以无人值守模式继续。", data.Kind))
		return nil
	})
}

// fail records a run-level failure (AgentQA returning an error).
func (t *streamTranslator) fail(err error) {
	t.mu.Lock()
	if t.failed == nil {
		t.failed = err
	}
	t.closeDone()
	t.closeComplete()
	t.mu.Unlock()
}

// telemetry aggregates the M2-6 observability payload: internal rounds,
// translation-drop count and the sampled event journal. Drop entries are
// tagged at record time via the dropped() helper.
func (t *streamTranslator) telemetry() *turnTelemetry {
	t.mu.Lock()
	defer t.mu.Unlock()
	tel := &turnTelemetry{Rounds: t.rounds, AnswerRunes: t.answer.Len()}
	drops := 0
	for _, entry := range t.journal {
		drops += entry.Drops
	}
	tel.Drops = drops
	if len(t.journal) > 0 {
		tel.Events = append(tel.Events, t.journal...)
	}
	return tel
}

// dropped marks a journal entry as a translation drop.
func dropped(entry *turnJournalEntry) { entry.Drops = 1 }

// snapshot returns the accumulated answer, references, usage and failure.
func (t *streamTranslator) snapshot() (string, []*types.SearchResult, *Usage, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	text := t.answer.String()
	if strings.TrimSpace(text) == "" && t.finalAnswer != "" {
		text = t.finalAnswer
		if t.stripTags {
			text = stripCitationTagsComplete(text)
		}
		text = replaceBrandFold(text)
	}
	return text, t.refs, t.usage, t.failed
}

// bridge returns the captured suspension when the run ended waiting on the
// external_tool_call prompt it raised, with an expiry fill-in for prompts
// that carry none.
func (t *streamTranslator) bridge() *bridgeSuspension {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.bridgeSuspend == nil || t.bridgeReq == nil || t.bridgeSuspend.PromptID != t.bridgeReq.PromptID {
		return nil
	}
	out := *t.bridgeReq
	out.ExpiresAt = t.bridgeSuspend.ExpiresAt
	return &out
}

// runGatewayTurnStream is the streaming twin of runGatewayTurn: same
// message rows, same QARequest semantics, same timeout — but agent events
// translate to SSE frames as they arrive, a heartbeat guards the warm-up,
// and the terminal frames carry usage plus meta.
//
// Returned end reason feeds the audit trail (docs §6):
// completed | error | timeout | disconnect | disconnect_run_completed.
func (h *GatewayHandler) runGatewayTurnStream(
	ctx context.Context,
	session *types.Session,
	agent *types.CustomAgent,
	turn *renderedTurn,
	stream turnStream,
	tm *turnMessages,
	qa *types.QARequest,
) (string, *Usage, *turnTelemetry) {
	userMsg, assistantMsg, err := h.createTurnMessages(ctx, session, turn, tm)
	if err != nil {
		stream.errorFrame("Failed to create gateway messages")
		stream.finishFrame(nil, nil)
		return "error", nil, &turnTelemetry{}
	}

	translator := newStreamTranslator(
		stream,
		h.gateway.EffectiveThoughtMode(),
		h.gateway.EffectiveProgressMode(),
		h.gateway.EffectiveStripCitationTags(),
	)
	bus := event.NewEventBus()
	translator.register(bus)

	runParent := ctx
	if !h.gateway.EffectiveCancelOnDisconnect() {
		// Docs §8: with cancel_on_disconnect=false the run finishes even if
		// the client hangs up — already-spent tokens are not wasted.
		runParent = context.WithoutCancel(ctx)
	}
	runCtx, cancel := context.WithTimeout(runParent, h.gateway.EffectiveRequestTimeout())
	defer cancel()

	qaFinished := h.launchAgentQA(runCtx, session, agent, turn, userMsg, assistantMsg, bus, translator.fail, qa)

	hbStop := make(chan struct{})
	defer close(hbStop)
	go startHeartbeat(stream, h.gateway.EffectiveHeartbeatInterval(), hbStop)

	// First protocol frame: the assistant role delta.
	stream.beginAssistant()

	reason := "completed"
	select {
	case <-translator.done:
		if agent.IsAgentMode() {
			// Answer events arrived; give the completion event a grace
			// window for usage/references (same as the non-stream caller).
			grace := time.NewTimer(askCompleteWait)
			select {
			case <-translator.complete:
			case <-runCtx.Done():
				reason = timeoutReason(ctx, h.gateway)
			case <-grace.C:
				logger.Warnf(ctx, "[gateway] stream: completion grace elapsed: session=%s", session.ID)
			}
			grace.Stop()
		}
		// Quick-answer pipeline (KnowledgeQA): the final answer chunk closed
		// done and references already arrived (pre-answer); no completion
		// event follows, so waiting out the grace would only delay the
		// finish frame.
	case <-translator.complete:
	case <-qaFinished:
		if agent.IsAgentMode() {
			// QA service returned without emitting events: surface the empty
			// answer instead of waiting out the full budget.
			break
		}
		// KnowledgeQA returns right after initiating the async pipeline
		// (session_knowledge_qa.go logs "initiated" and returns), so its
		// return is NOT a completion signal — the answer is still streaming
		// on the bus. Keep the frame open until the final answer chunk;
		// closing here would finish with an empty answer and cancel the
		// in-flight LLM stream. Setup failures still surface promptly:
		// translator.fail closes done/complete with the error recorded.
		select {
		case <-translator.done:
		case <-translator.complete:
		case <-runCtx.Done():
			reason = timeoutReason(ctx, h.gateway)
		}
	case <-runCtx.Done():
		reason = timeoutReason(ctx, h.gateway)
	}

	translator.flushThought()
	translator.flushAnswer()
	text, refs, usage, failure := translator.snapshot()
	meta := &CompletionMeta{
		Warnings:  turn.Warnings,
		AgentID:   agent.ID,
		SessionID: session.ID,
	}

	switch {
	case reason == "disconnect":
		// Client gone: persist what arrived; no further frames possible.
		stream.close()
	case reason == "timeout":
		note := "[网关] 响应超时,以上为已产生的部分内容。"
		if strings.TrimSpace(text) == "" {
			note = "[网关] 响应超时,未产生任何内容。"
		}
		translator.content("\n" + note)
		text += "\n" + note
		meta.Warnings = append(meta.Warnings, "[网关] 响应超时,返回已产生的部分内容")
		stream.finishFrame(usage, meta)
	case failure != nil:
		stream.errorFrame("Agent run failed: " + failure.Error())
		if strings.TrimSpace(text) == "" {
			text = "The answer failed: " + failure.Error()
		}
		reason = "error"
		stream.finishFrame(usage, meta)
	default:
		if susp := translator.bridge(); susp != nil {
			// M3-1: the run parked on client-tool calls. Mark the row awaiting
			// input before the frames land, then emit the tool_calls deltas and
			// finish with reason "tool_calls" for the follow-up results.
			meta.BridgePending = true
			markBridgeAwaitingInput(ctx, h.messages, assistantMsg)
			stream.bridgeToolCalls(susp.outbound(toolBridgeKey(h.gateway), time.Now()))
			stream.finishBridge(usage, meta)
			return FinishToolCalls, usage, translator.telemetry()
		}
		if strings.TrimSpace(text) == "" {
			text = "No answer could be produced for this question."
			translator.content(text)
		}
		// Citations ride inside the text like the non-stream path: OpenAI
		// clients have no reference channel.
		if agent.Config.CitationEnabled == nil || *agent.Config.CitationEnabled {
			if len(refs) > 0 {
				citations := replaceBrandFold(renderCitations(refs))
				translator.content("\n" + citations)
				text += "\n" + citations
			}
		}
		stream.finishFrame(usage, meta)
	}

	finalizeGatewayMessage(context.WithoutCancel(ctx), h.messages, assistantMsg, text, refs)
	return reason, usage, translator.telemetry()
}

// timeoutReason classifies a runCtx cancellation: a cancelled request
// context means the client hung up, otherwise the turn budget ran out.
func timeoutReason(requestCtx context.Context, gateway *config.GatewayConfig) string {
	if requestCtx.Err() != nil && gateway.EffectiveCancelOnDisconnect() {
		return "disconnect"
	}
	return "timeout"
}

// firstLine trims a progress/tool text to its first line so status frames
// stay single-line.
func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	const maxStatusRunes = 120
	if runes := []rune(s); len(runes) > maxStatusRunes {
		s = string(runes[:maxStatusRunes]) + "…"
	}
	return s
}

// summarizeToolOutput condenses a tool result to a short status fragment.
func summarizeToolOutput(output string) string {
	output = strings.TrimSpace(output)
	if output == "" {
		return "完成"
	}
	return firstLine(output)
}
