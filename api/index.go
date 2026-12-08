package handler

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/YunjaePark1204/valorant-abusing-detector-backend/pkg/detector"
	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

var (
	mongoClient        *mongo.Client
	henrikAPIKey       string
	httpClient         *http.Client
	snapshotHTTPClient *http.Client
	router             *gin.Engine

	memMatchMu    sync.RWMutex
	memMatchCache = make(map[string][]map[string]interface{})
	memMatchOrder []string

	leaderboardCacheMu sync.RWMutex
	leaderboardCache   = make(map[string]cachedLeaderboard)

	mmrCacheMu sync.RWMutex
	mmrCache   = make(map[string]cachedMMR)

	rateLimitMu sync.Mutex
	ipRateMap   = make(map[string]*ipRateWindow)

	indexesOnce sync.Once

	validLeaderboardRegions = map[string]bool{
		"kr":    true,
		"ap":    true,
		"na":    true,
		"eu":    true,
		"br":    true,
		"latam": true,
	}
)

type cachedLeaderboard struct {
	updatedAt string
	players   []LeaderboardPlayer
	fetchedAt time.Time
}

type PlayerMMR struct {
	CurrentTier     int    `json:"currentTier" bson:"currentTier"`
	CurrentTierName string `json:"currentTierName" bson:"currentTierName"`
	RR              int    `json:"rr" bson:"rr"`
	LastChange      int    `json:"lastChange" bson:"lastChange"`
	Elo             int    `json:"elo" bson:"elo"`
	LeaderboardRank int    `json:"leaderboardRank,omitempty" bson:"leaderboardRank,omitempty"`
	PeakTier        int    `json:"peakTier,omitempty" bson:"peakTier,omitempty"`
	PeakTierName    string `json:"peakTierName,omitempty" bson:"peakTierName,omitempty"`
	PeakSeason      string `json:"peakSeason,omitempty" bson:"peakSeason,omitempty"`
	UpdatedAt       int64  `json:"updatedAt" bson:"updatedAt"`
}

type cachedMMR struct {
	data      PlayerMMR
	fetchedAt time.Time
}

type LeaderboardPlayer struct {
	Rank          int      `json:"rank"`
	PUUID         string   `json:"puuid"`
	Name          string   `json:"name"`
	Tag           string   `json:"tag"`
	IsAnonymized  bool     `json:"isAnonymized"`
	Tier          int      `json:"tier"`
	RR            int      `json:"rr"`
	Wins          int      `json:"wins"`
	PreviousNames []string `json:"previousNames,omitempty"`
}

type nameHistoryEntry struct {
	PUUID  string
	Name   string
	Tag    string
	Region string
	Rank   int
	Tier   int
	RR     int
}

type ipRateWindow struct {
	count   int
	resetAt time.Time
}

func maxReqPerMin() int {
	if raw := strings.TrimSpace(os.Getenv("MAX_REQ_PER_MIN")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
	}
	return 30
}

func extractClientIP(r *http.Request) string {
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		parts := strings.Split(xff, ",")
		if ip := strings.TrimSpace(parts[0]); ip != "" {
			return ip
		}
	}
	if realIP := strings.TrimSpace(r.Header.Get("X-Real-IP")); realIP != "" {
		return realIP
	}
	addr := strings.TrimSpace(r.RemoteAddr)
	if idx := strings.LastIndex(addr, ":"); idx > 0 {
		return addr[:idx]
	}
	if addr == "" {
		return "unknown"
	}
	return addr
}

func allowIPRequest(ip string) bool {
	now := time.Now()
	limit := maxReqPerMin()

	rateLimitMu.Lock()
	defer rateLimitMu.Unlock()

	if len(ipRateMap) > 1000 {
		for k, v := range ipRateMap {
			if now.After(v.resetAt) {
				delete(ipRateMap, k)
			}
		}
	}

	win, exists := ipRateMap[ip]
	if !exists || now.After(win.resetAt) {
		ipRateMap[ip] = &ipRateWindow{
			count:   1,
			resetAt: now.Add(time.Minute),
		}
		return true
	}
	if win.count >= limit {
		return false
	}
	win.count++
	return true
}

func resetRateLimiterForTest() {
	rateLimitMu.Lock()
	defer rateLimitMu.Unlock()
	ipRateMap = make(map[string]*ipRateWindow)
}

func loadDotEnvIfPresent(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:idx])
		v := strings.Trim(strings.TrimSpace(line[idx+1:]), `"'`)
		if os.Getenv(k) == "" {
			_ = os.Setenv(k, v)
		}
	}
}

func init() {
	loadDotEnvIfPresent(".env")
	mongoURI := os.Getenv("MONGO_URI")
	if mongoURI != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		clientOptions := options.Client().ApplyURI(mongoURI)
		if client, err := mongo.Connect(ctx, clientOptions); err == nil {
			if pingErr := client.Ping(ctx, nil); pingErr == nil {
				mongoClient = client
				go ensureMongoIndexes(mongoClient)
			} else {
				log.Printf("MongoDB ping error: %v", pingErr)
			}
		} else {
			log.Printf("MongoDB connect error: %v", err)
		}
	}

	henrikAPIKey = os.Getenv("HENRIK_API_KEY")
	httpClient = &http.Client{Timeout: 10 * time.Second}
	snapshotHTTPClient = &http.Client{Timeout: 12 * time.Second}

	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.Recovery())

	r.GET("/api/ping", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"message": "pong", "dbConnected": mongoClient != nil})
	})
	r.GET("/api/account/riotid", getAccount)
	r.GET("/api/player/matches/:puuid", getMatches)
	r.GET("/api/player/mmr/:puuid", getPlayerMMR)
	r.GET("/api/leaderboard/:region", getLeaderboard)
	r.GET("/api/cron/snapshot", snapshotLeaderboard)
	r.POST("/api/cron/snapshot", snapshotLeaderboard)

	router = r
}

func isAllowedOrigin(origin string) bool {
	if origin == "" {
		return false
	}
	if origin == "https://valorant-abusing-frontend.vercel.app" ||
		strings.HasPrefix(origin, "http://localhost:") ||
		strings.HasPrefix(origin, "http://127.0.0.1:") {
		return true
	}
	if strings.HasPrefix(origin, "https://") && strings.HasSuffix(origin, ".vercel.app") {
		return true
	}
	for _, extra := range strings.Split(os.Getenv("ALLOWED_ORIGINS"), ",") {
		if strings.TrimSpace(extra) == origin {
			return true
		}
	}
	return false
}

func Handler(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if isAllowedOrigin(origin) {
		w.Header().Set("Access-Control-Allow-Origin", origin)
	} else {
		w.Header().Set("Access-Control-Allow-Origin", "https://valorant-abusing-frontend.vercel.app")
	}
	w.Header().Set("Vary", "Origin")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS, PUT, DELETE")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
	w.Header().Set("Access-Control-Allow-Credentials", "true")

	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.URL.Path != "/api/ping" &&
		!(r.URL.Path == "/api/cron/snapshot" && isValidCronRequest(r)) &&
		!allowIPRequest(extractClientIP(r)) {
		w.Header().Set("Retry-After", "60")
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"요청이 너무 많습니다. 1분 후 다시 시도해주세요."}`))
		return
	}
	router.ServeHTTP(w, r)
}

func getAccount(c *gin.Context) {
	name := strings.TrimSpace(c.Query("gameName"))
	tag := strings.TrimSpace(c.Query("tagLine"))
	if name == "" || tag == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "gameName과 tagLine이 필요합니다."})
		return
	}

	nameLower := strings.ToLower(name)
	tagLower := strings.ToLower(tag)
	now := time.Now().Unix()
	const cacheTTLSeconds = 6 * 3600

	if mongoClient != nil {
		col := mongoClient.Database("valorant").Collection("playerAccounts")
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		var cached map[string]interface{}
		filter := bson.M{
			"$or": []bson.M{
				{"nameLower": nameLower, "tagLower": tagLower},
				{"name": name, "tag": tag},
			},
		}
		if err := col.FindOne(ctx, filter).Decode(&cached); err == nil {
			updatedAt, _ := cached["updatedAt"].(int64)
			if updatedAt == 0 {
				if f, ok := cached["updatedAt"].(float64); ok {
					updatedAt = int64(f)
				}
			}
			if updatedAt > 0 && (now-updatedAt) < cacheTTLSeconds {
				if p, ok := cached["puuid"].(string); ok && p != "" {
					known := fetchKnownNamesMap(ctx, []string{p})
					curID := formatAccountRiotID(cached["name"], cached["tag"])
					if prev := mergePreviousNames(curID, nil, known[p]); len(prev) > 0 {
						cached["previousNames"] = prev
					}
				}
				delete(cached, "_id")
				delete(cached, "nameLower")
				delete(cached, "tagLower")
				c.JSON(http.StatusOK, cached)
				return
			}
		}
	}

	apiURL := fmt.Sprintf(
		"https://api.henrikdev.xyz/valorant/v1/account/%s/%s",
		url.PathEscape(name),
		url.PathEscape(tag),
	)
	req, err := http.NewRequest(http.MethodGet, apiURL, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "요청 생성 중 오류가 발생했습니다."})
		return
	}
	if henrikAPIKey != "" {
		req.Header.Add("Authorization", henrikAPIKey)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "라이엇/HenrikDev 서버와 통신할 수 없습니다."})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		c.JSON(resp.StatusCode, gin.H{"error": "HenrikDev API 키가 누락되었거나 유효하지 않습니다. (백엔드 .env의 HENRIK_API_KEY를 확인해주세요)"})
		return
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "API 요청 제한(Rate Limit)에 걸렸습니다. 잠시 후 다시 시도해주세요."})
		return
	}
	if resp.StatusCode == http.StatusNotFound {
		c.JSON(http.StatusNotFound, gin.H{"error": "플레이어를 찾을 수 없습니다. 닉네임과 태그를 다시 확인해주세요."})
		return
	}
	if resp.StatusCode != http.StatusOK {
		c.JSON(http.StatusBadGateway, gin.H{"error": fmt.Sprintf("계정 조회에 실패했습니다. (상태 코드: %d)", resp.StatusCode)})
		return
	}

	var apiRes map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&apiRes); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "계정 응답 데이터 파싱에 실패했습니다."})
		return
	}
	userData, ok := apiRes["data"].(map[string]interface{})
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "플레이어 데이터를 찾을 수 없습니다."})
		return
	}

	if mongoClient != nil {
		if puuid, ok := userData["puuid"].(string); ok && puuid != "" {
			if actualName, ok := userData["name"].(string); ok && actualName != "" {
				userData["nameLower"] = strings.ToLower(actualName)
			} else {
				userData["nameLower"] = nameLower
			}
			if actualTag, ok := userData["tag"].(string); ok && actualTag != "" {
				userData["tagLower"] = strings.ToLower(actualTag)
			} else {
				userData["tagLower"] = tagLower
			}
			userData["updatedAt"] = now

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			col := mongoClient.Database("valorant").Collection("playerAccounts")
			_, _ = col.UpdateOne(
				ctx,
				bson.M{"puuid": puuid},
				bson.M{"$set": userData},
				options.Update().SetUpsert(true),
			)

			actualName, _ := userData["name"].(string)
			actualTag, _ := userData["tag"].(string)
			actualRegion, _ := userData["region"].(string)
			if actualName != "" {
				recordPlayerNames(ctx, []nameHistoryEntry{{
					PUUID:  puuid,
					Name:   actualName,
					Tag:    actualTag,
					Region: actualRegion,
				}})
			}
			known := fetchKnownNamesMap(ctx, []string{puuid})
			curID := formatAccountRiotID(userData["name"], userData["tag"])
			if prev := mergePreviousNames(curID, nil, known[puuid]); len(prev) > 0 {
				userData["previousNames"] = prev
			}
		}
	}

	c.JSON(http.StatusOK, userData)
}

func fetchHenrikPage(urlStr string) ([]map[string]interface{}, int, error) {
	req, err := http.NewRequest(http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, 0, err
	}
	if henrikAPIKey != "" {
		req.Header.Add("Authorization", henrikAPIKey)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, fmt.Errorf("upstream status %d", resp.StatusCode)
	}

	var res struct {
		Data []map[string]interface{} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return nil, resp.StatusCode, err
	}
	return res.Data, resp.StatusCode, nil
}

func getMatches(c *gin.Context) {
	puuid := strings.TrimSpace(c.Param("puuid"))
	if puuid == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "puuid가 필요합니다."})
		return
	}

	region := strings.ToLower(c.DefaultQuery("region", "kr"))
	mode := strings.ToLower(strings.TrimSpace(c.DefaultQuery("mode", "competitive")))
	if mode == "" {
		mode = "competitive"
	}

	start, _ := strconv.Atoi(c.DefaultQuery("start", "0"))
	if start < 0 {
		start = 0
	}
	pages, _ := strconv.Atoi(c.DefaultQuery("pages", "2"))
	if pages < 1 {
		pages = 1
	} else if pages > 3 {
		pages = 3
	}
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "100"))
	if limit < 10 {
		limit = 10
	} else if limit > 200 {
		limit = 200
	}

	const pageSize = 10
	refresh := strings.EqualFold(c.DefaultQuery("refresh", "false"), "true")

	var syncedAt int64
	if mongoClient != nil && start == 0 && !refresh {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		syncedAt = getPlayerSyncTime(ctx, puuid, mode)
		if syncedAt > 0 {
			dbMatches := queryDBMatches(ctx, puuid, mode, limit)
			if len(dbMatches) > 0 {
				analysis := detector.AnalyzeMatches(dbMatches, puuid, mode)
				enrichAnalysisWithNameHistory(ctx, puuid, &analysis)
				cancel()

				c.JSON(http.StatusOK, gin.H{
					"matchesCount":        analysis.MatchesCount,
					"modeFilter":          analysis.ModeFilter,
					"abusingDetected":     analysis.AbusingDetected,
					"targetPreviousNames": analysis.TargetPreviousNames,
					"summary":             analysis.Summary,
					"details":             analysis.Details,
					"players":             analysis.Players,
					"history":             analysis.History,
					"fromCache":           true,
					"lastSyncedAt":        syncedAt,
					"fetchedNewCount":     0,
					"nextStart":           len(dbMatches),
					"hasMore":             true,
					"rateLimited":         false,
					"warning":             "",
				})
				return
			}
		}
		cancel()
	}

	// If DB is not connected and memory cache has no prior matches for this player on a paginated load,
	// backfill earlier pages [0..start) so all matches are analyzed together.
	if mongoClient == nil && start > 0 && len(getCachedMatches(puuid)) == 0 {
		backfillPages := start / pageSize
		if backfillPages > 4 {
			backfillPages = 4
		}
		if backfillPages > 0 {
			bfResults := fetchPagesConcurrently(region, puuid, mode, 0, backfillPages, pageSize)
			var bfMatches []map[string]interface{}
			for _, r := range bfResults {
				if r.err == nil && len(r.matches) > 0 {
					bfMatches = append(bfMatches, r.matches...)
				}
			}
			if len(bfMatches) > 0 {
				upsertCachedMatches(puuid, bfMatches)
			}
		}
	}

	results := fetchPagesConcurrently(region, puuid, mode, start, pages, pageSize)

	var newMatches []map[string]interface{}
	rateLimited := false
	fetchFailed := false
	lastPageCount := 0

	for i, r := range results {
		if r.status == http.StatusTooManyRequests {
			rateLimited = true
			fetchFailed = true
		} else if r.err != nil {
			fetchFailed = true
		}
		if r.err == nil && len(r.matches) > 0 {
			newMatches = append(newMatches, r.matches...)
			if i == pages-1 {
				lastPageCount = len(r.matches)
			}
		}
	}

	// Fallback to v3 if v4 failed completely on initial load
	if len(newMatches) == 0 && start == 0 && !rateLimited {
		v3URL := fmt.Sprintf(
			"https://api.henrikdev.xyz/valorant/v3/by-puuid/matches/%s/%s?size=%d",
			url.PathEscape(region),
			url.PathEscape(puuid),
			pageSize,
		)
		if mode != "all" {
			v3URL += "&mode=" + url.QueryEscape(mode)
		}
		if m, status, err := fetchHenrikPage(v3URL); err == nil {
			newMatches = append(newMatches, m...)
			lastPageCount = len(m)
			fetchFailed = false
		} else if status == http.StatusTooManyRequests {
			rateLimited = true
			fetchFailed = true
		} else {
			fetchFailed = true
		}
	}

	if len(newMatches) > 0 {
		upsertCachedMatches(puuid, newMatches)
	}

	var finalMatches []map[string]interface{}
	if mongoClient != nil {
		col := mongoClient.Database("valorant").Collection("matches")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if len(newMatches) > 0 {
			writeModels := make([]mongo.WriteModel, 0, len(newMatches))
			for _, m := range newMatches {
				matchID, modeID, gameStart, puuids := detector.ExtractMatchMeta(m)
				if matchID == "" {
					continue
				}
				doc := stripHeavyMatchFields(m)
				doc["_mode_id"] = modeID
				doc["_game_start"] = gameStart
				doc["_puuids"] = puuids

				filter := bson.M{
					"$or": []bson.M{
						{"metadata.matchid": matchID},
						{"metadata.match_id": matchID},
					},
				}
				model := mongo.NewUpdateOneModel().
					SetFilter(filter).
					SetUpdate(bson.M{"$set": doc}).
					SetUpsert(true)
				writeModels = append(writeModels, model)
			}
			if len(writeModels) > 0 {
				_, _ = col.BulkWrite(ctx, writeModels, options.BulkWrite().SetOrdered(false))
			}

			var nameEntries []nameHistoryEntry
			for _, m := range newMatches {
				if pm := detector.ParseMatch(m); pm != nil {
					for _, p := range pm.Players {
						if p.PUUID != "" && p.Name != "" {
							nameEntries = append(nameEntries, nameHistoryEntry{
								PUUID:  p.PUUID,
								Name:   p.Name,
								Tag:    p.Tag,
								Region: region,
							})
						}
					}
				}
			}
			if len(nameEntries) > 0 {
				recordPlayerNames(ctx, nameEntries)
			}
		}

		dbMatches := queryDBMatches(ctx, puuid, mode, limit)
		if len(dbMatches) > 0 {
			finalMatches = mergeUniqueMatches(dbMatches, getCachedMatches(puuid))
		}
		if start == 0 && !rateLimited && len(newMatches) > 0 {
			now := time.Now().Unix()
			setPlayerSyncTime(ctx, puuid, mode, now)
			syncedAt = now
		} else if syncedAt == 0 {
			syncedAt = getPlayerSyncTime(ctx, puuid, mode)
		}
	}

	if len(finalMatches) == 0 {
		finalMatches = getCachedMatches(puuid)
	}
	if len(finalMatches) == 0 {
		finalMatches = newMatches
	}

	analysis := detector.AnalyzeMatches(finalMatches, puuid, mode)

	if mongoClient != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		enrichAnalysisWithNameHistory(ctx, puuid, &analysis)
		cancel()
	}

	nextStart, hasMore := computePaginationState(start, pages, pageSize, lastPageCount, len(newMatches), analysis.MatchesCount, fetchFailed)

	warning := ""
	if rateLimited {
		if analysis.MatchesCount > 0 {
			warning = "API 요청 제한(Rate Limit)으로 최신 매치를 일부 가져오지 못해 저장된 전적 기준으로 분석했습니다."
		} else {
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "API 요청 제한(Rate Limit)에 걸렸습니다. 잠시 후 다시 시도해주세요."})
			return
		}
	} else if fetchFailed {
		if len(newMatches) == 0 {
			warning = "외부 전적 서버 응답이 지연되어 추가 매치를 불러오지 못했습니다. 잠시 후 '이전 전적 더 불러오기'를 다시 눌러주세요."
		} else {
			warning = "일부 페이지 응답 지연으로 모든 매치를 가져오지 못했습니다. 아래 버튼으로 이어서 불러올 수 있습니다."
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"matchesCount":        analysis.MatchesCount,
		"modeFilter":          analysis.ModeFilter,
		"abusingDetected":     analysis.AbusingDetected,
		"targetPreviousNames": analysis.TargetPreviousNames,
		"summary":             analysis.Summary,
		"details":             analysis.Details,
		"players":             analysis.Players,
		"history":             analysis.History,
		"fromCache":           false,
		"lastSyncedAt":        syncedAt,
		"fetchedNewCount":     len(newMatches),
		"nextStart":           nextStart,
		"hasMore":             hasMore,
		"rateLimited":         rateLimited,
		"warning":             warning,
	})
}

func stripHeavyMatchFields(m map[string]interface{}) bson.M {
	doc := make(bson.M, len(m)+3)
	for k, v := range m {
		switch k {
		case "rounds", "kills", "observers", "coaches":
			continue
		default:
			doc[k] = v
		}
	}
	return doc
}

func computePaginationState(start, pages, pageSize, lastPageCount, fetchedCount, totalAnalyzed int, fetchFailed bool) (int, bool) {
	if fetchFailed {
		if fetchedCount == 0 {
			return start, true
		}
		return start + fetchedCount, true
	}
	hasMore := lastPageCount >= pageSize || fetchedCount >= pages*pageSize
	nextStart := start + pages*pageSize
	if start == 0 && totalAnalyzed > nextStart {
		nextStart = totalAnalyzed
	}
	return nextStart, hasMore
}

type pageResult struct {
	matches []map[string]interface{}
	status  int
	err     error
}

func fetchPagesConcurrently(region, puuid, mode string, start, pages, pageSize int) []pageResult {
	results := make([]pageResult, pages)
	var wg sync.WaitGroup
	for i := 0; i < pages; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			offset := start + idx*pageSize
			u := fmt.Sprintf(
				"https://api.henrikdev.xyz/valorant/v4/by-puuid/matches/%s/pc/%s?size=%d&start=%d",
				url.PathEscape(region),
				url.PathEscape(puuid),
				pageSize,
				offset,
			)
			if mode != "all" {
				u += "&mode=" + url.QueryEscape(mode)
			}
			m, status, err := fetchHenrikPage(u)
			results[idx] = pageResult{matches: m, status: status, err: err}
		}(i)
	}
	wg.Wait()
	return results
}

func upsertCachedMatches(puuid string, matches []map[string]interface{}) {
	if puuid == "" || len(matches) == 0 {
		return
	}
	key := strings.ToLower(puuid)
	memMatchMu.Lock()
	defer memMatchMu.Unlock()

	existing, exists := memMatchCache[key]
	if !exists {
		if len(memMatchOrder) >= 100 {
			oldest := memMatchOrder[0]
			memMatchOrder = memMatchOrder[1:]
			delete(memMatchCache, oldest)
		}
		memMatchOrder = append(memMatchOrder, key)
	}
	merged := mergeUniqueMatches(existing, matches)
	if len(merged) > 200 {
		merged = merged[:200]
	}
	memMatchCache[key] = merged
}

func getCachedMatches(puuid string) []map[string]interface{} {
	key := strings.ToLower(puuid)
	memMatchMu.RLock()
	defer memMatchMu.RUnlock()
	list := memMatchCache[key]
	out := make([]map[string]interface{}, len(list))
	copy(out, list)
	return out
}

func mergeUniqueMatches(primary, extra []map[string]interface{}) []map[string]interface{} {
	seen := make(map[string]struct{}, len(primary)+len(extra))
	merged := make([]map[string]interface{}, 0, len(primary)+len(extra))
	for _, m := range primary {
		id, _, _, _ := detector.ExtractMatchMeta(m)
		if id != "" {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
		}
		merged = append(merged, m)
	}
	for _, m := range extra {
		id, _, _, _ := detector.ExtractMatchMeta(m)
		if id != "" {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
		}
		merged = append(merged, m)
	}
	return merged
}

func ensureMongoIndexes(client *mongo.Client) {
	if client == nil {
		return
	}
	indexesOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		db := client.Database("valorant")

		if _, err := db.Collection("matches").Indexes().CreateMany(ctx, []mongo.IndexModel{
			{
				Keys: bson.D{
					{Key: "_puuids", Value: 1},
					{Key: "_mode_id", Value: 1},
					{Key: "_game_start", Value: -1},
				},
			},
			{
				Keys: bson.D{
					{Key: "_puuids", Value: 1},
					{Key: "_game_start", Value: -1},
				},
			},
			{
				Keys:    bson.D{{Key: "metadata.match_id", Value: 1}},
				Options: options.Index().SetSparse(true),
			},
			{
				Keys:    bson.D{{Key: "metadata.matchid", Value: 1}},
				Options: options.Index().SetSparse(true),
			},
		}); err != nil {
			log.Printf("matches index error: %v", err)
		}

		if _, err := db.Collection("playerAccounts").Indexes().CreateMany(ctx, []mongo.IndexModel{
			{Keys: bson.D{{Key: "puuid", Value: 1}}},
			{Keys: bson.D{{Key: "nameLower", Value: 1}, {Key: "tagLower", Value: 1}}},
		}); err != nil {
			log.Printf("playerAccounts index error: %v", err)
		}

		if _, err := db.Collection("playerNameHistory").Indexes().CreateOne(ctx, mongo.IndexModel{
			Keys:    bson.D{{Key: "puuid", Value: 1}},
			Options: options.Index().SetUnique(true),
		}); err != nil {
			log.Printf("playerNameHistory index error: %v", err)
		}

		if _, err := db.Collection("playerSyncState").Indexes().CreateOne(ctx, mongo.IndexModel{
			Keys:    bson.D{{Key: "puuid", Value: 1}, {Key: "mode", Value: 1}},
			Options: options.Index().SetUnique(true),
		}); err != nil {
			log.Printf("playerSyncState index error: %v", err)
		}

		if _, err := db.Collection("playerMMR").Indexes().CreateOne(ctx, mongo.IndexModel{
			Keys:    bson.D{{Key: "puuid", Value: 1}},
			Options: options.Index().SetUnique(true),
		}); err != nil {
			log.Printf("playerMMR index error: %v", err)
		}
	})
}

func getPlayerSyncTime(ctx context.Context, puuid, mode string) int64 {
	if mongoClient == nil || puuid == "" {
		return 0
	}
	var doc struct {
		SyncedAt int64 `bson:"syncedAt"`
	}
	err := mongoClient.Database("valorant").Collection("playerSyncState").
		FindOne(ctx, bson.M{"puuid": puuid, "mode": mode}).
		Decode(&doc)
	if err != nil {
		return 0
	}
	return doc.SyncedAt
}

func setPlayerSyncTime(ctx context.Context, puuid, mode string, ts int64) {
	if mongoClient == nil || puuid == "" {
		return
	}
	_, _ = mongoClient.Database("valorant").Collection("playerSyncState").UpdateOne(
		ctx,
		bson.M{"puuid": puuid, "mode": mode},
		bson.M{"$set": bson.M{"puuid": puuid, "mode": mode, "syncedAt": ts}},
		options.Update().SetUpsert(true),
	)
}

func queryDBMatches(ctx context.Context, puuid, mode string, limit int) []map[string]interface{} {
	if mongoClient == nil || puuid == "" {
		return nil
	}
	col := mongoClient.Database("valorant").Collection("matches")

	queryFilter := bson.M{"_puuids": puuid}
	if mode != "all" {
		queryFilter["_mode_id"] = mode
	}

	findOpts := options.Find().
		SetSort(bson.D{{Key: "_game_start", Value: -1}}).
		SetLimit(int64(limit)).
		SetProjection(bson.M{"rounds": 0, "kills": 0, "observers": 0, "coaches": 0})

	cursor, err := col.Find(ctx, queryFilter, findOpts)
	if err != nil {
		log.Printf("queryDBMatches error: %v", err)
		return nil
	}
	defer cursor.Close(ctx)

	var dbMatches []map[string]interface{}
	if err := cursor.All(ctx, &dbMatches); err != nil {
		log.Printf("queryDBMatches decode error: %v", err)
		return nil
	}
	return dbMatches
}

func enrichAnalysisWithNameHistory(ctx context.Context, puuid string, analysis *detector.AnalysisResult) {
	if mongoClient == nil || analysis == nil {
		return
	}
	allPUUIDs := make([]string, 0, len(analysis.Players)+1)
	allPUUIDs = append(allPUUIDs, puuid)
	for _, p := range analysis.Players {
		if p.PUUID != "" {
			allPUUIDs = append(allPUUIDs, p.PUUID)
		}
	}
	knownMap := fetchKnownNamesMap(ctx, allPUUIDs)
	if len(knownMap) == 0 {
		return
	}
	targetCurrent := ""
	if len(analysis.History) > 0 {
		for _, part := range analysis.History[0].Participants {
			if part.IsTarget {
				targetCurrent = part.FullName
				break
			}
		}
	}
	analysis.TargetPreviousNames = mergePreviousNames(targetCurrent, analysis.TargetPreviousNames, knownMap[puuid])
	for i := range analysis.Players {
		analysis.Players[i].PreviousNames = mergePreviousNames(
			analysis.Players[i].Name,
			analysis.Players[i].PreviousNames,
			knownMap[analysis.Players[i].PUUID],
		)
	}
}

func isValidCronRequest(r *http.Request) bool {
	secret := strings.TrimSpace(os.Getenv("CRON_SECRET"))
	if secret == "" {
		return true
	}
	if r.Header.Get("Authorization") == "Bearer "+secret {
		return true
	}
	return r.URL.Query().Get("secret") == secret
}

func formatAccountRiotID(nameVal, tagVal interface{}) string {
	name, _ := nameVal.(string)
	tag, _ := tagVal.(string)
	name = strings.TrimSpace(name)
	tag = strings.TrimSpace(tag)
	if name == "" {
		return ""
	}
	if tag == "" {
		return name
	}
	return name + "#" + tag
}

func mergePreviousNames(currentRiotID string, existing, dbKnown []string) []string {
	combined := make([]string, 0, len(existing)+len(dbKnown))
	combined = append(combined, existing...)
	combined = append(combined, dbKnown...)
	return detector.CollectPreviousNames(currentRiotID, combined)
}

func recordPlayerNames(ctx context.Context, entries []nameHistoryEntry) int {
	if mongoClient == nil || len(entries) == 0 {
		return 0
	}

	dedup := make(map[string]nameHistoryEntry, len(entries))
	ordered := make([]nameHistoryEntry, 0, len(entries))
	for _, e := range entries {
		puuid := strings.TrimSpace(e.PUUID)
		name := strings.TrimSpace(e.Name)
		if puuid == "" || name == "" {
			continue
		}
		e.PUUID = puuid
		e.Name = name
		e.Tag = strings.TrimSpace(e.Tag)
		if _, exists := dedup[puuid]; !exists {
			ordered = append(ordered, e)
		}
		dedup[puuid] = e
	}
	if len(ordered) == 0 {
		return 0
	}

	col := mongoClient.Database("valorant").Collection("playerNameHistory")
	now := time.Now().Unix()

	const chunkSize = 1000
	for i := 0; i < len(ordered); i += chunkSize {
		end := i + chunkSize
		if end > len(ordered) {
			end = len(ordered)
		}
		models := make([]mongo.WriteModel, 0, end-i)
		for _, item := range ordered[i:end] {
			e := dedup[item.PUUID]
			riotID := e.Name
			if e.Tag != "" {
				riotID = e.Name + "#" + e.Tag
			}
			setFields := bson.M{
				"puuid":         e.PUUID,
				"currentName":   e.Name,
				"currentTag":    e.Tag,
				"currentRiotId": riotID,
				"updatedAt":     now,
			}
			if e.Region != "" {
				setFields["region"] = strings.ToLower(e.Region)
			}
			if e.Rank > 0 {
				setFields["lastRank"] = e.Rank
				setFields["lastTier"] = e.Tier
				setFields["lastRR"] = e.RR
			}

			update := bson.M{
				"$set":         setFields,
				"$setOnInsert": bson.M{"firstSeenAt": now},
				"$addToSet":    bson.M{"knownRiotIds": riotID},
			}
			model := mongo.NewUpdateOneModel().
				SetFilter(bson.M{"puuid": e.PUUID}).
				SetUpdate(update).
				SetUpsert(true)
			models = append(models, model)
		}
		if len(models) > 0 {
			_, _ = col.BulkWrite(ctx, models, options.BulkWrite().SetOrdered(false))
		}
	}

	return len(ordered)
}

func fetchKnownNamesMap(ctx context.Context, puuids []string) map[string][]string {
	if mongoClient == nil || len(puuids) == 0 {
		return nil
	}

	unique := make([]string, 0, len(puuids))
	seen := make(map[string]struct{}, len(puuids))
	for _, p := range puuids {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		unique = append(unique, p)
	}
	if len(unique) == 0 {
		return nil
	}

	col := mongoClient.Database("valorant").Collection("playerNameHistory")
	opts := options.Find().SetProjection(bson.M{"puuid": 1, "knownRiotIds": 1})
	cursor, err := col.Find(ctx, bson.M{"puuid": bson.M{"$in": unique}}, opts)
	if err != nil {
		return nil
	}
	defer cursor.Close(ctx)

	type historyDoc struct {
		PUUID        string   `bson:"puuid"`
		KnownRiotIDs []string `bson:"knownRiotIds"`
	}
	var docs []historyDoc
	if err := cursor.All(ctx, &docs); err != nil {
		return nil
	}

	out := make(map[string][]string, len(docs))
	for _, d := range docs {
		if d.PUUID != "" && len(d.KnownRiotIDs) > 0 {
			out[d.PUUID] = d.KnownRiotIDs
		}
	}
	return out
}

type henrikLeaderboardPlayer struct {
	PUUID        string `json:"puuid"`
	Name         string `json:"name"`
	Tag          string `json:"tag"`
	IsAnonymized bool   `json:"is_anonymized"`
	Rank         int    `json:"leaderboard_rank"`
	Tier         int    `json:"tier"`
	RR           int    `json:"rr"`
	Wins         int    `json:"wins"`
}

func fetchHenrikLeaderboard(region string, size int) (string, []henrikLeaderboardPlayer, int, error) {
	u := fmt.Sprintf(
		"https://api.henrikdev.xyz/valorant/v3/leaderboard/%s/pc?size=%d",
		url.PathEscape(region),
		size,
	)
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return "", nil, 0, err
	}
	if henrikAPIKey != "" {
		req.Header.Add("Authorization", henrikAPIKey)
	}

	resp, err := snapshotHTTPClient.Do(req)
	if err != nil {
		return "", nil, 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", nil, resp.StatusCode, fmt.Errorf("leaderboard upstream status %d", resp.StatusCode)
	}

	var payload struct {
		Data struct {
			UpdatedAt string                    `json:"updated_at"`
			Players   []henrikLeaderboardPlayer `json:"players"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return "", nil, resp.StatusCode, err
	}
	return payload.Data.UpdatedAt, payload.Data.Players, resp.StatusCode, nil
}

func getLeaderboard(c *gin.Context) {
	region := strings.ToLower(strings.TrimSpace(c.Param("region")))
	if !validLeaderboardRegions[region] {
		c.JSON(http.StatusBadRequest, gin.H{"error": "지원하지 않는 서버입니다. (kr, ap, na, eu, br, latam)"})
		return
	}

	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "100"))
	if limit < 10 {
		limit = 10
	} else if limit > 500 {
		limit = 500
	}

	const cacheTTL = 15 * time.Minute
	leaderboardCacheMu.RLock()
	cached, ok := leaderboardCache[region]
	leaderboardCacheMu.RUnlock()

	if ok && time.Since(cached.fetchedAt) < cacheTTL && len(cached.players) > 0 {
		n := limit
		if n > len(cached.players) {
			n = len(cached.players)
		}
		c.JSON(http.StatusOK, gin.H{
			"region":     region,
			"updatedAt":  cached.updatedAt,
			"totalCount": len(cached.players),
			"players":    cached.players[:n],
		})
		return
	}

	updatedAt, rawPlayers, status, err := fetchHenrikLeaderboard(region, 500)
	if err != nil {
		if status == http.StatusTooManyRequests {
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "API 요청 제한(Rate Limit)에 걸렸습니다. 잠시 후 다시 시도해주세요."})
			return
		}
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			c.JSON(status, gin.H{"error": "HenrikDev API 키가 유효하지 않습니다."})
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": "리더보드를 불러오지 못했습니다."})
		return
	}

	var entries []nameHistoryEntry
	var puuids []string
	for _, rp := range rawPlayers {
		if !rp.IsAnonymized && rp.PUUID != "" && rp.Name != "" {
			entries = append(entries, nameHistoryEntry{
				PUUID:  rp.PUUID,
				Name:   rp.Name,
				Tag:    rp.Tag,
				Region: region,
				Rank:   rp.Rank,
				Tier:   rp.Tier,
				RR:     rp.RR,
			})
			puuids = append(puuids, rp.PUUID)
		}
	}

	var knownMap map[string][]string
	if mongoClient != nil && len(entries) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		recordPlayerNames(ctx, entries)
		knownMap = fetchKnownNamesMap(ctx, puuids)
	}

	players := make([]LeaderboardPlayer, 0, len(rawPlayers))
	for _, rp := range rawPlayers {
		curID := formatAccountRiotID(rp.Name, rp.Tag)
		var prevNames []string
		if !rp.IsAnonymized && rp.PUUID != "" && knownMap != nil {
			prevNames = mergePreviousNames(curID, nil, knownMap[rp.PUUID])
		}
		players = append(players, LeaderboardPlayer{
			Rank:          rp.Rank,
			PUUID:         rp.PUUID,
			Name:          rp.Name,
			Tag:           rp.Tag,
			IsAnonymized:  rp.IsAnonymized,
			Tier:          rp.Tier,
			RR:            rp.RR,
			Wins:          rp.Wins,
			PreviousNames: prevNames,
		})
	}

	leaderboardCacheMu.Lock()
	leaderboardCache[region] = cachedLeaderboard{
		updatedAt: updatedAt,
		players:   players,
		fetchedAt: time.Now(),
	}
	leaderboardCacheMu.Unlock()

	n := limit
	if n > len(players) {
		n = len(players)
	}
	c.JSON(http.StatusOK, gin.H{
		"region":     region,
		"updatedAt":  updatedAt,
		"totalCount": len(players),
		"players":    players[:n],
	})
}

func snapshotLeaderboard(c *gin.Context) {
	if !isValidCronRequest(c.Request) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}

	region := strings.ToLower(strings.TrimSpace(c.DefaultQuery("region", "kr")))
	if !validLeaderboardRegions[region] {
		c.JSON(http.StatusBadRequest, gin.H{"error": "지원하지 않는 서버입니다."})
		return
	}

	size, _ := strconv.Atoi(c.DefaultQuery("size", "3000"))
	if size < 100 {
		size = 100
	} else if size > 5000 {
		size = 5000
	}

	_, rawPlayers, status, err := fetchHenrikLeaderboard(region, size)
	if err != nil {
		if status == http.StatusTooManyRequests {
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "API 요청 제한(Rate Limit)에 걸렸습니다."})
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": fmt.Sprintf("리더보드 스냅샷 조회 실패: %v", err)})
		return
	}

	entries := make([]nameHistoryEntry, 0, len(rawPlayers))
	for _, rp := range rawPlayers {
		if !rp.IsAnonymized && rp.PUUID != "" && rp.Name != "" {
			entries = append(entries, nameHistoryEntry{
				PUUID:  rp.PUUID,
				Name:   rp.Name,
				Tag:    rp.Tag,
				Region: region,
				Rank:   rp.Rank,
				Tier:   rp.Tier,
				RR:     rp.RR,
			})
		}
	}

	savedPlayers := 0
	snapshotAt := time.Now().Unix()
	if mongoClient != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		savedPlayers = recordPlayerNames(ctx, entries)
		_, _ = mongoClient.Database("valorant").Collection("leaderboardSnapshots").InsertOne(ctx, bson.M{
			"region":        region,
			"requestedSize": size,
			"totalFetched":  len(rawPlayers),
			"savedPlayers":  savedPlayers,
			"snapshotAt":    snapshotAt,
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"ok":            true,
		"region":        region,
		"requestedSize": size,
		"totalFetched":  len(rawPlayers),
		"savedPlayers":  savedPlayers,
		"dbConnected":   mongoClient != nil,
		"snapshotAt":    snapshotAt,
	})
}

func parseHenrikMMR(raw []byte, now int64) (*PlayerMMR, error) {
	var payload struct {
		Data struct {
			Current struct {
				Tier struct {
					ID   int    `json:"id"`
					Name string `json:"name"`
				} `json:"tier"`
				RR                   int `json:"rr"`
				LastChange           int `json:"last_change"`
				Elo                  int `json:"elo"`
				LeaderboardPlacement *struct {
					Rank int `json:"rank"`
				} `json:"leaderboard_placement"`
			} `json:"current"`
			Peak struct {
				Season struct {
					Short string `json:"short"`
				} `json:"season"`
				Tier struct {
					ID   int    `json:"id"`
					Name string `json:"name"`
				} `json:"tier"`
			} `json:"peak"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}

	lbRank := 0
	if payload.Data.Current.LeaderboardPlacement != nil {
		lbRank = payload.Data.Current.LeaderboardPlacement.Rank
	}

	return &PlayerMMR{
		CurrentTier:     payload.Data.Current.Tier.ID,
		CurrentTierName: payload.Data.Current.Tier.Name,
		RR:              payload.Data.Current.RR,
		LastChange:      payload.Data.Current.LastChange,
		Elo:             payload.Data.Current.Elo,
		LeaderboardRank: lbRank,
		PeakTier:        payload.Data.Peak.Tier.ID,
		PeakTierName:    payload.Data.Peak.Tier.Name,
		PeakSeason:      payload.Data.Peak.Season.Short,
		UpdatedAt:       now,
	}, nil
}

func writeMMRJSON(c *gin.Context, m PlayerMMR, fromCache bool) {
	c.JSON(http.StatusOK, gin.H{
		"currentTier":     m.CurrentTier,
		"currentTierName": m.CurrentTierName,
		"rr":              m.RR,
		"lastChange":      m.LastChange,
		"elo":             m.Elo,
		"leaderboardRank": m.LeaderboardRank,
		"peakTier":        m.PeakTier,
		"peakTierName":    m.PeakTierName,
		"peakSeason":      m.PeakSeason,
		"updatedAt":       m.UpdatedAt,
		"fromCache":       fromCache,
	})
}

func getPlayerMMR(c *gin.Context) {
	puuid := strings.TrimSpace(c.Param("puuid"))
	if puuid == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "puuid가 필요합니다."})
		return
	}

	region := strings.ToLower(strings.TrimSpace(c.DefaultQuery("region", "kr")))
	if !validLeaderboardRegions[region] {
		region = "kr"
	}
	refresh := strings.EqualFold(c.DefaultQuery("refresh", "false"), "true")

	const memCacheTTL = 15 * time.Minute
	const dbCacheTTL = int64(30 * 60)
	now := time.Now().Unix()

	if !refresh {
		mmrCacheMu.RLock()
		cached, ok := mmrCache[puuid]
		mmrCacheMu.RUnlock()
		if ok && time.Since(cached.fetchedAt) < memCacheTTL {
			writeMMRJSON(c, cached.data, true)
			return
		}
	}

	var staleDoc *PlayerMMR
	if mongoClient != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		var doc PlayerMMR
		err := mongoClient.Database("valorant").Collection("playerMMR").
			FindOne(ctx, bson.M{"puuid": puuid}).
			Decode(&doc)
		cancel()
		if err == nil {
			staleDoc = &doc
			if !refresh && doc.UpdatedAt > 0 && (now-doc.UpdatedAt) < dbCacheTTL {
				mmrCacheMu.Lock()
				mmrCache[puuid] = cachedMMR{data: doc, fetchedAt: time.Now()}
				mmrCacheMu.Unlock()
				writeMMRJSON(c, doc, true)
				return
			}
		}
	}

	apiURL := fmt.Sprintf(
		"https://api.henrikdev.xyz/valorant/v3/by-puuid/mmr/%s/pc/%s",
		url.PathEscape(region),
		url.PathEscape(puuid),
	)
	req, err := http.NewRequest(http.MethodGet, apiURL, nil)
	if err != nil {
		if staleDoc != nil {
			writeMMRJSON(c, *staleDoc, true)
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "MMR 요청 생성 중 오류가 발생했습니다."})
		return
	}
	if henrikAPIKey != "" {
		req.Header.Add("Authorization", henrikAPIKey)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		if staleDoc != nil {
			writeMMRJSON(c, *staleDoc, true)
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": "랭크 정보를 불러오지 못했습니다."})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		if staleDoc != nil {
			writeMMRJSON(c, *staleDoc, true)
			return
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "API 요청 제한(Rate Limit)에 걸렸습니다."})
			return
		}
		if resp.StatusCode == http.StatusNotFound {
			c.JSON(http.StatusNotFound, gin.H{"error": "랭크 정보를 찾을 수 없습니다."})
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": fmt.Sprintf("랭크 조회 실패 (%d)", resp.StatusCode)})
		return
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if staleDoc != nil {
			writeMMRJSON(c, *staleDoc, true)
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": "랭크 응답 읽기에 실패했습니다."})
		return
	}

	parsed, err := parseHenrikMMR(body, now)
	if err != nil {
		if staleDoc != nil {
			writeMMRJSON(c, *staleDoc, true)
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": "랭크 데이터 파싱에 실패했습니다."})
		return
	}

	mmrCacheMu.Lock()
	mmrCache[puuid] = cachedMMR{data: *parsed, fetchedAt: time.Now()}
	mmrCacheMu.Unlock()

	if mongoClient != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		setDoc := bson.M{
			"puuid":           puuid,
			"region":          region,
			"currentTier":     parsed.CurrentTier,
			"currentTierName": parsed.CurrentTierName,
			"rr":              parsed.RR,
			"lastChange":      parsed.LastChange,
			"elo":             parsed.Elo,
			"leaderboardRank": parsed.LeaderboardRank,
			"peakTier":        parsed.PeakTier,
			"peakTierName":    parsed.PeakTierName,
			"peakSeason":      parsed.PeakSeason,
			"updatedAt":       parsed.UpdatedAt,
		}
		_, _ = mongoClient.Database("valorant").Collection("playerMMR").UpdateOne(
			ctx,
			bson.M{"puuid": puuid},
			bson.M{"$set": setDoc},
			options.Update().SetUpsert(true),
		)
		cancel()
	}

	writeMMRJSON(c, *parsed, false)
}
