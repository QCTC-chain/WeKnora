package openai_compat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/agent"
	"github.com/Tencent/WeKnora/internal/agent/hitl"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestChatCompletionsBridgeResumeLargeToolResult reproduces the dsh web docx
// upload failure: a client tool result larger than MaxExternalToolResultRunes
// must be clamped and resumed instead of rejected with 400.
func TestChatCompletionsBridgeResumeLargeToolResult(t *testing.T) {
	ctx := context.Background()
	tenant := uint64(42)
	broker := hitl.NewBroker(nil, nil)
	broker.RegisterKind(types.AgentPromptKindExternalToolCall, types.ValidateExternalToolCallResponse)

	now := time.Now()
	expiry := now.Add(time.Hour)
	promptReq, err := json.Marshal(types.ExternalToolCallPromptRequest{Calls: []types.ExternalToolCallSpec{{
		CallID: "call-b", Name: "read_file", WireName: "read_file", Arguments: `{"path":"/upload.docx"}`,
	}}})
	require.NoError(t, err)
	prompt := &types.AgentPrompt{
		ID: "p-ext", TenantID: tenant, SessionID: "sess-x", AssistantMessageID: "assistant-1",
		Kind: types.AgentPromptKindExternalToolCall, Suspendable: true,
		Request: promptReq, Status: types.AgentPromptSuspended, ExpiresAt: &expiry,
	}
	require.NoError(t, broker.Store().Create(ctx, prompt))

	rreq := types.ResumableAgentRequest{
		Query: "read it",
		ClientTools: []types.ClientToolSpec{{
			Name: "read_file", Description: "Reads a file",
			Parameters: json.RawMessage(`{"type":"object"}`),
		}},
	}
	rreqJSON, err := json.Marshal(rreq)
	require.NoError(t, err)
	snapshot, err := json.Marshal(agent.RunSnapshot{
		Version: agent.RunSnapshotVersion, Request: rreqJSON, Query: "read it",
	})
	require.NoError(t, err)
	require.NoError(t, broker.Suspensions().Save(ctx, &types.AgentRunSuspension{
		AssistantMessageID: "assistant-1", TenantID: tenant, SessionID: "sess-x",
		PromptID: "p-ext", SnapshotVersion: agent.RunSnapshotVersion, Snapshot: snapshot,
	}))

	sessions := &fakeGatewaySessions{script: answerScript}
	sessions.existing = &types.Session{
		ID: "sess-x", TenantID: tenant, Kind: types.SessionKindGateway,
		LastRequestState: &types.SessionLastRequestState{AgentID: "agt-1"},
	}
	messages := &fakeGatewayMessages{}
	messages.created = append(messages.created, &types.Message{
		ID: "assistant-1", SessionID: "sess-x", Role: "assistant",
		RunState: types.MessageRunStateAwaitingInput,
	})

	agents := &fakeAgentService{agents: []*types.CustomAgent{gatewayAgentWithPolicy("agt-1", "")}}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	handler := NewGatewayHandler(agents, sessions, messages, nil, nil, nil, nil, broker, testGatewayCfg)
	router.POST("/v1/chat/completions", func(c *gin.Context) {
		c.Request = c.Request.WithContext(
			context.WithValue(c.Request.Context(), types.TenantIDContextKey, tenant))
		c.Next()
	}, handler.ChatCompletions)

	wire := encodeBridgeCallID(toolBridgeKey(handler.gateway), "p-ext", "call-b", &expiry, now)
	large := strings.Repeat("文", types.MaxExternalToolResultRunes+500)
	bodyJSON, err := json.Marshal(map[string]any{
		"model":  "agt-1",
		"stream": false,
		"messages": []map[string]any{
			{"role": "user", "content": "read it"},
			{"role": "tool", "tool_call_id": wire, "content": large},
		},
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(bodyJSON)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp ChatCompletionResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotEmpty(t, resp.Choices)
	assert.Equal(t, FinishStop, resp.Choices[0].FinishReason)

	resolved, err := broker.Store().Get(ctx, "p-ext")
	require.NoError(t, err)
	require.NotNil(t, resolved)
	assert.Equal(t, types.AgentPromptAnswered, resolved.Status)
	var stored types.ExternalToolCallPromptResponse
	require.NoError(t, json.Unmarshal(resolved.Response, &stored))
	require.Len(t, stored.Results, 1)
	assert.LessOrEqual(t, len([]rune(stored.Results[0].Content)), types.MaxExternalToolResultRunes)
}
