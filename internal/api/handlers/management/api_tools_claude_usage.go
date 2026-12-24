package management

import (
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
)

var (
	claudeOAuthUsageHost = "api.anthropic.com"
	claudeOAuthUsageNow  = time.Now
)

type claudeUsageWindow struct {
	Utilization float64 `json:"utilization"`
	ResetsAt    string  `json:"resets_at"`
}

type claudeUsageFallbackPayload struct {
	FiveHour *claudeUsageWindow `json:"five_hour,omitempty"`
	SevenDay *claudeUsageWindow `json:"seven_day,omitempty"`
}

type claudeAPIErrorEnvelope struct {
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Details struct {
			RequiredScopes []string `json:"required_scopes"`
		} `json:"details"`
	} `json:"error"`
}

// synthesizeClaudeUsageFallback answers GET https://api.anthropic.com/api/oauth/usage from the
// credential's passive response-header quota snapshot when a scope-limited Claude setup-token
// receives Anthropic's 403 user:profile scope error.
func (h *Handler) synthesizeClaudeUsageFallback(method string, parsedURL *url.URL, authIndex string, upstreamBody []byte) (apiCallResponse, bool) {
	if method != http.MethodGet || parsedURL == nil {
		return apiCallResponse{}, false
	}
	if !strings.EqualFold(parsedURL.Hostname(), claudeOAuthUsageHost) || parsedURL.Path != "/api/oauth/usage" {
		return apiCallResponse{}, false
	}
	if parsedURL.Query().Has("cedar_ember") {
		return apiCallResponse{}, false
	}
	if !isClaudeUsageScopeError(upstreamBody) {
		return apiCallResponse{}, false
	}

	auth := h.authByIndex(authIndex)
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") {
		return apiCallResponse{}, false
	}
	if len(auth.Quota.Signals) == 0 || auth.Quota.ObservedAt.IsZero() {
		return apiCallResponse{}, false
	}

	now := claudeOAuthUsageNow()
	payload := claudeUsageFallbackPayload{
		FiveHour: claudeUsageWindowFromSignals(auth.Quota.Signals, "5h", now),
		SevenDay: claudeUsageWindowFromSignals(auth.Quota.Signals, "7d", now),
	}
	if payload.FiveHour == nil && payload.SevenDay == nil {
		return apiCallResponse{}, false
	}

	encoded, errMarshal := json.Marshal(payload)
	if errMarshal != nil {
		return apiCallResponse{}, false
	}

	return apiCallResponse{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type":       []string{"application/json"},
			"X-CPA-Usage-Source": []string{"response-headers"},
		},
		Body: string(encoded),
	}, true
}

func isClaudeUsageScopeError(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	var env claudeAPIErrorEnvelope
	if errUnmarshal := json.Unmarshal(body, &env); errUnmarshal != nil {
		return false
	}
	errType := strings.ToLower(strings.TrimSpace(env.Error.Type))
	errMsg := strings.ToLower(env.Error.Message)
	if errType == "oauth_scope_insufficient" || strings.Contains(errMsg, "oauth_scope_insufficient") {
		return true
	}
	if errType != "permission_error" {
		return false
	}
	for _, scope := range env.Error.Details.RequiredScopes {
		if strings.EqualFold(strings.TrimSpace(scope), "user:profile") {
			return true
		}
	}
	return strings.Contains(errMsg, "scope") && strings.Contains(errMsg, "user:profile")
}

func claudeUsageWindowFromSignals(signals map[string]string, windowName string, now time.Time) *claudeUsageWindow {
	prefix := "Anthropic-Ratelimit-Unified-" + windowName + "-"
	status := strings.ToLower(lookupQuotaSignal(signals, prefix+"Status"))
	resetAt, okReset := parseClaudeQuotaResetUnix(lookupQuotaSignal(signals, prefix+"Reset"))
	if !okReset || !resetAt.After(now) {
		return nil
	}
	utilFrac, okUtil := parseClaudeQuotaFraction(lookupQuotaSignal(signals, prefix+"Utilization"))
	if status == "rejected" && !okUtil {
		utilFrac, okUtil = 1, true
	}
	if !okUtil {
		return nil
	}
	percent := math.Round(utilFrac*10000) / 100
	return &claudeUsageWindow{
		Utilization: percent,
		ResetsAt:    resetAt.UTC().Format(time.RFC3339),
	}
}

func lookupQuotaSignal(signals map[string]string, name string) string {
	if value, ok := signals[http.CanonicalHeaderKey(name)]; ok {
		return strings.TrimSpace(value)
	}
	for key, value := range signals {
		if strings.EqualFold(key, name) {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func parseClaudeQuotaFraction(raw string) (float64, bool) {
	if raw == "" {
		return 0, false
	}
	value, errParse := strconv.ParseFloat(raw, 64)
	if errParse != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return 0, false
	}
	if value > 1 {
		value = 1
	}
	return value, true
}

func parseClaudeQuotaResetUnix(raw string) (time.Time, bool) {
	if raw == "" {
		return time.Time{}, false
	}
	value, errParse := strconv.ParseFloat(raw, 64)
	if errParse != nil || math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 {
		return time.Time{}, false
	}
	if value > 1e12 {
		value /= 1000
	}
	if value < 1e9 || value > 1e10 {
		return time.Time{}, false
	}
	seconds, fraction := math.Modf(value)
	return time.Unix(int64(seconds), int64(fraction*1e9)), true
}
