package management

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestAPICallClaudeUsageFallbackOnScopeError(t *testing.T) {
	gin.SetMode(gin.TestMode)

	now := time.Date(2026, 12, 24, 21, 0, 0, 0, time.UTC)
	prevNow := claudeOAuthUsageNow
	claudeOAuthUsageNow = func() time.Time { return now }
	t.Cleanup(func() { claudeOAuthUsageNow = prevNow })

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"permission_error","message":"OAuth token does not meet scope requirement user:profile","details":{"required_scopes":["user:profile"]}}}`))
	}))
	t.Cleanup(upstream.Close)

	parsedUpstream, errParse := url.Parse(upstream.URL)
	if errParse != nil {
		t.Fatalf("parse upstream URL: %v", errParse)
	}
	prevHost := claudeOAuthUsageHost
	claudeOAuthUsageHost = parsedUpstream.Hostname()
	t.Cleanup(func() { claudeOAuthUsageHost = prevHost })

	sevenDayReset := now.Add(72 * time.Hour)
	fiveHourReset := now.Add(3 * time.Hour)
	expiredFiveHour := now.Add(-10 * time.Minute)

	cases := []struct {
		name           string
		signals        map[string]string
		wantFiveHour   *float64
		wantSevenDay   *float64
		wantStatusCode int
	}{
		{
			name: "both active windows returned as percentages",
			signals: map[string]string{
				"Anthropic-Ratelimit-Unified-5h-Status":      "allowed",
				"Anthropic-Ratelimit-Unified-5h-Utilization": "0.125",
				"Anthropic-Ratelimit-Unified-5h-Reset":       strconvFormatUnix(fiveHourReset),
				"Anthropic-Ratelimit-Unified-7d-Status":      "allowed",
				"Anthropic-Ratelimit-Unified-7d-Utilization": "0.55",
				"Anthropic-Ratelimit-Unified-7d-Reset":       strconvFormatUnix(sevenDayReset),
			},
			wantFiveHour:   floatPtr(12.5),
			wantSevenDay:   floatPtr(55),
			wantStatusCode: http.StatusOK,
		},
		{
			name: "expired 5h omitted while active 7d returned",
			signals: map[string]string{
				"Anthropic-Ratelimit-Unified-5h-Status":      "allowed",
				"Anthropic-Ratelimit-Unified-5h-Utilization": "0.80",
				"Anthropic-Ratelimit-Unified-5h-Reset":       strconvFormatUnix(expiredFiveHour),
				"Anthropic-Ratelimit-Unified-7d-Status":      "allowed",
				"Anthropic-Ratelimit-Unified-7d-Utilization": "0.39",
				"Anthropic-Ratelimit-Unified-7d-Reset":       strconvFormatUnix(sevenDayReset),
			},
			wantFiveHour:   nil,
			wantSevenDay:   floatPtr(39),
			wantStatusCode: http.StatusOK,
		},
		{
			name: "rejected status without utilization treated as 100",
			signals: map[string]string{
				"Anthropic-Ratelimit-Unified-7d-Status": "rejected",
				"Anthropic-Ratelimit-Unified-7d-Reset":  strconvFormatUnix(sevenDayReset),
			},
			wantFiveHour:   nil,
			wantSevenDay:   floatPtr(100),
			wantStatusCode: http.StatusOK,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manager := coreauth.NewManager(nil, nil, nil)
			auth := &coreauth.Auth{
				ID:       "claude-setup.json",
				Provider: "claude",
				Metadata: map[string]any{
					"type":         "claude",
					"access_token": "sk-ant-oat01-test-token",
				},
				Quota: coreauth.QuotaState{
					ObservedAt: now.Add(-1 * time.Minute),
					Signals:    tc.signals,
				},
			}
			auth.EnsureIndex()
			if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
				t.Fatalf("register auth: %v", errReg)
			}

			h := &Handler{cfg: &config.Config{}, authManager: manager}
			router := gin.New()
			router.POST("/v0/management/api-call", h.APICall)

			reqBody, _ := json.Marshal(map[string]any{
				"auth_index": auth.Index,
				"method":     "GET",
				"url":        upstream.URL + "/api/oauth/usage",
				"header":     map[string]string{"Authorization": "Bearer $TOKEN$"},
			})
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v0/management/api-call", strings.NewReader(string(reqBody)))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("handler HTTP status = %d, want 200; body=%s", rec.Code, rec.Body.String())
			}

			var resp apiCallResponse
			if errDecode := json.Unmarshal(rec.Body.Bytes(), &resp); errDecode != nil {
				t.Fatalf("decode apiCallResponse: %v", errDecode)
			}
			if resp.StatusCode != tc.wantStatusCode {
				t.Fatalf("status_code = %d, want %d; body=%s", resp.StatusCode, tc.wantStatusCode, resp.Body)
			}
			if gotSrc := resp.Header["X-CPA-Usage-Source"]; len(gotSrc) != 1 || gotSrc[0] != "response-headers" {
				t.Fatalf("X-CPA-Usage-Source = %v, want [response-headers]", gotSrc)
			}

			var usage claudeUsageFallbackPayload
			if errUsage := json.Unmarshal([]byte(resp.Body), &usage); errUsage != nil {
				t.Fatalf("decode usage body: %v", errUsage)
			}
			if tc.wantFiveHour == nil {
				if usage.FiveHour != nil {
					t.Fatalf("five_hour = %+v, want nil", usage.FiveHour)
				}
			} else {
				if usage.FiveHour == nil || usage.FiveHour.Utilization != *tc.wantFiveHour || usage.FiveHour.ResetsAt != fiveHourReset.Format(time.RFC3339) {
					t.Fatalf("five_hour = %+v, want utilization=%v resets_at=%s", usage.FiveHour, *tc.wantFiveHour, fiveHourReset.Format(time.RFC3339))
				}
			}
			if tc.wantSevenDay == nil {
				if usage.SevenDay != nil {
					t.Fatalf("seven_day = %+v, want nil", usage.SevenDay)
				}
			} else {
				if usage.SevenDay == nil || usage.SevenDay.Utilization != *tc.wantSevenDay || usage.SevenDay.ResetsAt != sevenDayReset.Format(time.RFC3339) {
					t.Fatalf("seven_day = %+v, want utilization=%v resets_at=%s", usage.SevenDay, *tc.wantSevenDay, sevenDayReset.Format(time.RFC3339))
				}
			}
		})
	}
}

func TestAPICallClaudeUsageFallbackPassesThroughWhenNotEligible(t *testing.T) {
	gin.SetMode(gin.TestMode)

	now := time.Date(2026, 12, 24, 21, 0, 0, 0, time.UTC)
	prevNow := claudeOAuthUsageNow
	claudeOAuthUsageNow = func() time.Time { return now }
	t.Cleanup(func() { claudeOAuthUsageNow = prevNow })

	futureReset := strconvFormatUnix(now.Add(24 * time.Hour))
	pastReset := strconvFormatUnix(now.Add(-1 * time.Hour))
	scopeErrBody := `{"type":"error","error":{"type":"permission_error","message":"OAuth token does not meet scope requirement user:profile","details":{"required_scopes":["user:profile"]}}}`

	cases := []struct {
		name           string
		path           string
		upstreamStatus int
		upstreamBody   string
		signals        map[string]string
		wantStatus     int
		wantBody       string
	}{
		{
			name:           "upstream 200 is returned untouched",
			path:           "/api/oauth/usage",
			upstreamStatus: http.StatusOK,
			upstreamBody:   `{"seven_day":{"utilization":42,"resets_at":"2026-12-30T11:00:00Z"}}`,
			signals: map[string]string{
				"Anthropic-Ratelimit-Unified-7d-Utilization": "0.55",
				"Anthropic-Ratelimit-Unified-7d-Reset":       futureReset,
			},
			wantStatus: http.StatusOK,
			wantBody:   `{"seven_day":{"utilization":42,"resets_at":"2026-12-30T11:00:00Z"}}`,
		},
		{
			name:           "upstream 401 is not masked",
			path:           "/api/oauth/usage",
			upstreamStatus: http.StatusUnauthorized,
			upstreamBody:   `{"type":"error","error":{"type":"authentication_error","message":"OAuth access token is invalid."}}`,
			signals: map[string]string{
				"Anthropic-Ratelimit-Unified-7d-Utilization": "0.55",
				"Anthropic-Ratelimit-Unified-7d-Reset":       futureReset,
			},
			wantStatus: http.StatusUnauthorized,
			wantBody:   `{"type":"error","error":{"type":"authentication_error","message":"OAuth access token is invalid."}}`,
		},
		{
			name:           "non-scope 403 is not masked",
			path:           "/api/oauth/usage",
			upstreamStatus: http.StatusForbidden,
			upstreamBody:   `{"type":"error","error":{"type":"permission_error","message":"Organization has been disabled."}}`,
			signals: map[string]string{
				"Anthropic-Ratelimit-Unified-7d-Utilization": "0.55",
				"Anthropic-Ratelimit-Unified-7d-Reset":       futureReset,
			},
			wantStatus: http.StatusForbidden,
			wantBody:   `{"type":"error","error":{"type":"permission_error","message":"Organization has been disabled."}}`,
		},
		{
			name:           "cedar_ember query passes 403 through",
			path:           "/api/oauth/usage?cedar_ember=1&skip_spend=1",
			upstreamStatus: http.StatusForbidden,
			upstreamBody:   scopeErrBody,
			signals: map[string]string{
				"Anthropic-Ratelimit-Unified-7d-Utilization": "0.55",
				"Anthropic-Ratelimit-Unified-7d-Reset":       futureReset,
			},
			wantStatus: http.StatusForbidden,
			wantBody:   scopeErrBody,
		},
		{
			name:           "expired windows pass 403 through without fabricating usage",
			path:           "/api/oauth/usage",
			upstreamStatus: http.StatusForbidden,
			upstreamBody:   scopeErrBody,
			signals: map[string]string{
				"Anthropic-Ratelimit-Unified-7d-Utilization": "0.55",
				"Anthropic-Ratelimit-Unified-7d-Reset":       pastReset,
			},
			wantStatus: http.StatusForbidden,
			wantBody:   scopeErrBody,
		},
		{
			name:           "missing signals pass 403 through",
			path:           "/api/oauth/usage",
			upstreamStatus: http.StatusForbidden,
			upstreamBody:   scopeErrBody,
			signals:        nil,
			wantStatus:     http.StatusForbidden,
			wantBody:       scopeErrBody,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.upstreamStatus)
				_, _ = w.Write([]byte(tc.upstreamBody))
			}))
			t.Cleanup(upstream.Close)

			parsedUpstream, _ := url.Parse(upstream.URL)
			prevHost := claudeOAuthUsageHost
			claudeOAuthUsageHost = parsedUpstream.Hostname()
			t.Cleanup(func() { claudeOAuthUsageHost = prevHost })

			manager := coreauth.NewManager(nil, nil, nil)
			auth := &coreauth.Auth{
				ID:       "claude-setup.json",
				Provider: "claude",
				Metadata: map[string]any{
					"type":         "claude",
					"access_token": "sk-ant-oat01-test-token",
				},
				Quota: coreauth.QuotaState{
					ObservedAt: now.Add(-1 * time.Minute),
					Signals:    tc.signals,
				},
			}
			auth.EnsureIndex()
			if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
				t.Fatalf("register auth: %v", errReg)
			}

			h := &Handler{cfg: &config.Config{}, authManager: manager}
			router := gin.New()
			router.POST("/v0/management/api-call", h.APICall)

			reqBody, _ := json.Marshal(map[string]any{
				"auth_index": auth.Index,
				"method":     "GET",
				"url":        upstream.URL + tc.path,
				"header":     map[string]string{"Authorization": "Bearer $TOKEN$"},
			})
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v0/management/api-call", strings.NewReader(string(reqBody)))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(rec, req)

			var resp apiCallResponse
			if errDecode := json.Unmarshal(rec.Body.Bytes(), &resp); errDecode != nil {
				t.Fatalf("decode apiCallResponse: %v", errDecode)
			}
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status_code = %d, want %d; body=%s", resp.StatusCode, tc.wantStatus, resp.Body)
			}
			if resp.Body != tc.wantBody {
				t.Fatalf("body = %q, want %q", resp.Body, tc.wantBody)
			}
		})
	}
}

func strconvFormatUnix(t time.Time) string {
	return strconv.FormatInt(t.Unix(), 10)
}

func floatPtr(v float64) *float64 {
	return &v
}
