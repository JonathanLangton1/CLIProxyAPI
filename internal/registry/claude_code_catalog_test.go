package registry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

const claudeCodeCatalogTestJSON = `{"expires_at":"2026-12-28T20:07:21Z","surfaces":{"cc":{"model_selector_config":[{"models":[
{"id":"claude-opus-5-6","name":"Opus 5.6","offered_on":["first_party","bedrock"],
 "runtime":{"max_input_tokens":1000000,"max_output_tokens":128000,"effort_levels":["low","medium","high","xhigh","max","turbo"],
  "capabilities":["adaptive_thinking","rejects_disabled_thinking","mm_images","web_search"]}},
{"id":"claude-haiku-old","name":"Claude Haiku Old","offered_on":["first_party"],"runtime":{"max_input_tokens":200000,"max_output_tokens":8192}},
{"id":"claude-bedrock-only","name":"Bedrock Only","offered_on":["bedrock"],"runtime":{"effort_levels":["low"]}},
{"name":"No ID","offered_on":["first_party"],"runtime":{"effort_levels":["low"]}}
]}]}}}`

func TestClaudeCodeCatalogAddsFirstPartyModelsAndKeepsThemWhenReadFails(t *testing.T) {
	var fail atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("x-api-key") != "" {
			t.Errorf("catalog read must carry no credentials")
		}
		if fail.Load() {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(claudeCodeCatalogTestJSON))
	}))
	defer server.Close()

	oldURL := claudeCodeCatalogURL
	claudeCodeCatalogURL = server.URL
	claudeCodeCatalog.Lock()
	oldModels := claudeCodeCatalog.models
	claudeCodeCatalog.models = nil
	claudeCodeCatalog.Unlock()
	t.Cleanup(func() {
		claudeCodeCatalogURL = oldURL
		claudeCodeCatalog.Lock()
		claudeCodeCatalog.models = oldModels
		claudeCodeCatalog.Unlock()
	})

	if errRefresh := refreshClaudeCodeCatalog(context.Background()); errRefresh != nil {
		t.Fatalf("refresh: %v", errRefresh)
	}
	models := GetClaudeCodeModels()
	if len(models) != 2 || models[0].ID != "claude-opus-5-6" || models[1].ID != "claude-haiku-old" {
		t.Fatalf("models = %+v, want only the two first-party models with IDs", models)
	}
	opus := models[0]
	if opus.DisplayName != "Claude Opus 5.6" || opus.ContextLength != 1000000 || opus.MaxCompletionTokens != 128000 {
		t.Fatalf("claude-opus-5-6 name/limits = %q/%d/%d", opus.DisplayName, opus.ContextLength, opus.MaxCompletionTokens)
	}
	if opus.Thinking == nil || !opus.Thinking.DynamicAllowed || opus.Thinking.ZeroAllowed || opus.Thinking.DisableType != "" || len(opus.Thinking.Levels) != 5 {
		t.Fatalf("claude-opus-5-6 thinking = %+v, want five known levels, adaptive, never disabled", opus.Thinking)
	}
	if len(opus.SupportedInputModalities) != 2 || opus.NativeCapabilities == nil || opus.NativeCapabilities.WebSearch == nil || !*opus.NativeCapabilities.WebSearch {
		t.Fatalf("claude-opus-5-6 images/web search = %v/%+v", opus.SupportedInputModalities, opus.NativeCapabilities)
	}
	if old := models[1]; old.Thinking != nil || old.DisplayName != "Claude Haiku Old" {
		t.Fatalf("model without effort levels = %+v, want no thinking block", old)
	}

	fail.Store(true)
	if errRefresh := refreshClaudeCodeCatalog(context.Background()); errRefresh == nil {
		t.Fatal("refresh should report the failed read")
	}
	if kept := GetClaudeCodeModels(); len(kept) != 2 {
		t.Fatalf("a failed read dropped models: %+v", kept)
	}
}
