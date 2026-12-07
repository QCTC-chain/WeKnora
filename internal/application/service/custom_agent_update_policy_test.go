package service

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
)

// TestUpdateAgentPreservesGatewayToolPolicy pins the governance boundary for
// config.gateway_tool_policy: the value changes only through the audited
// publish PATCH (SetAgentPublished). The editor saves with PUT, which
// replaces the whole config; a stale editor copy (modal opened before the
// policy flipped in the publish panel) must not silently revert the policy
// the gateway serves. Incident: client_only survived 2s, then an editor PUT
// wrote the stale "none" back and republishIfStale froze it into a new
// snapshot (audit v43 -> v44, 2026-12-07).
func TestUpdateAgentPreservesGatewayToolPolicy(t *testing.T) {
	repo := &publishFakeRepo{agents: map[string]*types.CustomAgent{}}
	repo.agents["a1"] = &types.CustomAgent{
		ID:       "a1",
		Name:     "ForeSight-Rag",
		TenantID: 1,
		Config:   types.CustomAgentConfig{GatewayToolPolicy: types.GatewayToolPolicyClientOnly},
	}
	svc := publishService(repo)

	// Simulate the editor PUT: whole-config replace from a copy loaded
	// before the policy flip, so it still carries the old value.
	stale := &types.CustomAgent{
		ID:          "a1",
		Name:        "ForeSight-Rag",
		TenantID:    1,
		Description: "edited",
		Config: types.CustomAgentConfig{
			AgentMode:         types.AgentModeSmartReasoning,
			SystemPrompt:      "edited prompt",
			GatewayToolPolicy: types.GatewayToolPolicyNone,
		},
	}

	got, err := svc.UpdateAgent(publishCtx(), stale, nil)
	if err != nil {
		t.Fatalf("UpdateAgent failed: %v", err)
	}
	if got.Config.GatewayToolPolicy != types.GatewayToolPolicyClientOnly {
		t.Fatalf("gateway_tool_policy = %q, want stored client_only preserved", got.Config.GatewayToolPolicy)
	}
	if repo.agents["a1"].Config.GatewayToolPolicy != types.GatewayToolPolicyClientOnly {
		t.Fatalf("persisted gateway_tool_policy = %q, want client_only", repo.agents["a1"].Config.GatewayToolPolicy)
	}
	// Only the governance field is guarded; regular edits still land.
	if got.Config.SystemPrompt != "edited prompt" {
		t.Fatalf("system_prompt = %q, want the edited value", got.Config.SystemPrompt)
	}
}
