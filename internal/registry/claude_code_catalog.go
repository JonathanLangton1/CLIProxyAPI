package registry

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	log "github.com/sirupsen/logrus"
)

// Claude Code's public model catalog lists the models Anthropic offers, so a
// new model routes before the shared catalog names it. Reading it sends no
// credentials, the same request any Claude Code install makes.
const (
	claudeCodeCatalogInterval = 15 * time.Minute
	claudeCodeCatalogRetry    = time.Minute
)

var claudeCodeCatalogURL = "https://downloads.claude.ai/model-catalog/v1/catalog.json"

// claudeCodeEffortLevels are the effort values a Claude model may accept.
var claudeCodeEffortLevels = map[string]struct{}{
	"low": {}, "medium": {}, "high": {}, "xhigh": {}, "max": {},
}

var claudeCodeCatalog struct {
	sync.RWMutex
	models []*ModelInfo
}

// GetClaudeCodeModels returns copies of the first-party models from the last
// good read of Claude Code's model catalog.
func GetClaudeCodeModels() []*ModelInfo {
	claudeCodeCatalog.RLock()
	defer claudeCodeCatalog.RUnlock()
	return cloneModelInfos(claudeCodeCatalog.models)
}

// StartClaudeCodeCatalogUpdater reads the catalog now and then every 15
// minutes until ctx ends, retrying a failed read after a minute. A failed
// read keeps the last good list. Local model mode makes no remote reads.
func StartClaudeCodeCatalogUpdater(ctx context.Context) {
	catalogRuntime.Lock()
	local := catalogRuntime.local
	catalogRuntime.Unlock()
	if local || ctx == nil {
		return
	}
	go func() {
		failing := false
		for {
			delay := claudeCodeCatalogInterval
			if errRefresh := refreshClaudeCodeCatalog(ctx); errRefresh != nil {
				delay = claudeCodeCatalogRetry
				if ctx.Err() == nil && !failing {
					log.Warnf("claude code model catalog: read failed, keeping the last list: %v", errRefresh)
				}
				failing = true
			} else {
				failing = false
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
}

// refreshClaudeCodeCatalog reads the catalog once and asks for Claude
// registrations to be rebuilt when its model list changed.
func refreshClaudeCodeCatalog(ctx context.Context) error {
	data, errRead := readCatalogSource(ctx, claudeCodeCatalogURL)
	if errRead != nil {
		return errRead
	}
	models, errParse := parseClaudeCodeCatalog(data)
	if errParse != nil {
		return errParse
	}
	claudeCodeCatalog.Lock()
	changed := modelInfosChanged(claudeCodeCatalog.models, models)
	claudeCodeCatalog.models = models
	claudeCodeCatalog.Unlock()
	if changed {
		log.Infof("claude code model catalog: %d first-party model(s)", len(models))
		notifyModelRefresh([]string{"claude"})
	}
	return nil
}

func modelInfosChanged(a, b []*ModelInfo) bool {
	aj, errA := json.Marshal(a)
	bj, errB := json.Marshal(b)
	return errA != nil || errB != nil || string(aj) != string(bj)
}

type claudeCodeCatalogModel struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	OfferedOn []string `json:"offered_on"`
	Runtime   struct {
		MaxInputTokens  int      `json:"max_input_tokens"`
		MaxOutputTokens int      `json:"max_output_tokens"`
		EffortLevels    []string `json:"effort_levels"`
		Capabilities    []string `json:"capabilities"`
	} `json:"runtime"`
}

func parseClaudeCodeCatalog(data []byte) ([]*ModelInfo, error) {
	var catalog struct {
		Surfaces struct {
			CC struct {
				ModelSelectorConfig []struct {
					Models []claudeCodeCatalogModel `json:"models"`
				} `json:"model_selector_config"`
			} `json:"cc"`
		} `json:"surfaces"`
	}
	if errUnmarshal := json.Unmarshal(data, &catalog); errUnmarshal != nil {
		return nil, fmt.Errorf("parse claude code model catalog: %w", errUnmarshal)
	}
	var models []*ModelInfo
	seen := make(map[string]struct{})
	for _, group := range catalog.Surfaces.CC.ModelSelectorConfig {
		for _, entry := range group.Models {
			model := claudeCodeModelInfo(entry)
			if model == nil {
				continue
			}
			if _, ok := seen[model.ID]; ok {
				continue
			}
			seen[model.ID] = struct{}{}
			models = append(models, model)
		}
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("claude code model catalog lists no first-party models")
	}
	return models, nil
}

// claudeCodeModelInfo maps one catalog entry. The catalog's thinking flags
// are incomplete, so thinking is described conservatively: effort levels and
// adaptive thinking only, never a claim that thinking can be switched off.
func claudeCodeModelInfo(entry claudeCodeCatalogModel) *ModelInfo {
	id := strings.TrimSpace(entry.ID)
	if id == "" || !containsFold(entry.OfferedOn, "first_party") {
		return nil
	}
	name := strings.TrimSpace(entry.Name)
	if name != "" && !strings.HasPrefix(name, "Claude") {
		name = "Claude " + name
	}
	model := &ModelInfo{
		ID:                        id,
		Object:                    "model",
		OwnedBy:                   "anthropic",
		Type:                      "claude",
		DisplayName:               name,
		ContextLength:             entry.Runtime.MaxInputTokens,
		MaxCompletionTokens:       entry.Runtime.MaxOutputTokens,
		SupportedInputModalities:  []string{"text"},
		SupportedOutputModalities: []string{"text"},
	}
	if containsFold(entry.Runtime.Capabilities, "mm_images") {
		model.SupportedInputModalities = append(model.SupportedInputModalities, "image")
	}
	if containsFold(entry.Runtime.Capabilities, "web_search") {
		webSearch := true
		model.NativeCapabilities = &NativeCapabilities{WebSearch: &webSearch}
	}
	var levels []string
	for _, level := range entry.Runtime.EffortLevels {
		level = strings.ToLower(strings.TrimSpace(level))
		if _, ok := claudeCodeEffortLevels[level]; ok {
			levels = append(levels, level)
		}
	}
	if len(levels) > 0 {
		model.Thinking = &ThinkingSupport{DynamicAllowed: true, Levels: levels}
	}
	return model
}

func containsFold(values []string, want string) bool {
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), want) {
			return true
		}
	}
	return false
}
