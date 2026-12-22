package openai_compat

// M2-3 session continuation tests: derived (user, agent) thread reuse,
// explicit X-WeKnora-Session-ID handling, 404 on bad explicit IDs, 409
// session_busy, and last-user-message-only rendering on continued turns.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// threadSession builds a gateway-kind session owned by owner and bound to agent.
func threadSession(id, owner, agentID string, updated time.Time) *types.Session {
	return &types.Session{
		ID:        id,
		TenantID:  42,
		Kind:      types.SessionKindGateway,
		UserID:    owner,
		UpdatedAt: updated,
		LastRequestState: &types.SessionLastRequestState{
			AgentID: agentID, AgentEnabled: true,
		},
	}
}

func (f *fakeGatewaySessions) FindGatewayThreadSession(
	_ context.Context, tenantID uint64, ownerUserID, agentID string, activeAfter time.Time,
) (*types.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := f.thread
	if t == nil || t.TenantID != tenantID || t.UserID != ownerUserID ||
		t.LastRequestState == nil || t.LastRequestState.AgentID != agentID {
		return nil, nil
	}
	if t.UpdatedAt.Before(activeAfter) {
		return nil, nil
	}
	out := *t
	return &out, nil
}

func (f *fakeGatewaySessions) TouchGatewaySession(_ context.Context, sessionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.touched = append(f.touched, sessionID)
	return nil
}

func (f *fakeGatewaySessions) GetSessionByID(_ context.Context, tenantID uint64, id string) (*types.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.thread != nil && f.thread.ID == id && f.thread.TenantID == tenantID {
		out := *f.thread
		return &out, nil
	}
	return nil, nil
}

// serveContinuation posts a completion with an optional explicit session header.
func serveContinuation(
	t *testing.T, sessions *fakeGatewaySessions, userID, sessionHeader, body string,
) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	handler := NewGatewayHandler(
		&fakeAgentService{agents: []*types.CustomAgent{
			gatewayAgent("agt-1", "Doc QA", types.GatewayScopeTenant, "u1"),
		}},
		sessions, &fakeGatewayMessages{}, nil, nil, nil, nil, nil, nil)
	router.POST("/v1/chat/completions", func(c *gin.Context) {
		ctx := c.Request.Context()
		if userID != "" {
			ctx = context.WithValue(ctx, types.UserIDContextKey, userID)
		}
		ctx = context.WithValue(ctx, types.TenantIDContextKey, uint64(42))
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}, handler.ChatCompletions)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if sessionHeader != "" {
		req.Header.Set(SessionIDHeader, sessionHeader)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func twoTurnBody() string {
	return `{"model":"Doc QA","messages":[` +
		`{"role":"user","content":"first question"},` +
		`{"role":"assistant","content":"first answer"},` +
		`{"role":"user","content":"second question"}]}`
}

func TestGatewayContinuationDerivedThread(t *testing.T) {
	sessions := &fakeGatewaySessions{script: answerScript}

	// Turn 1: no thread yet → fresh session, full history render.
	rec := serveContinuation(t, sessions, "user-1", "", twoTurnBody())
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sessions.mu.Lock()
	qa1 := sessions.qaRequests[len(sessions.qaRequests)-1]
	created := sessions.created
	sessions.mu.Unlock()
	require.NotNil(t, created.LastRequestState, "fresh gateway sessions pin their agent (M2-3)")
	require.Equal(t, "agt-1", created.LastRequestState.AgentID)
	require.Contains(t, qa1.Query, "first question", "stateless turns fold the whole history")
	require.Contains(t, qa1.Query, "second question")

	// Turn 2: thread exists → same session, only the newest user message.
	sessions.mu.Lock()
	sessions.thread = threadSession(created.ID, "user-1", "agt-1", time.Now())
	sessions.mu.Unlock()
	rec = serveContinuation(t, sessions, "user-1", "", twoTurnBody())
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sessions.mu.Lock()
	qa2 := sessions.qaRequests[len(sessions.qaRequests)-1]
	touched := append([]string(nil), sessions.touched...)
	sessions.mu.Unlock()
	require.Equal(t, created.ID, qa2.Session.ID, "derived identity reuses the thread")
	require.True(t, strings.HasSuffix(strings.TrimSpace(qa2.Query), "second question"),
		"continued turns render only the newest user message: %q", qa2.Query)
	require.NotContains(t, qa2.Query, "first question")
	require.Contains(t, touched, created.ID, "continued threads slide their retention window")
}

// TestGatewayContinuationKeepsClientTools pins the M3-1 continuation
// contract: trimming a continued turn to its newest user message must not
// drop the request-level client tool definitions, otherwise follow-up turns
// lose the bridge and the agent cannot use the caller's tools (e.g. shell /
// file access in a harness) even though the first turn had them.
func TestGatewayContinuationKeepsClientTools(t *testing.T) {
	agent := gatewayAgentWithPolicy("agt-1", "")
	sessions := &fakeGatewaySessions{script: answerScript}
	sessions.thread = threadSession("sess-live", "user-1", "agt-1", time.Now())
	fakes := completionsFakes{
		agents:   &fakeAgentService{agents: []*types.CustomAgent{agent}},
		sessions: sessions,
		messages: &fakeGatewayMessages{},
	}
	body := `{"model":"agt-1","stream":false,` +
		`"tools":[{"type":"function","function":{"name":"bash","description":"Run a shell command","parameters":{"type":"object"}}}],` +
		`"messages":[{"role":"user","content":"first"},` +
		`{"role":"assistant","content":"answer"},` +
		`{"role":"user","content":"follow-up"}]}`
	rec := serveCompletions(t, fakes, body, "user-1")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	sessions.mu.Lock()
	require.NotEmpty(t, sessions.qaRequests)
	qa := sessions.qaRequests[len(sessions.qaRequests)-1]
	sessions.mu.Unlock()
	require.Equal(t, "sess-live", qa.Session.ID)
	require.Contains(t, qa.Query, "follow-up")
	require.Len(t, qa.ClientTools, 1, "continued turns must keep the caller's bridge tools")
	assert.Equal(t, "bash", qa.ClientTools[0].Name)
	assert.True(t, qa.Suspendable, "a continued turn with client tools still parks on client-tool calls")
}

func TestGatewayContinuationExplicitHeader(t *testing.T) {
	sessions := &fakeGatewaySessions{script: answerScript}
	sessions.mu.Lock()
	sessions.thread = threadSession("sess-live", "user-1", "agt-1", time.Now())
	sessions.mu.Unlock()

	// Explicit header + matching agent → reuse.
	rec := serveContinuation(t, sessions, "user-1", "sess-live", `{"model":"Doc QA","messages":[{"role":"user","content":"hi"}]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sessions.mu.Lock()
	qa := sessions.qaRequests[len(sessions.qaRequests)-1]
	sessions.mu.Unlock()
	require.Equal(t, "sess-live", qa.Session.ID)

	// Explicit `new` → fresh session even though a thread exists.
	rec = serveContinuation(t, sessions, "user-1", "new", `{"model":"Doc QA","messages":[{"role":"user","content":"hi"}]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sessions.mu.Lock()
	qa = sessions.qaRequests[len(sessions.qaRequests)-1]
	sessions.mu.Unlock()
	require.Equal(t, "sess-1", qa.Session.ID, "X-WeKnora-Session-ID: new forces a fresh session")

	// Unknown ID → 404 session_not_found.
	rec = serveContinuation(t, sessions, "user-1", "sess-nope", `{"model":"Doc QA","messages":[{"role":"user","content":"hi"}]}`)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "session_not_found")

	// Session bound to another agent → 404 (no cross-agent history bleed).
	sessions.mu.Lock()
	sessions.thread = threadSession("sess-live", "user-1", "agt-other", time.Now())
	sessions.mu.Unlock()
	rec = serveContinuation(t, sessions, "user-1", "sess-live", `{"model":"Doc QA","messages":[{"role":"user","content":"hi"}]}`)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}

// gatewayTestConfig returns a gateway section for handler tests; wait is the
// session-turn queue budget (0 = legacy fail-fast 409).
func TestGatewayContinuationStoreFalseSkipsDerivedThread(t *testing.T) {
	sessions := &fakeGatewaySessions{script: answerScript}
	sessions.mu.Lock()
	sessions.thread = threadSession("sess-live", "user-1", "agt-1", time.Now())
	sessions.mu.Unlock()

	// store=false with a live derived thread → fresh session: the turn must
	// not queue behind (or hijack) the conversation thread.
	rec := serveContinuation(t, sessions, "user-1", "",
		`{"model":"Doc QA","store":false,"messages":[{"role":"user","content":"title me"}]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sessions.mu.Lock()
	qa := sessions.qaRequests[len(sessions.qaRequests)-1]
	created := sessions.created
	touched := append([]string(nil), sessions.touched...)
	sessions.mu.Unlock()
	require.Equal(t, "sess-1", qa.Session.ID, "store=false turns never join the derived thread")
	require.NotNil(t, created.LastRequestState)
	require.True(t, created.LastRequestState.Stateless,
		"stateless sessions carry the audit marker excluded from thread lookups")
	require.NotContains(t, touched, "sess-live", "stateless turns do not slide the thread window")
	require.Contains(t, qa.Query, "title me", "fresh turns fold the whole history")

	// An explicit session header still wins over store=false.
	sessions.mu.Lock()
	sessions.created = nil
	sessions.touched = nil
	sessions.mu.Unlock()
	rec = serveContinuation(t, sessions, "user-1", "sess-live",
		`{"model":"Doc QA","store":false,"messages":[{"role":"user","content":"pinned"}]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sessions.mu.Lock()
	qa = sessions.qaRequests[len(sessions.qaRequests)-1]
	touched = append([]string(nil), sessions.touched...)
	sessions.mu.Unlock()
	require.Equal(t, "sess-live", qa.Session.ID, "explicit X-WeKnora-Session-ID overrides store=false")
	require.Contains(t, touched, "sess-live", "explicit continues slide the retention window")
}

func gatewayTestConfig(wait time.Duration) *config.GatewayConfig {
	return &config.GatewayConfig{TurnWaitTimeout: &wait}
}

func TestGatewayContinuationSessionBusy409(t *testing.T) {
	sessions := &fakeGatewaySessions{script: answerScript}
	handler := NewGatewayHandler(
		&fakeAgentService{agents: []*types.CustomAgent{
			gatewayAgent("agt-1", "Doc QA", types.GatewayScopeTenant, "u1"),
		}},
		sessions, &fakeGatewayMessages{}, nil, nil, nil, nil, nil, nil)
	// Zero turn-wait keeps the legacy fail-fast 409 in this test; the
	// queuing behavior has its own test below.
	handler.gateway = gatewayTestConfig(0)
	sessions.mu.Lock()
	sessions.thread = threadSession("sess-live", "user-1", "agt-1", time.Now())
	sessions.mu.Unlock()

	// Serve through THIS handler instance so the pre-held lock is visible.
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/v1/chat/completions", func(c *gin.Context) {
		ctx := context.WithValue(c.Request.Context(), types.UserIDContextKey, "user-1")
		ctx = context.WithValue(ctx, types.TenantIDContextKey, uint64(42))
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}, handler.ChatCompletions)

	require.True(t, handler.turnLocks.tryAcquire("sess-live"), "test pre-holds the session turn")

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"Doc QA","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(SessionIDHeader, "sess-live")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "session_busy")
	require.NotContains(t, rec.Body.String(), "user field",
		"the OpenAI user field does not scope threads; suggesting it misleads clients")

	// Releasing unblocks the next turn.
	handler.turnLocks.release("sess-live")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"Doc QA","messages":[{"role":"user","content":"hi"}]}`)))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestGatewayContinuationSessionBusyWaitsForLiveTurn(t *testing.T) {
	sessions := &fakeGatewaySessions{script: answerScript}
	handler := NewGatewayHandler(
		&fakeAgentService{agents: []*types.CustomAgent{
			gatewayAgent("agt-1", "Doc QA", types.GatewayScopeTenant, "u1"),
		}},
		sessions, &fakeGatewayMessages{}, nil, nil, nil, nil, nil, nil)
	// A short queue budget: the request must succeed once the live turn
	// releases instead of answering 409 at the turn boundary.
	handler.gateway = gatewayTestConfig(5 * time.Second)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/v1/chat/completions", func(c *gin.Context) {
		ctx := context.WithValue(c.Request.Context(), types.UserIDContextKey, "user-1")
		ctx = context.WithValue(ctx, types.TenantIDContextKey, uint64(42))
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}, handler.ChatCompletions)

	require.True(t, handler.turnLocks.tryAcquire("sess-live"), "test pre-holds the session turn")

	type served struct {
		rec *httptest.ResponseRecorder
	}
	done := make(chan served, 1)
	go func() {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"Doc QA","messages":[{"role":"user","content":"hi"}]}`)))
		done <- served{rec}
	}()

	// Give the request time to reach the queue, then release like the
	// previous turn's handler would at return.
	time.Sleep(100 * time.Millisecond)
	handler.turnLocks.release("sess-live")

	select {
	case out := <-done:
		require.Equal(t, http.StatusOK, out.rec.Code, out.rec.Body.String())
	case <-time.After(10 * time.Second):
		t.Fatal("queued request never completed after the live turn released")
	}
}

func TestSessionTurnLocksBoundedWait(t *testing.T) {
	locks := newSessionTurnLocks()
	require.True(t, locks.tryAcquire("s"))
	require.False(t, locks.tryAcquire("s"), "held session refuses a fail-fast take")

	// Bounded wait times out while the holder stays put.
	ctx := context.Background()
	require.False(t, locks.acquire(ctx, "s", 30*time.Millisecond))

	// Cancellation aborts the wait before the budget elapses.
	cancelCtx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()
	require.False(t, locks.acquire(cancelCtx, "s", 30*time.Second))

	// Release lets the next acquire (any mode) win.
	locks.release("s")
	require.True(t, locks.acquire(ctx, "s", time.Second))
	// Double release is a no-op and must not panic on the closed channel.
	locks.release("s")
	locks.release("s")
	locks.release("s")
}

func TestGatewayContinuationAnonymousStaysStateless(t *testing.T) {
	sessions := &fakeGatewaySessions{script: answerScript}
	// No user principal, no key → no derivable thread; always fresh.
	rec := serveContinuation(t, sessions, "", "", twoTurnBody())
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sessions.mu.Lock()
	qa := sessions.qaRequests[len(sessions.qaRequests)-1]
	sessions.mu.Unlock()
	require.Contains(t, qa.Query, "first question", "anonymous turns fold full history")
}
