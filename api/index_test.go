package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
)

func TestIsAllowedOrigin(t *testing.T) {
	allowed := []string{
		"https://valorant-abusing-frontend.vercel.app",
		"https://preview-branch.vercel.app",
		"http://localhost:5173",
		"http://127.0.0.1:3000",
	}
	for _, origin := range allowed {
		if !isAllowedOrigin(origin) {
			t.Errorf("expected origin %s to be allowed", origin)
		}
	}

	if isAllowedOrigin("https://evil.example.com") {
		t.Errorf("expected unknown origin to be rejected")
	}
}

func TestHandler_PingAndOptionsCORS(t *testing.T) {
	req := httptest.NewRequest(http.MethodOptions, "/api/ping", nil)
	req.Header.Set("Origin", "http://localhost:5173")
	w := httptest.NewRecorder()

	Handler(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 on OPTIONS, got %d", w.Code)
	}
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:5173" {
		t.Fatalf("expected localhost CORS header, got %q", got)
	}

	pingReq := httptest.NewRequest(http.MethodGet, "/api/ping", nil)
	pingW := httptest.NewRecorder()
	Handler(pingW, pingReq)
	if pingW.Code != http.StatusOK {
		t.Fatalf("expected 200 on GET /api/ping, got %d", pingW.Code)
	}
}

func TestGetAccount_RequiresParams(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/account/riotid?gameName=onlyname", nil)
	w := httptest.NewRecorder()
	Handler(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when tagLine missing, got %d", w.Code)
	}
}

func TestMergeUniqueMatches(t *testing.T) {
	m1 := map[string]interface{}{
		"metadata": map[string]interface{}{"matchid": "match-1", "mode": "Competitive"},
		"players":  map[string]interface{}{"all_players": []interface{}{map[string]interface{}{"puuid": "p1"}}},
	}
	m1Dup := map[string]interface{}{
		"metadata": map[string]interface{}{"match_id": "match-1", "mode": "Competitive"},
		"players":  []interface{}{map[string]interface{}{"puuid": "p1"}},
	}
	m2 := map[string]interface{}{
		"metadata": map[string]interface{}{"match_id": "match-2", "mode": "Competitive"},
		"players":  []interface{}{map[string]interface{}{"puuid": "p1"}},
	}

	merged := mergeUniqueMatches([]map[string]interface{}{m1}, []map[string]interface{}{m1Dup, m2})
	if len(merged) != 2 {
		t.Fatalf("expected 2 unique matches, got %d", len(merged))
	}

	upsertCachedMatches("Test-PUUID", []map[string]interface{}{m1})
	upsertCachedMatches("test-puuid", []map[string]interface{}{m1Dup, m2})
	cached := getCachedMatches("TEST-PUUID")
	if len(cached) != 2 {
		t.Fatalf("expected 2 accumulated cached matches, got %d", len(cached))
	}
}

func TestHandler_RateLimit(t *testing.T) {
	resetRateLimiterForTest()
	t.Setenv("MAX_REQ_PER_MIN", "3")

	for i := 0; i < 3; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/account/riotid?gameName=onlyname", nil)
		req.Header.Set("X-Forwarded-For", "203.0.113.10")
		w := httptest.NewRecorder()
		Handler(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("request %d expected 400 (passed rate limit), got %d", i+1, w.Code)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/api/account/riotid?gameName=onlyname", nil)
	req.Header.Set("X-Forwarded-For", "203.0.113.10")
	w := httptest.NewRecorder()
	Handler(w, req)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 4th request, got %d", w.Code)
	}
	if w.Header().Get("Retry-After") != "60" {
		t.Fatalf("expected Retry-After: 60, got %q", w.Header().Get("Retry-After"))
	}

	// /api/ping should bypass rate limit
	pingReq := httptest.NewRequest(http.MethodGet, "/api/ping", nil)
	pingReq.Header.Set("X-Forwarded-For", "203.0.113.10")
	pingW := httptest.NewRecorder()
	Handler(pingW, pingReq)
	if pingW.Code != http.StatusOK {
		t.Fatalf("expected /api/ping to bypass rate limit with 200, got %d", pingW.Code)
	}
}

func TestMergePreviousNames(t *testing.T) {
	got := mergePreviousNames("Current#KR1", []string{"OldOne#KR1", "current#kr1"}, []string{"OldTwo#KR1", "OldOne#KR1", "비공개 유저", ""})
	if len(got) != 2 || got[0] != "OldOne#KR1" || got[1] != "OldTwo#KR1" {
		t.Fatalf("unexpected previous names: %v", got)
	}
}

func TestLeaderboard_InvalidRegionReturns400(t *testing.T) {
	resetRateLimiterForTest()
	req := httptest.NewRequest(http.MethodGet, "/api/leaderboard/invalidregion", nil)
	w := httptest.NewRecorder()
	Handler(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid leaderboard region, got %d", w.Code)
	}
}

func TestCronSnapshot_RespectsSecret(t *testing.T) {
	resetRateLimiterForTest()
	t.Setenv("CRON_SECRET", "top-secret-cron")

	req := httptest.NewRequest(http.MethodGet, "/api/cron/snapshot?region=kr&size=3000", nil)
	w := httptest.NewRecorder()
	Handler(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when CRON_SECRET missing, got %d", w.Code)
	}

	reqBad := httptest.NewRequest(http.MethodGet, "/api/cron/snapshot?region=invalid&secret=top-secret-cron", nil)
	wBad := httptest.NewRecorder()
	Handler(wBad, reqBad)
	if wBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid region after valid secret, got %d", wBad.Code)
	}
}

func TestVercelCronScheduleRegionsValid(t *testing.T) {
	raw, err := os.ReadFile("../vercel.json")
	if err != nil {
		t.Fatalf("failed to read vercel.json: %v", err)
	}
	var cfg struct {
		Crons []struct {
			Path     string `json:"path"`
			Schedule string `json:"schedule"`
		} `json:"crons"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("failed to parse vercel.json: %v", err)
	}
	if len(cfg.Crons) != 6 {
		t.Fatalf("expected 6 cron schedules, got %d", len(cfg.Crons))
	}
	for _, cron := range cfg.Crons {
		u, err := url.Parse(cron.Path)
		if err != nil {
			t.Fatalf("invalid cron path %q: %v", cron.Path, err)
		}
		region := u.Query().Get("region")
		if !validLeaderboardRegions[region] {
			t.Fatalf("cron path %q has invalid region %q", cron.Path, region)
		}
	}
}
