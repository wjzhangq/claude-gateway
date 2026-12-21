package handler

import (
	"context"
	"encoding/csv"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wjzhangq/claude-gateway/config"
	"github.com/wjzhangq/claude-gateway/internal/auth"
	"github.com/wjzhangq/claude-gateway/internal/db"
	"github.com/wjzhangq/claude-gateway/internal/logger"
	"github.com/wjzhangq/claude-gateway/internal/middleware"
	"github.com/wjzhangq/claude-gateway/internal/quota"
)

// StatsHandler serves usage statistics endpoints.
type StatsHandler struct {
	db       *db.DB
	config   *config.Config
	keyStore *auth.KeyStore
}

// heavyQuerySem is a global semaphore with capacity 1 to prevent concurrent
// heavy queries that could impact other endpoints.
var heavyQuerySem = make(chan struct{}, 1)

func NewStatsHandler(database *db.DB, cfg *config.Config, keyStore *auth.KeyStore) *StatsHandler {
	return &StatsHandler{db: database, config: cfg, keyStore: keyStore}
}

// GetUsage godoc: GET /admin/api/usage
// Query params: user_id, start_date (YYYY-MM-DD), end_date, model, backend, page, page_size
func (h *StatsHandler) GetUsage(c *gin.Context) {
	userID, _ := strconv.ParseInt(c.Query("user_id"), 10, 64)
	start := c.Query("start_date")
	end := c.Query("end_date")
	model := c.Query("model")
	backend := c.Query("backend")
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))

	logs, total, err := h.db.ListUsageLogs(userID, start, end, model, backend, page, pageSize)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"total":     total,
		"page":      page,
		"page_size": pageSize,
		"logs":      logs,
	})
}

// GetDailyStats godoc: GET /admin/api/usage/daily
func (h *StatsHandler) GetDailyStats(c *gin.Context) {
	userID, _ := strconv.ParseInt(c.Query("user_id"), 10, 64)
	start := c.Query("start_date")
	end := c.Query("end_date")
	model := c.Query("model")

	stats, err := h.db.GetDailyStats(userID, start, end, model)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"stats": stats})
}

// backendStatWithLimit augments a db.BackendStat with the configured daily cap
// and the used percentage. DailyLimit is 0 when unlimited; UsedPct is nil in that
// case so the client can render the neutral "unlimited" treatment (FR-008, FR-010).
type backendStatWithLimit struct {
	*db.BackendStat
	DailyLimit float64  `json:"daily_limit"`
	UsedPct    *float64 `json:"used_pct"`
}

// fleetBudgetSummary is the top-level aggregate over all backends for the day.
type fleetBudgetSummary struct {
	DailyLimitTotal float64 `json:"daily_limit_total"` // sum of positive caps only (FR-004)
	UsedTotal       float64 `json:"used_total"`        // sum of cost across all backends (FR-005)
	UsedPct         float64 `json:"used_pct"`          // used_total / limit_total * 100, 0 when no caps
	HasUnlimited    bool    `json:"has_unlimited"`     // true if any backend lacks a positive cap (FR-009)
}

// GetBackendStats godoc: GET /admin/api/backends/stats
func (h *StatsHandler) GetBackendStats(c *gin.Context) {
	start := c.Query("start_date")
	end := c.Query("end_date")

	stats, err := h.db.GetBackendStats(start, end)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	rows := make([]backendStatWithLimit, len(stats))
	var summary fleetBudgetSummary
	for i, s := range stats {
		limit := h.config.LookupBackendDailyLimit(s.Backend)
		row := backendStatWithLimit{BackendStat: s, DailyLimit: limit}
		if limit > 0 {
			pct := s.CostUSD / limit * 100
			row.UsedPct = &pct
		}
		summary.UsedTotal += s.CostUSD
		rows[i] = row
	}

	// Fleet limit total covers every enabled backend's configured cap, not just
	// those with usage today — otherwise idle backends would drop out of the total
	// and 总上限 would understate the real budget.
	for i := range h.config.Backends {
		b := &h.config.Backends[i]
		if !b.Enabled {
			continue
		}
		if limit := h.config.LookupBackendDailyLimit(b.Name); limit > 0 {
			summary.DailyLimitTotal += limit
		} else {
			summary.HasUnlimited = true
		}
	}
	if summary.DailyLimitTotal > 0 {
		summary.UsedPct = summary.UsedTotal / summary.DailyLimitTotal * 100
	}

	c.JSON(http.StatusOK, gin.H{"stats": rows, "summary": summary})
}

// GetMyUsage godoc: GET /api/usage  (user's own stats, session or API key auth)
func (h *StatsHandler) GetMyUsage(c *gin.Context) {
	userID := c.GetInt64(middleware.CtxUserID)
	start := c.Query("start_date")
	end := c.Query("end_date")
	model := c.Query("model")
	backend := c.Query("backend")
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))

	logs, total, err := h.db.ListUsageLogs(userID, start, end, model, backend, page, pageSize)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"total":     total,
		"page":      page,
		"page_size": pageSize,
		"logs":      logs,
	})
}

// GetMyDailyStats godoc: GET /api/usage/daily
func (h *StatsHandler) GetMyDailyStats(c *gin.Context) {
	userID := c.GetInt64(middleware.CtxUserID)
	start := c.Query("start_date")
	end := c.Query("end_date")
	model := c.Query("model")

	stats, err := h.db.GetDailyStats(userID, start, end, model)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"stats": stats})
}

// PublicMonthlyLimit holds public provider monthly usage and limit info.
type PublicMonthlyLimit struct {
	Name     string  `json:"name"`
	LimitUSD float64 `json:"limit_usd"`
	UsedUSD  float64 `json:"used_usd"`
	LeftUSD  float64 `json:"left_usd"`
}

// GetMyDashboard godoc: GET /api/dashboard — returns quota and remaining balance for the current user.
func (h *StatsHandler) GetMyDashboard(c *gin.Context) {
	userID := c.GetInt64(middleware.CtxUserID)

	user, err := h.db.GetUserByID(userID)
	if err != nil || user == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "not authenticated"})
		return
	}

	// Effective backend daily limit — same resolution as proxy enforcement
	// (internal/quota): DB override first, then global backend_daily_max.
	// YAML user_daily_limits and users.daily_quota_usd are NOT consulted.
	effectiveBackendLimit := quota.ResolveBackendDaily(h.keyStore, userID, h.config.BackendDailyMax)

	backendUsed := h.keyStore.GetDailyCost(userID)
	backendRemaining := 0.0
	if effectiveBackendLimit > 0 {
		backendRemaining = effectiveBackendLimit - backendUsed
		if backendRemaining < 0 {
			backendRemaining = 0
		}
	}

	// Effective AWS daily limit = min(global aws_daily_max, per-user AWSDailyQuotaUSD), 0 = unlimited
	awsGlobalMax := h.config.AWS.AWSDailyMax
	awsUserMax := user.AWSDailyQuotaUSD
	var effectiveAWSLimit float64
	switch {
	case awsGlobalMax > 0 && awsUserMax > 0:
		if awsGlobalMax < awsUserMax {
			effectiveAWSLimit = awsGlobalMax
		} else {
			effectiveAWSLimit = awsUserMax
		}
	case awsGlobalMax > 0:
		effectiveAWSLimit = awsGlobalMax
	case awsUserMax > 0:
		effectiveAWSLimit = awsUserMax
	}

	awsUsed := h.keyStore.GetAWSDailyCost(userID)
	awsRemaining := 0.0
	if effectiveAWSLimit > 0 {
		awsRemaining = effectiveAWSLimit - awsUsed
		if awsRemaining < 0 {
			awsRemaining = 0
		}
	}

	// Public monthly limits for each enabled provider with a limit
	var publicMonthly []PublicMonthlyLimit
	if h.config != nil {
		for _, p := range h.config.PublicProviders {
			if !p.Enabled || p.MonthlyLimitUSD <= 0 {
				continue
			}
			used := h.keyStore.GetPublicMonthlyCost(userID, p.Name)
			left := p.MonthlyLimitUSD - used
			if left < 0 {
				left = 0
			}
			publicMonthly = append(publicMonthly, PublicMonthlyLimit{
				Name:     p.Name,
				LimitUSD: p.MonthlyLimitUSD,
				UsedUSD:  used,
				LeftUSD:  left,
			})
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"backend_daily_limit":     effectiveBackendLimit,
		"backend_daily_used":      backendUsed,
		"backend_daily_remaining": backendRemaining,
		"aws_daily_limit":         effectiveAWSLimit,
		"aws_daily_used":          awsUsed,
		"aws_daily_remaining":     awsRemaining,
		"public_monthly":          publicMonthly,
	})
}

// GetMyQuota godoc: GET /api/quota — API-key-authenticated quota + today's usage summary.
// Returns: itcode, backend daily limit/used/remaining, per-backend breakdown,
// and (if AWS enabled) AWS daily/monthly limit/used/remaining.
func (h *StatsHandler) GetMyQuota(c *gin.Context) {
	userID := c.GetInt64(middleware.CtxUserID)
	today := time.Now().Format("2006-01-02")

	user, err := h.db.GetUserByID(userID)
	if err != nil || user == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "not authenticated"})
		return
	}

	// ── Backend daily limit (mirrors proxy enforcement priority) ────────────────
	// Same resolution as proxy enforcement (internal/quota): DB override first,
	// then global backend_daily_max. YAML user_daily_limits and
	// users.daily_quota_usd are NOT consulted.
	backendLimit := quota.ResolveBackendDaily(h.keyStore, userID, h.config.BackendDailyMax)

	backendUsed := h.keyStore.GetDailyCost(userID)
	var backendRemaining float64
	if backendLimit > 0 {
		backendRemaining = backendLimit - backendUsed
		if backendRemaining < 0 {
			backendRemaining = 0
		}
	}

	// ── Per-backend breakdown ─────────────────────────────────────────────────
	backends, err := h.db.GetUserTodayBackendBreakdown(userID, today)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	resp := gin.H{
		"itcode":                  user.Itcode,
		"date":                    today,
		"backend_daily_limit":     backendLimit,
		"backend_daily_used":      backendUsed,
		"backend_daily_remaining": backendRemaining,
		"backends":                backends,
	}

	// ── AWS (only if enabled) ─────────────────────────────────────────────────
	if user.AWSEnabled {
		awsUsed := h.keyStore.GetAWSDailyCost(userID)

		awsGlobalMax := h.config.AWS.AWSDailyMax
		awsUserMax := user.AWSDailyQuotaUSD
		var awsLimit float64
		switch {
		case awsGlobalMax > 0 && awsUserMax > 0:
			if awsGlobalMax < awsUserMax {
				awsLimit = awsGlobalMax
			} else {
				awsLimit = awsUserMax
			}
		case awsGlobalMax > 0:
			awsLimit = awsGlobalMax
		case awsUserMax > 0:
			awsLimit = awsUserMax
		}

		var awsRemaining float64
		if awsLimit > 0 {
			awsRemaining = awsLimit - awsUsed
			if awsRemaining < 0 {
				awsRemaining = 0
			}
		}

		resp["aws_enabled"] = true
		resp["aws_daily_limit"] = awsLimit
		resp["aws_daily_used"] = awsUsed
		resp["aws_daily_remaining"] = awsRemaining
	}

	c.JSON(http.StatusOK, resp)
}

// ExportMyUsage godoc: GET /api/usage/export
// Query params: date (YYYY-MM-DD), model, backend
// Returns a CSV of the current user's usage logs for the given day.
func (h *StatsHandler) ExportMyUsage(c *gin.Context) {
	userID := c.GetInt64(middleware.CtxUserID)
	date := c.Query("date")
	if date == "" {
		date = time.Now().Format("2006-01-02")
	}
	model := c.Query("model")
	backend := c.Query("backend")

	logs, err := h.db.ListUsageLogsAll(userID, date, date, model, backend)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	filename := fmt.Sprintf("usage_%s.csv", date)
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", "attachment; filename="+filename)

	w := csv.NewWriter(c.Writer)
	_ = w.Write([]string{
		"id", "model", "backend",
		"input_tokens", "output_tokens", "total_tokens", "cost_usd",
		"status_code", "latency_ms", "is_openclaw", "is_downgraded", "ua", "error_reason", "created_at",
	})
	for _, l := range logs {
		isOC := "0"
		if l.IsOpenClaw {
			isOC = "1"
		}
		isDG := "0"
		if l.IsDowngraded {
			isDG = "1"
		}
		_ = w.Write([]string{
			strconv.FormatInt(l.ID, 10),
			l.Model,
			l.Backend,
			strconv.Itoa(l.InputTokens),
			strconv.Itoa(l.OutputTokens),
			strconv.Itoa(l.TotalTokens),
			strconv.FormatFloat(l.CostUSD, 'f', 8, 64),
			strconv.Itoa(l.StatusCode),
			strconv.FormatInt(l.Latency, 10),
			isOC,
			isDG,
			l.UA,
			l.ErrorReason,
			l.CreatedAt.Format("2006-01-02 15:04:05"),
		})
	}
	w.Flush()
}

// GetGroupStats godoc: GET /admin/api/groups/stats
func (h *StatsHandler) GetGroupStats(c *gin.Context) {
	start := c.Query("start_date")
	end := c.Query("end_date")

	stats, err := h.db.GetGroupStats(start, end)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	// Populate group names from config
	groupMap := make(map[int]string)
	for _, g := range h.config.Groups {
		groupMap[g.ID] = g.Name
	}
	for _, s := range stats {
		if name, ok := groupMap[s.GroupID]; ok {
			s.GroupName = name
		} else {
			s.GroupName = "unknown"
		}
	}

	c.JSON(http.StatusOK, gin.H{"stats": stats})
}

// GetUserDailyCostRanking godoc: GET /admin/api/usage/user-daily
func (h *StatsHandler) GetUserDailyCostRanking(c *gin.Context) {
	date := c.Query("date")
	if date == "" {
		date = time.Now().Format("2006-01-02")
	}
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "20"))

	result, err := h.db.GetUserDailyCostRanking(date, limit, h.config.RankingHiddenItcodes)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, result)
}

// ExportUsage godoc: GET /admin/api/usage/export
// Query params: user_id, date (YYYY-MM-DD), model, backend
// Returns a CSV file with all usage logs for the given day.
func (h *StatsHandler) ExportUsage(c *gin.Context) {
	userID, _ := strconv.ParseInt(c.Query("user_id"), 10, 64)
	date := c.Query("date")
	if date == "" {
		date = time.Now().Format("2006-01-02")
	}
	model := c.Query("model")
	backend := c.Query("backend")

	logs, err := h.db.ListUsageLogsAll(userID, date, date, model, backend)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	filename := fmt.Sprintf("usage_%s.csv", date)
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", "attachment; filename="+filename)

	w := csv.NewWriter(c.Writer)
	_ = w.Write([]string{
		"id", "user_id", "itcode", "api_key_id", "model", "backend",
		"input_tokens", "output_tokens", "total_tokens", "cost_usd",
		"status_code", "latency_ms", "is_openclaw", "is_downgraded", "ua", "error_reason", "created_at",
	})
	for _, l := range logs {
		isOC := "0"
		if l.IsOpenClaw {
			isOC = "1"
		}
		isDG := "0"
		if l.IsDowngraded {
			isDG = "1"
		}
		_ = w.Write([]string{
			strconv.FormatInt(l.ID, 10),
			strconv.FormatInt(l.UserID, 10),
			l.Itcode,
			strconv.FormatInt(l.APIKeyID, 10),
			l.Model,
			l.Backend,
			strconv.Itoa(l.InputTokens),
			strconv.Itoa(l.OutputTokens),
			strconv.Itoa(l.TotalTokens),
			strconv.FormatFloat(l.CostUSD, 'f', 8, 64),
			strconv.Itoa(l.StatusCode),
			strconv.FormatInt(l.Latency, 10),
			isOC,
			isDG,
			l.UA,
			l.ErrorReason,
			l.CreatedAt.Format("2006-01-02 15:04:05"),
		})
	}
	w.Flush()
}

// GetGroups godoc: GET /admin/api/groups
func (h *StatsHandler) GetGroups(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"groups": h.config.Groups})
}

// GetPublicProviderUsers godoc: GET /admin/api/public/providers/:provider/top-users
// Query: month=YYYY-MM (optional, defaults to current month), limit=N (optional, defaults to 20)
func (h *StatsHandler) GetPublicProviderUsers(c *gin.Context) {
	provider := c.Param("provider")
	if provider == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "provider required"})
		return
	}

	month := c.DefaultQuery("month", time.Now().Format("2006-01"))
	limit := 20
	if l := c.Query("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 {
			limit = parsed
		}
	}

	// Fast path: the current month is served from the in-memory counters that
	// also drive limit enforcement, avoiding a scan of usage_logs.
	users, ok, err := h.getPublicProviderUsersFromSnapshot(provider, month, limit)
	if err == nil && !ok {
		users, err = h.db.GetPublicProviderTopUsers(provider, month, limit)
	}
	if err != nil {
		logger.Errorf("get public provider top users: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "query failed"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"provider": provider,
		"month":    month,
		"users":    users,
	})
}

// getPublicProviderUsersFromSnapshot returns top users for a provider from the
// in-memory snapshot, sorted by CostUSD desc, Requests desc, UserID asc.
// ok is false when the snapshot covers a different month than requested
// (e.g. right at a month boundary); the caller should then fall back to the DB.
func (h *StatsHandler) getPublicProviderUsersFromSnapshot(provider, month string, limit int) (result []*db.PublicProviderUserCost, ok bool, err error) {
	snapMonth, costs, requests := h.keyStore.SnapshotPublicMonthlyUsage()
	if snapMonth != month {
		return nil, false, nil
	}

	type userEntry struct {
		userID   int64
		costUSD  float64
		requests int
	}
	// Union keys from both maps: failed requests add to requests but not costs,
	// and the DB query (COUNT(*) over usage_logs) includes those users too.
	byUser := make(map[int64]*userEntry)
	get := func(uid int64) *userEntry {
		e := byUser[uid]
		if e == nil {
			e = &userEntry{userID: uid}
			byUser[uid] = e
		}
		return e
	}
	for key, cost := range costs {
		if key.Provider == provider {
			get(key.UserID).costUSD = cost
		}
	}
	for key, n := range requests {
		if key.Provider == provider {
			get(key.UserID).requests = n
		}
	}
	entries := make([]*userEntry, 0, len(byUser))
	for _, e := range byUser {
		entries = append(entries, e)
	}

	// Sort by CostUSD desc, Requests desc, UserID asc
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].costUSD != entries[j].costUSD {
			return entries[i].costUSD > entries[j].costUSD
		}
		if entries[i].requests != entries[j].requests {
			return entries[i].requests > entries[j].requests
		}
		return entries[i].userID < entries[j].userID
	})

	// Apply limit
	if limit > 0 && len(entries) > limit {
		entries = entries[:limit]
	}

	for _, e := range entries {
		result = append(result, &db.PublicProviderUserCost{
			UserID:   e.userID,
			CostUSD:  e.costUSD,
			Requests: e.requests,
		})
	}

	// Batch lookup itcodes
	if len(result) > 0 {
		ids := make([]int64, len(result))
		for i, u := range result {
			ids[i] = u.UserID
		}
		itcodeMap, err := h.db.GetItcodesByIDs(ids)
		if err != nil {
			return nil, false, fmt.Errorf("get itcodes: %w", err)
		}
		for _, u := range result {
			if itcode, ok := itcodeMap[u.UserID]; ok {
				u.Itcode = itcode
			}
		}
	}

	return result, true, nil
}

// UpdateConfig replaces the config reference (used during reload).
func (h *StatsHandler) UpdateConfig(cfg *config.Config) {
	h.config = cfg
}

// parseUsageTime parses a time string in RFC3339 or "2006-01-02 15:04:05" format.
func parseUsageTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, fmt.Errorf("empty value")
	}

	// Try RFC3339 first
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}

	// Try "2006-01-02 15:04:05" format in local timezone
	return time.ParseInLocation("2006-01-02 15:04:05", s, time.Local)
}

// GetUsageByUA aggregates usage by ua for multiple itcodes in a time range.
// It streams CSV chunks, one per user, with a small sleep between users to
// spread DB load. A global semaphore (heavyQuerySem) allows only one such
// query at a time; concurrent callers get 429.
//
// GET /api/v1/usage/by-ua?itcodes=a,b&start=...&end=...
func (h *StatsHandler) GetUsageByUA(c *gin.Context) {
	// Parse and validate itcodes
	itcodesParam := c.Query("itcodes")
	if itcodesParam == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "itcodes is required"})
		return
	}

	// Split, trim, dedupe
	seen := make(map[string]bool)
	var itcodes []string
	for _, raw := range strings.Split(itcodesParam, ",") {
		normalized := db.NormalizeItcode(raw)
		if normalized != "" && !seen[normalized] {
			seen[normalized] = true
			itcodes = append(itcodes, normalized)
		}
	}

	// Enforce limits
	if len(itcodes) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no valid itcodes provided"})
		return
	}
	if len(itcodes) > 50 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "max 50 itcodes allowed"})
		return
	}

	// Parse time range
	startTime, err := parseUsageTime(c.Query("start"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid start: " + err.Error()})
		return
	}
	endTime, err := parseUsageTime(c.Query("end"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid end: " + err.Error()})
		return
	}
	if !endTime.After(startTime) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "end must be after start"})
		return
	}
	if endTime.Sub(startTime) > 24*time.Hour {
		c.JSON(http.StatusBadRequest, gin.H{"error": "time range cannot exceed 24 hours"})
		return
	}

	// Only one heavy query at a time across the process.
	select {
	case heavyQuerySem <- struct{}{}:
		defer func() { <-heavyQuerySem }()
	default:
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "another usage query is running, retry later"})
		return
	}

	// Resolve itcodes to user IDs. Unknown itcodes are skipped.
	type target struct {
		id     int64
		itcode string
	}
	var targets []target
	for _, ic := range itcodes {
		u, err := h.db.GetUserByItcode(ic)
		if err != nil {
			logger.Errorf("lookup user %q: %v", ic, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("lookup user %q: %v", ic, err)})
			return
		}
		if u != nil {
			targets = append(targets, target{id: u.ID, itcode: u.Itcode})
		}
	}

	// Stream CSV header
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Transfer-Encoding", "chunked")
	writer := csv.NewWriter(c.Writer)

	// Write header row
	if err := writer.Write([]string{"itcode", "ua", "input_tokens", "output_tokens", "cost_usd"}); err != nil {
		logger.Errorf("write header failed: %v", err)
		return
	}
	writer.Flush()
	if writer.Error() != nil {
		logger.Errorf("csv flush error: %v", writer.Error())
		return
	}

	// Per-target query with sleep between targets to spread DB load.
	delay := 50 * time.Millisecond
	for i, t := range targets {
		// Per-request context with cancellation
		reqCtx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Minute)

		// Query usage by UA for this user
		usages, err := h.db.GetUsageByUA(reqCtx, t.id, startTime.Format("2006-01-02 15:04:05"), endTime.Format("2006-01-02 15:04:05"))
		if err != nil {
			cancel()
			logger.Errorf("query user %d: %v", t.id, err)
			// Write error line to CSV instead of JSON after streaming started
			_ = writer.Write([]string{t.itcode, "", "0", "0", "0"})
			writer.Flush()
			return
		}

		// Write rows for this user
		for _, u := range usages {
			row := []string{
				t.itcode,
				u.UA,
				fmt.Sprintf("%d", u.InputTokens),
				fmt.Sprintf("%d", u.OutputTokens),
				fmt.Sprintf("%.6f", u.CostUSD),
			}
			if err := writer.Write(row); err != nil {
				cancel()
				break
			}
			writer.Flush()
			if writer.Error() != nil {
				cancel()
				logger.Errorf("csv flush error: %v", writer.Error())
				return
			}
			// Also check context cancellation
			if reqCtx.Err() != nil {
				cancel()
				logger.Errorf("request context cancelled: %v", reqCtx.Err())
				return
			}
		}

		cancel()

		// Sleep between targets (except after the last one)
		if i < len(targets)-1 {
			time.Sleep(delay)
		}
	}

	// Final flush
	writer.Flush()
	if writer.Error() != nil {
		logger.Errorf("final csv flush error: %v", writer.Error())
	}
}
