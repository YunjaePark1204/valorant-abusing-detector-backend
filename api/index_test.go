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

func TestStripHeavyMatchFields(t *testing.T) {
	raw := map[string]interface{}{
		"metadata":  map[string]interface{}{"match_id": "m-1"},
		"teams":     map[string]interface{}{"red": map[string]interface{}{"won": true}},
		"players":   []interface{}{map[string]interface{}{"puuid": "p-1"}},
		"rounds":    []interface{}{"huge-round-data"},
		"kills":     []interface{}{"huge-kill-events"},
		"observers": []interface{}{"obs-1"},
		"coaches":   []interface{}{"coach-1"},
	}

	stripped := stripHeavyMatchFields(raw)

	for _, removed := range []string{"rounds", "kills", "observers", "coaches"} {
		if _, exists := stripped[removed]; exists {
			t.Fatalf("expected heavy field %q to be stripped", removed)
		}
	}
	for _, kept := range []string{"metadata", "teams", "players"} {
		if _, exists := stripped[kept]; !exists {
			t.Fatalf("expected core field %q to be preserved", kept)
		}
	}
}

func TestComputePaginationState(t *testing.T) {
	// (a) fetchFailed=true, fetchedCount=0 keeps hasMore=true and preserves start
	nextStart, hasMore := computePaginationState(40, 2, 10, 0, 0, 40, true)
	if !hasMore || nextStart != 40 {
		t.Fatalf("case (a) expected nextStart=40, hasMore=true; got nextStart=%d, hasMore=%v", nextStart, hasMore)
	}

	// (b) fetchFailed=true, fetchedCount=10 keeps hasMore=true and advances by fetchedCount
	nextStart, hasMore = computePaginationState(40, 2, 10, 0, 10, 50, true)
	if !hasMore || nextStart != 50 {
		t.Fatalf("case (b) expected nextStart=50, hasMore=true; got nextStart=%d, hasMore=%v", nextStart, hasMore)
	}

	// (c) fetchFailed=false, lastPageCount=10, start=0, totalAnalyzed=38 -> hasMore=true, nextStart=38
	nextStart, hasMore = computePaginationState(0, 2, 10, 10, 20, 38, false)
	if !hasMore || nextStart != 38 {
		t.Fatalf("case (c) expected nextStart=38, hasMore=true; got nextStart=%d, hasMore=%v", nextStart, hasMore)
	}

	// (d) fetchFailed=false, lastPageCount=4, fetchedCount=14 -> hasMore=false
	nextStart, hasMore = computePaginationState(20, 2, 10, 4, 14, 34, false)
	if hasMore || nextStart != 40 {
		t.Fatalf("case (d) expected nextStart=40, hasMore=false; got nextStart=%d, hasMore=%v", nextStart, hasMore)
	}
}

func TestParseHenrikMMR(t *testing.T) {
	const now int64 = 1796600000

	// 1. Radiant with null leaderboard_placement
	radiantJSON := []byte(`{
		"data": {
			"current": {
				"tier": {"id": 27, "name": "Radiant"},
				"rr": 1254,
				"last_change": 17,
				"elo": 3354,
				"leaderboard_placement": null
			},
			"peak": {
				"season": {"short": "e11a4"},
				"tier": {"id": 27, "name": "Radiant"}
			}
		}
	}`)
	got, err := parseHenrikMMR(radiantJSON, now)
	if err != nil {
		t.Fatalf("unexpected error parsing radiant payload: %v", err)
	}
	if got.CurrentTier != 27 || got.CurrentTierName != "Radiant" || got.RR != 1254 || got.LastChange != 17 || got.Elo != 3354 {
		t.Fatalf("unexpected current MMR fields: %+v", got)
	}
	if got.LeaderboardRank != 0 || got.PeakTier != 27 || got.PeakSeason != "e11a4" || got.UpdatedAt != now {
		t.Fatalf("unexpected peak/meta MMR fields: %+v", got)
	}

	// 2. Immortal 3 with leaderboard_placement
	immJSON := []byte(`{
		"data": {
			"current": {
				"tier": {"id": 26, "name": "Immortal 3"},
				"rr": 165,
				"last_change": -19,
				"elo": 2265,
				"leaderboard_placement": {"rank": 773}
			},
			"peak": {
				"season": {"short": "e11a6"},
				"tier": {"id": 26, "name": "Immortal 3"}
			}
		}
	}`)
	gotImm, err := parseHenrikMMR(immJSON, now)
	if err != nil {
		t.Fatalf("unexpected error parsing immortal payload: %v", err)
	}
	if gotImm.LeaderboardRank != 773 || gotImm.LastChange != -19 {
		t.Fatalf("expected leaderboard rank 773 and -19 change, got %+v", gotImm)
	}

	// 3. Unranked
	unrankedJSON := []byte(`{
		"data": {
			"current": {"tier": {"id": 0, "name": "Unranked"}, "rr": 0},
			"peak": {"season": {"short": ""}, "tier": {"id": 0, "name": "Unranked"}}
		}
	}`)
	gotUnranked, err := parseHenrikMMR(unrankedJSON, now)
	if err != nil {
		t.Fatalf("unexpected error parsing unranked payload: %v", err)
	}
	if gotUnranked.CurrentTier != 0 || gotUnranked.RR != 0 {
		t.Fatalf("expected unranked tier 0 / rr 0, got %+v", gotUnranked)
	}
}
