package cliproxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// claudeLiveTestExecutor sends HTTP requests to the fake Anthropic server.
type claudeLiveTestExecutor struct{}

func (claudeLiveTestExecutor) Identifier() string { return "claude" }

func (claudeLiveTestExecutor) Execute(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("not used")
}

func (claudeLiveTestExecutor) ExecuteStream(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, errors.New("not used")
}

func (claudeLiveTestExecutor) Refresh(context.Context, *coreauth.Auth) (*coreauth.Auth, error) {
	return nil, errors.New("not used")
}

func (claudeLiveTestExecutor) CountTokens(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("not used")
}

func (claudeLiveTestExecutor) HttpRequest(_ context.Context, _ *coreauth.Auth, req *http.Request) (*http.Response, error) {
	return http.DefaultClient.Do(req)
}

const claudeLiveTestModels = `{"data":[
{"id":"claude-opus-5-6","display_name":"Claude Opus 5.6","created_at":"2026-12-21T00:00:00Z","max_input_tokens":1000000,"max_tokens":128000,
 "capabilities":{"image_input":{"supported":true},"server_tools":{"supported":true,"web_search":{"supported":true}},
  "effort":{"supported":true,"low":{"supported":true},"medium":{"supported":true},"high":{"supported":true},"xhigh":{"supported":true},"max":{"supported":true}},
  "thinking":{"supported":true,"types":{"enabled":{"supported":false},"adaptive":{"supported":true},"disabled":{"supported":false},"between_tools":{"supported":false}}}}},
{"id":"claude-sonnet-5-6","display_name":"Claude Sonnet 5.6","created_at":"2026-12-21T00:00:00Z","max_input_tokens":1000000,"max_tokens":128000,
 "capabilities":{"effort":{"supported":true,"low":{"supported":true},"high":{"supported":true}},
  "thinking":{"supported":true,"types":{"adaptive":{"supported":true},"disabled":{"supported":false},"between_tools":{"supported":true}}}}},
{"id":"claude-opus-5-5","display_name":"Live Opus 5.5","max_input_tokens":5,"max_tokens":5}
],"has_more":false,"last_id":"claude-opus-5-5"}`

func newClaudeLiveTestService(t *testing.T, serverURL string) (*Service, *coreauth.Auth) {
	t.Helper()
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(claudeLiveTestExecutor{})
	auth := &coreauth.Auth{
		ID:         "claude-live-test-" + t.Name(),
		Provider:   "claude",
		Attributes: map[string]string{"base_url": serverURL},
		Metadata:   map[string]any{"type": "claude", "access_token": "test-token", "refresh_token": "test-refresh"},
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })
	return &Service{cfg: &config.Config{}, coreManager: manager}, auth
}

func registeredClaudeModel(t *testing.T, authID, modelID string) *ModelInfo {
	t.Helper()
	for _, model := range GlobalModelRegistry().GetModelsForClient(authID) {
		if model != nil && model.ID == modelID {
			return model
		}
	}
	return nil
}

func TestClaudeLiveModelsAddNewModelsAndKeepThemWhenFetchFails(t *testing.T) {
	var fail atomic.Bool
	var gotBeta atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBeta.Store(r.Header.Get("Anthropic-Beta"))
		if fail.Load() {
			http.Error(w, "upstream down", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(claudeLiveTestModels))
	}))
	defer server.Close()

	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	claudeLiveModelsNow = func() time.Time { return now }
	t.Cleanup(func() { claudeLiveModelsNow = time.Now })

	service, auth := newClaudeLiveTestService(t, server.URL)
	ctx := context.Background()
	service.registerModelsForAuth(ctx, auth)
	if registeredClaudeModel(t, auth.ID, "claude-opus-5-5") == nil {
		t.Fatal("catalog models must be registered before discovery")
	}
	if registeredClaudeModel(t, auth.ID, "claude-opus-5-6") != nil {
		t.Fatal("claude-opus-5-6 registered before discovery ran")
	}

	if !service.claudeLiveModelsDue(auth.ID) || !service.refreshClaudeLiveModels(ctx, auth.ID) {
		t.Fatal("first discovery should run and report a change")
	}
	if beta, _ := gotBeta.Load().(string); beta != "oauth-2025-04-20" {
		t.Fatalf("Anthropic-Beta = %q, want oauth-2025-04-20", beta)
	}
	service.registerModelsForAuth(ctx, auth)

	opus := registeredClaudeModel(t, auth.ID, "claude-opus-5-6")
	if opus == nil || opus.Thinking == nil {
		t.Fatalf("claude-opus-5-6 missing or without thinking: %+v", opus)
	}
	if opus.Thinking.ZeroAllowed || !opus.Thinking.DynamicAllowed || len(opus.Thinking.Levels) != 5 || opus.Thinking.Levels[4] != "max" {
		t.Fatalf("claude-opus-5-6 thinking = %+v", opus.Thinking)
	}
	if opus.ContextLength != 1000000 || opus.MaxCompletionTokens != 128000 || opus.DisplayName != "Claude Opus 5.6" {
		t.Fatalf("claude-opus-5-6 limits/name = %d/%d/%q", opus.ContextLength, opus.MaxCompletionTokens, opus.DisplayName)
	}
	if info := registry.LookupModelInfo("claude-opus-5-6", "claude"); info == nil || info.Thinking == nil {
		t.Fatal("thinking lookup must see the discovered model")
	}
	sonnet := registeredClaudeModel(t, auth.ID, "claude-sonnet-5-6")
	if sonnet == nil || sonnet.Thinking == nil || !sonnet.Thinking.ZeroAllowed || sonnet.Thinking.DisableType != "between_tools" {
		t.Fatalf("claude-sonnet-5-6 thinking = %+v", sonnet)
	}
	if static := registeredClaudeModel(t, auth.ID, "claude-opus-5-5"); static == nil || static.DisplayName == "Live Opus 5.5" || static.ContextLength == 5 {
		t.Fatalf("catalog entry must win over the live entry, got %+v", static)
	}

	// Inside the refresh interval nothing is fetched again.
	if service.claudeLiveModelsDue(auth.ID) {
		t.Fatal("discovery should not repeat inside the refresh interval")
	}

	// A failed refresh keeps every model, then backs off.
	now = now.Add(claudeLiveModelsInterval)
	fail.Store(true)
	if !service.claudeLiveModelsDue(auth.ID) {
		t.Fatal("discovery should be due after the refresh interval")
	}
	if service.refreshClaudeLiveModels(ctx, auth.ID) {
		t.Fatal("a failed fetch must not report a change")
	}
	service.registerModelsForAuth(ctx, auth)
	for _, id := range []string{"claude-opus-5-6", "claude-sonnet-5-6", "claude-opus-5-5"} {
		if registeredClaudeModel(t, auth.ID, id) == nil {
			t.Fatalf("%s dropped after a failed fetch", id)
		}
	}
	if service.claudeLiveModelsDue(auth.ID) {
		t.Fatal("a failed fetch should back off before retrying")
	}
	now = now.Add(claudeLiveModelsRetry)
	if !service.claudeLiveModelsDue(auth.ID) {
		t.Fatal("discovery should retry after the backoff")
	}
}
