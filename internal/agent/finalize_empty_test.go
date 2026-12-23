package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestMaxIterationsRetriesEmptyFinalSynthesis(t *testing.T) {
	for _, content := range []string{"", " \n\t", "<think>internal reasoning only</think>"} {
		t.Run(content, func(t *testing.T) {
			model := &finalSynthesisChat{}
			calls := 0
			var notices []string
			model.synthesize = func(
				_ context.Context, _ []chat.Message, opts *chat.ChatOptions,
			) (<-chan types.StreamResponse, error) {
				calls++
				notices = append(notices, opts.RuntimeNotice)
				if calls == 1 {
					return finalSynthesisChunks(types.StreamResponse{
						ResponseType: types.ResponseTypeAnswer, Content: content, FinishReason: "stop", Done: true,
					}), nil
				}
				return finalSynthesisChunks(types.StreamResponse{
					ResponseType: types.ResponseTypeAnswer, Content: "Recovered final answer.",
					FinishReason: "stop", Done: true,
				}), nil
			}
			engine := newTestEngine(t, model, withMaxIterations(1))
			done := 0
			var streamed strings.Builder
			engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
				data := evt.Data.(event.AgentFinalAnswerData)
				if data.Done {
					done++
				}
				streamed.WriteString(data.Content)
				return nil
			})
			state := &types.AgentState{CurrentRound: 1, RoundSteps: []types.AgentStep{{Thought: "Collected evidence"}}}
			_, err := engine.executeLoop(t.Context(), state, "Summarize", emptyMessages(), nil, "session", "message")
			require.NoError(t, err)
			require.Equal(t, 2, calls, "an empty final synthesis must be retried once before failing")
			require.Contains(t, notices[1], `"type":"empty_response_retry"`)
			require.Equal(t, "Recovered final answer.", state.FinalAnswer)
			require.True(t, state.IsComplete)
			require.Equal(t, 1, done, "only the recovered answer may close the stream")
			require.Equal(t, "Recovered final answer.", streamed.String())
		})
	}
}

func TestMaxIterationsEmptyFinalSynthesisFallsBack(t *testing.T) {
	model := &finalSynthesisChat{}
	calls := 0
	model.synthesize = func(
		context.Context, []chat.Message, *chat.ChatOptions,
	) (<-chan types.StreamResponse, error) {
		calls++
		return finalSynthesisChunks(types.StreamResponse{
			ResponseType: types.ResponseTypeAnswer, Content: "", FinishReason: "stop", Done: true,
		}), nil
	}
	engine := newTestEngine(t, model, withMaxIterations(1))
	var contents []string
	done := 0
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		data := evt.Data.(event.AgentFinalAnswerData)
		if data.Done {
			done++
		} else if data.Content != "" {
			contents = append(contents, data.Content)
		}
		return nil
	})
	state := &types.AgentState{CurrentRound: 1, RoundSteps: []types.AgentStep{{Thought: "Collected evidence"}}}
	_, err := engine.executeLoop(t.Context(), state, "Summarize", emptyMessages(), nil, "session", "message")
	require.NoError(t, err, "retries exhausted must close with a visible fallback, not fail the turn")
	require.Equal(t, 1+maxEmptyResponseRetries, calls)
	require.True(t, state.IsComplete)
	require.Equal(t, stalledAnswerFallback, state.FinalAnswer)
	require.Equal(t, 1, done, "fallback must emit exactly one terminal answer event")
	require.Equal(t, stalledAnswerFallback, strings.Join(contents, ""))
}
