package cliproxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// Claude OAuth accounts learn new models from Anthropic's own /v1/models list,
// so a model Anthropic releases routes before the shared catalog lists it.
// Catalog entries keep winning for models both sources know.
const (
	claudeLiveModelsInterval     = registry.ModelsRefreshInterval
	claudeLiveModelsRetry        = 15 * time.Minute
	claudeLiveModelsScanInterval = 15 * time.Minute
	claudeLiveModelsMaxBytes     = 4 << 20
	claudeLiveModelsMaxPages     = 20
	claudeLiveModelsDefaultBase  = "https://api.anthropic.com"
)

var claudeLiveModelsNow = time.Now

type claudeLiveModelsEntry struct {
	models    []claudeLiveModel
	fetchedAt time.Time
	failedAt  time.Time
	pending   bool
}

type claudeLiveModelsState struct {
	mu      sync.Mutex
	entries map[string]*claudeLiveModelsEntry
}

// claudeLiveModelsEligible reports whether an auth's model list may come from
// Anthropic. Configured claude-api-key entries with explicit models keep
// their configured list.
func claudeLiveModelsEligible(a *coreauth.Auth, configuredModels bool) bool {
	if a == nil || a.Disabled || configuredModels {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(a.Provider), "claude") && a.AuthKind() == coreauth.AuthKindOAuth
}

// claudeLiveModelsFor builds fresh model entries from the list last
// discovered for an auth, so callers may change them freely.
func (s *Service) claudeLiveModelsFor(authID string) []*ModelInfo {
	if s == nil {
		return nil
	}
	s.claudeLive.mu.Lock()
	defer s.claudeLive.mu.Unlock()
	entry := s.claudeLive.entries[authID]
	if entry == nil {
		return nil
	}
	out := make([]*ModelInfo, 0, len(entry.models))
	for _, live := range entry.models {
		if model := claudeLiveModelInfo(live); model != nil {
			out = append(out, model)
		}
	}
	return out
}

// claudeLiveModelsDue claims a discovery slot for an auth when its list is
// stale and no fetch is running or backing off.
func (s *Service) claudeLiveModelsDue(authID string) bool {
	now := claudeLiveModelsNow()
	s.claudeLive.mu.Lock()
	defer s.claudeLive.mu.Unlock()
	if s.claudeLive.entries == nil {
		s.claudeLive.entries = make(map[string]*claudeLiveModelsEntry)
	}
	entry := s.claudeLive.entries[authID]
	if entry == nil {
		entry = &claudeLiveModelsEntry{}
		s.claudeLive.entries[authID] = entry
	}
	if entry.pending {
		return false
	}
	if !entry.fetchedAt.IsZero() && now.Sub(entry.fetchedAt) < claudeLiveModelsInterval {
		return false
	}
	if !entry.failedAt.IsZero() && now.Sub(entry.failedAt) < claudeLiveModelsRetry {
		return false
	}
	entry.pending = true
	return true
}

// claudeLiveModelsBackgroundContext returns the running service's lifetime,
// or nil before Run starts, so discovery never outlives the service.
func (s *Service) claudeLiveModelsBackgroundContext() context.Context {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.antigravityContext
}

func (s *Service) claudeLiveModelsHomeEnabled() bool {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.cfg != nil && s.cfg.Home.Enabled
}

// scheduleClaudeLiveModels starts a background discovery for an auth when due.
// Registration never waits for it: the catalog list is published first.
func (s *Service) scheduleClaudeLiveModels(a *coreauth.Auth) {
	if s == nil || s.coreManager == nil || a == nil || a.ID == "" || s.claudeLiveModelsHomeEnabled() {
		return
	}
	ctx := s.claudeLiveModelsBackgroundContext()
	if ctx == nil || ctx.Err() != nil || !s.claudeLiveModelsDue(a.ID) {
		return
	}
	authID := a.ID
	go func() {
		changed := s.refreshClaudeLiveModels(ctx, authID)
		if !changed || ctx.Err() != nil {
			return
		}
		if latest, ok := s.coreManager.GetByID(authID); ok && latest != nil && !latest.Disabled {
			s.refreshModelRegistrationForAuthWithContext(ctx, latest, nil)
		}
	}()
}

// refreshClaudeLiveModels fetches one auth's model list and reports whether
// the set of discovered model IDs changed. A failed fetch keeps the last list.
func (s *Service) refreshClaudeLiveModels(ctx context.Context, authID string) bool {
	auth, ok := s.coreManager.GetByID(authID)
	var models []claudeLiveModel
	var errFetch error
	if !ok || auth == nil {
		errFetch = fmt.Errorf("auth no longer registered")
	} else {
		models, errFetch = s.fetchClaudeLiveModels(ctx, auth)
	}
	now := claudeLiveModelsNow()
	s.claudeLive.mu.Lock()
	defer s.claudeLive.mu.Unlock()
	entry := s.claudeLive.entries[authID]
	if entry == nil {
		entry = &claudeLiveModelsEntry{}
		s.claudeLive.entries[authID] = entry
	}
	entry.pending = false
	if errFetch != nil {
		// Warn once per failure streak; retries every backoff stay at debug.
		firstFailure := entry.failedAt.IsZero()
		entry.failedAt = now
		if ctx.Err() == nil && firstFailure {
			log.Warnf("claude model discovery failed for auth %s, keeping the last list: %v", authID, errFetch)
		} else {
			log.Debugf("claude model discovery failed for auth %s: %v", authID, errFetch)
		}
		return false
	}
	changed := !sameModelIDs(entry.models, models)
	entry.models = models
	entry.fetchedAt = now
	entry.failedAt = time.Time{}
	if changed {
		log.Infof("claude model discovery: auth %s lists %d model(s)", authID, len(models))
	}
	return changed
}

func sameModelIDs(a, b []claudeLiveModel) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]struct{}, len(a))
	for _, model := range a {
		seen[model.ID] = struct{}{}
	}
	for _, model := range b {
		if _, ok := seen[model.ID]; !ok {
			return false
		}
	}
	return true
}

// fetchClaudeLiveModels lists every model the account can use, following pages.
// The request goes through the Claude executor so it carries the same
// credentials, token refresh and transport as message traffic.
func (s *Service) fetchClaudeLiveModels(ctx context.Context, auth *coreauth.Auth) ([]claudeLiveModel, error) {
	base := claudeLiveModelsDefaultBase
	if auth.Attributes != nil {
		if custom := strings.TrimSpace(auth.Attributes["base_url"]); custom != "" {
			base = custom
		}
	}
	base = strings.TrimRight(base, "/")
	cfg := s.currentConfig()
	var out []claudeLiveModel
	afterID := ""
	for page := 0; page < claudeLiveModelsMaxPages; page++ {
		query := url.Values{"limit": []string{"1000"}}
		if afterID != "" {
			query.Set("after_id", afterID)
		}
		req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/models?"+query.Encode(), nil)
		if errReq != nil {
			return nil, errReq
		}
		helps.ApplyClaudeDefaultDeviceProfileHeaders(req, cfg)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Anthropic-Version", "2023-06-01")
		req.Header.Set("Anthropic-Beta", "oauth-2025-04-20")
		resp, errDo := s.coreManager.HttpRequest(ctx, auth, req)
		if errDo != nil {
			return nil, errDo
		}
		body, errRead := io.ReadAll(io.LimitReader(resp.Body, claudeLiveModelsMaxBytes+1))
		if errClose := resp.Body.Close(); errClose != nil {
			log.Debugf("claude model discovery: close response body: %v", errClose)
		}
		if errRead != nil {
			return nil, errRead
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("models list returned HTTP %d", resp.StatusCode)
		}
		if len(body) > claudeLiveModelsMaxBytes {
			return nil, fmt.Errorf("models list exceeds %d bytes", claudeLiveModelsMaxBytes)
		}
		models, lastID, hasMore, errParse := parseClaudeLiveModels(body)
		if errParse != nil {
			return nil, errParse
		}
		out = append(out, models...)
		if !hasMore || lastID == "" {
			return out, nil
		}
		afterID = lastID
	}
	return nil, fmt.Errorf("models list has more than %d pages", claudeLiveModelsMaxPages)
}

type claudeLiveSupport struct {
	Supported bool `json:"supported"`
}

type claudeLiveModel struct {
	ID             string `json:"id"`
	DisplayName    string `json:"display_name"`
	CreatedAt      string `json:"created_at"`
	MaxInputTokens int    `json:"max_input_tokens"`
	MaxTokens      int    `json:"max_tokens"`
	Capabilities   struct {
		ImageInput claudeLiveSupport `json:"image_input"`
		Effort     claudeLiveEffort  `json:"effort"`
		Thinking   struct {
			Supported bool `json:"supported"`
			Types     struct {
				Adaptive     claudeLiveSupport `json:"adaptive"`
				Disabled     claudeLiveSupport `json:"disabled"`
				BetweenTools claudeLiveSupport `json:"between_tools"`
			} `json:"types"`
		} `json:"thinking"`
		ServerTools struct {
			WebSearch claudeLiveSupport `json:"web_search"`
		} `json:"server_tools"`
	} `json:"capabilities"`
}

// claudeLiveEffort lists effort levels; its own "supported" field describes
// the whole capability, so levels are named rather than read as a map.
type claudeLiveEffort struct {
	Low    claudeLiveSupport `json:"low"`
	Medium claudeLiveSupport `json:"medium"`
	High   claudeLiveSupport `json:"high"`
	XHigh  claudeLiveSupport `json:"xhigh"`
	Max    claudeLiveSupport `json:"max"`
}

// levels returns the supported effort levels from lowest to highest.
func (e claudeLiveEffort) levels() []string {
	var levels []string
	for _, level := range []struct {
		name    string
		support claudeLiveSupport
	}{{"low", e.Low}, {"medium", e.Medium}, {"high", e.High}, {"xhigh", e.XHigh}, {"max", e.Max}} {
		if level.support.Supported {
			levels = append(levels, level.name)
		}
	}
	return levels
}

func parseClaudeLiveModels(body []byte) ([]claudeLiveModel, string, bool, error) {
	var page struct {
		Data    []claudeLiveModel `json:"data"`
		HasMore bool              `json:"has_more"`
		LastID  string            `json:"last_id"`
	}
	if errUnmarshal := json.Unmarshal(body, &page); errUnmarshal != nil {
		return nil, "", false, fmt.Errorf("parse models list: %w", errUnmarshal)
	}
	models := make([]claudeLiveModel, 0, len(page.Data))
	for _, live := range page.Data {
		live.ID = strings.TrimSpace(live.ID)
		if live.ID != "" {
			models = append(models, live)
		}
	}
	return models, page.LastID, page.HasMore, nil
}

func claudeLiveModelInfo(live claudeLiveModel) *ModelInfo {
	id := strings.TrimSpace(live.ID)
	if id == "" {
		return nil
	}
	model := &ModelInfo{
		ID:                        id,
		Object:                    "model",
		OwnedBy:                   "anthropic",
		Type:                      "claude",
		DisplayName:               strings.TrimSpace(live.DisplayName),
		ContextLength:             live.MaxInputTokens,
		MaxCompletionTokens:       live.MaxTokens,
		SupportedInputModalities:  []string{"text"},
		SupportedOutputModalities: []string{"text"},
	}
	if created, errParse := time.Parse(time.RFC3339, strings.TrimSpace(live.CreatedAt)); errParse == nil {
		model.Created = created.Unix()
	}
	caps := live.Capabilities
	if caps.ImageInput.Supported {
		model.SupportedInputModalities = append(model.SupportedInputModalities, "image")
	}
	if caps.ServerTools.WebSearch.Supported {
		webSearch := true
		model.NativeCapabilities = &registry.NativeCapabilities{WebSearch: &webSearch}
	}
	levels := caps.Effort.levels()
	types := caps.Thinking.Types
	if caps.Thinking.Supported || len(levels) > 0 {
		thinking := &registry.ThinkingSupport{
			DynamicAllowed: types.Adaptive.Supported,
			ZeroAllowed:    types.Disabled.Supported || types.BetweenTools.Supported,
			Levels:         levels,
		}
		if types.BetweenTools.Supported && !types.Disabled.Supported {
			thinking.DisableType = "between_tools"
		}
		model.Thinking = thinking
	}
	return model
}

// runClaudeLiveModelsRefresh rechecks every Claude OAuth auth on a fixed scan;
// claudeLiveModelsDue keeps the real fetch cadence and failure backoff.
func (s *Service) runClaudeLiveModelsRefresh(ctx context.Context) {
	ticker := time.NewTicker(claudeLiveModelsScanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if s.coreManager == nil {
			continue
		}
		cfg := s.currentConfig()
		for _, auth := range s.coreManager.List() {
			if auth == nil {
				continue
			}
			entry := resolveConfigClaudeKeyForConfig(cfg, auth)
			if claudeLiveModelsEligible(auth, entry != nil && len(entry.Models) > 0) {
				s.scheduleClaudeLiveModels(auth)
			}
		}
	}
}
