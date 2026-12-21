package cliproxy

import (
	"context"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestClaudeOAuthRegistrationAddsClaudeCodeModelsAndStaticWins(t *testing.T) {
	oldModels := claudeCodeModels
	claudeCodeModels = func() []*ModelInfo {
		return []*ModelInfo{
			{ID: "claude-opus-5-6", Object: "model", OwnedBy: "anthropic", Type: "claude", DisplayName: "Claude Opus 5.6",
				Thinking: &registry.ThinkingSupport{DynamicAllowed: true, Levels: []string{"low", "max"}}},
			{ID: "claude-opus-5-5", Object: "model", OwnedBy: "anthropic", Type: "claude", DisplayName: "Catalog Copy", ContextLength: 5},
		}
	}
	t.Cleanup(func() { claudeCodeModels = oldModels })

	manager := coreauth.NewManager(nil, nil, nil)
	oauth := &coreauth.Auth{ID: "claude-code-models-oauth", Provider: "claude",
		Metadata: map[string]any{"type": "claude", "access_token": "token", "refresh_token": "refresh"}}
	apiKey := &coreauth.Auth{ID: "claude-code-models-apikey", Provider: "claude",
		Attributes: map[string]string{"api_key": "sk-test"}}
	for _, auth := range []*coreauth.Auth{oauth, apiKey} {
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("register %s: %v", auth.ID, errRegister)
		}
		authID := auth.ID
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(authID) })
	}
	service := &Service{cfg: &config.Config{}, coreManager: manager}
	service.registerModelsForAuth(context.Background(), oauth)
	service.registerModelsForAuth(context.Background(), apiKey)

	find := func(authID, modelID string) *ModelInfo {
		for _, model := range GlobalModelRegistry().GetModelsForClient(authID) {
			if model != nil && model.ID == modelID {
				return model
			}
		}
		return nil
	}
	added := find(oauth.ID, "claude-opus-5-6")
	if added == nil || added.Thinking == nil || added.Thinking.ZeroAllowed || len(added.Thinking.Levels) != 2 {
		t.Fatalf("OAuth auth claude-opus-5-6 = %+v, want the catalog model with its thinking levels", added)
	}
	if static := find(oauth.ID, "claude-opus-5-5"); static == nil || static.DisplayName == "Catalog Copy" || static.ContextLength == 5 {
		t.Fatalf("static entry must win over Claude Code's copy, got %+v", static)
	}
	if find(apiKey.ID, "claude-opus-5-6") != nil {
		t.Fatal("API-key auths keep their own model list")
	}
}
