package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"

	"github.com/wjzhangq/claude-gateway/config"
	"github.com/wjzhangq/claude-gateway/internal/auth"
	"github.com/wjzhangq/claude-gateway/internal/db"
	"github.com/wjzhangq/claude-gateway/internal/handler"
	"github.com/wjzhangq/claude-gateway/internal/ipgeo"
	"github.com/wjzhangq/claude-gateway/internal/logger"
	"github.com/wjzhangq/claude-gateway/internal/middleware"
	"github.com/wjzhangq/claude-gateway/internal/migration"
	"github.com/wjzhangq/claude-gateway/internal/model"
	"github.com/wjzhangq/claude-gateway/internal/perftest"
	"github.com/wjzhangq/claude-gateway/internal/proxy"
	"github.com/wjzhangq/claude-gateway/internal/publicproxy"
	"github.com/wjzhangq/claude-gateway/internal/stats"
)

func main() {
	cfgPath := "config/config.yaml"
	if v := os.Getenv("CONFIG_PATH"); v != "" {
		cfgPath = v
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		log.Fatalf("failed to load config: %v", err)
	}

	logger.Init(cfg.Log.Level, cfg.Log.Format)
	logger.InitErrorLog(cfg.Log.Dir)
	logger.InitBackendLog(cfg.Log.Dir)
	logger.InitSlowQueryLog(cfg.Log.Dir)

	if err := os.MkdirAll("data", 0755); err != nil {
		logger.Fatalf("create data dir: %v", err)
	}

	database, err := db.Init(cfg.Database.Path, cfg.Database.SlowQueryThresholdMs)
	if err != nil {
		logger.Fatalf("failed to init database: %v", err)
	}
	defer database.Close()

	if cfg.Auth.AdminItcode != "" {
		if err := database.EnsureAdmin(cfg.Auth.AdminItcode); err != nil {
			logger.Warnf("ensure admin: %v", err)
		}
	}

	keyStore := auth.NewKeyStore()
	if err := loadKeyStore(database, keyStore); err != nil {
		logger.Fatalf("load key store: %v", err)
	}

	// Seed today's backend daily costs from daily_stats (for quota enforcement after restart)
	today := time.Now().Format("2006-01-02")
	if dailyCosts, err := database.GetUserDailyCostByDate(today); err != nil {
		logger.Warnf("init daily costs: %v", err)
	} else {
		keyStore.InitDailyCosts(today, dailyCosts)
		logger.Infof("init daily costs: loaded %d user records for %s", len(dailyCosts), today)
	}

	// Seed public provider monthly costs
	thisMonth := time.Now().Format("2006-01")
	if publicMonthlyCosts, err := database.GetPublicMonthlyCostByMonth(thisMonth); err != nil {
		logger.Warnf("init public monthly costs: %v", err)
	} else {
		keyStore.InitPublicMonthlyCosts(thisMonth, publicMonthlyCosts)
		logger.Infof("init public monthly costs: loaded %d (user, provider) records for %s", len(publicMonthlyCosts), thisMonth)
	}

	// Seed public provider monthly request counts
	if publicMonthlyRequests, err := database.GetPublicMonthlyRequestsByMonth(thisMonth); err != nil {
		logger.Warnf("init public monthly requests: %v", err)
	} else {
		keyStore.InitPublicMonthlyRequests(thisMonth, publicMonthlyRequests)
		logger.Infof("init public monthly requests: loaded %d (user, provider) records for %s", len(publicMonthlyRequests), thisMonth)
	}

	// Load quota overrides into KeyStore cache
	if overrides, err := database.ListUserQuotaOverrides(); err != nil {
		logger.Warnf("init quota overrides: %v", err)
	} else {
		keyStore.LoadQuotaOverrides(overrides)
		logger.Infof("init quota overrides: loaded %d records", len(overrides))
	}

	// One-time migration: import config.yaml user_daily_limits into user_quota_overrides
	if err := migration.MigrateConfigYamlQuotas(cfg, database, keyStore); err != nil {
		logger.Warnf("quota migration from config.yaml: %v", err)
	}

	codeStore := auth.NewCodeStore(cfg.Auth.CodeExpiry)
	sessionStore := auth.NewSessionStore("sessions.json")

	if cfg.Server.Mode == "release" {
		gin.SetMode(gin.ReleaseMode)
	}
	r := gin.New()
	r.Use(gin.Recovery())
	r.Use(middleware.RequestLogger())

	store := cookie.NewStore([]byte(cfg.Auth.SessionSecret))
	// Set default session options for non-remember-me logins
	store.Options(sessions.Options{
		Path:     "/",
		HttpOnly: true,  // 防止 XSS 攻击窃取 session
		MaxAge:   86400, // 1 day default (overridden to 7 days when remember_me=true)
		SameSite: http.SameSiteLaxMode,
		Secure:   false, // 生产环境应设为 true（需要 HTTPS）
	})
	r.Use(sessions.Sessions("gateway_session", store))
	r.Use(sessionLoader(sessionStore))

	collector := stats.NewCollector(database, keyStore, 4096)

	// Flush last_used_at and key costs from memory to DB every minute
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			// Flush last_used_at
			keyTimes := keyStore.FlushLastUsed()
			if len(keyTimes) > 0 {
				if err := database.BatchUpdateKeyLastUsedAt(keyTimes); err != nil {
					logger.Errorf("flush last_used_at: %v", err)
				}
			}
			// Flush accumulated key costs (backend + aws)
			costUpdates := keyStore.FlushCosts()
			if len(costUpdates) > 0 {
				dbUpdates := make([]db.KeyCostUpdate, len(costUpdates))
				for i, u := range costUpdates {
					dbUpdates[i] = db.KeyCostUpdate{
						KeyID:          u.KeyID,
						BackendCostAdd: u.BackendCostAdd,
						AWSCostAdd:     u.AWSCostAdd,
					}
				}
				if err := database.BatchUpdateKeyCosts(dbUpdates); err != nil {
					logger.Errorf("flush key costs: %v", err)
				}
			}
		}
	}()

	// Close any daily_stats gap left by downtime before the periodic aggregator
	// takes over — it only ever covers today and yesterday, so a restart that
	// skips a day would leave that date un-aggregated for good. Non-fatal: the
	// gateway still serves traffic with a stale rollup.
	if err := database.AggregateSinceLastRollup(); err != nil {
		logger.Errorf("daily stats catch-up: %v", err)
	}

	aggregator := stats.NewAggregator(database, cfg.UsageSync)
	aggregator.Start()

	// Reset daily cost counters at midnight
	go func() {
		for {
			// Calculate duration until next midnight
			now := time.Now()
			next := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 5, 0, now.Location())
			timer := time.NewTimer(time.Until(next))
			<-timer.C
			keyStore.ResetDailyCosts()
			// Reload quota overrides to clear expired temporary overrides
			if overrides, err := database.ListUserQuotaOverrides(); err != nil {
				logger.Warnf("midnight quota override reload: %v", err)
			} else {
				keyStore.LoadQuotaOverrides(overrides)
			}
			logger.Infof("daily cost counters reset for new day: %s", time.Now().Format("2006-01-02"))
		}
	}()

	lb := proxy.NewLoadBalancerWithConfig(cfg.Backends, cfg)
	proxyH := proxy.NewHandler(lb, collector, keyStore, cfg, cfg.ModelReplacements)
	if cfg.ValidateBackends {
		lb.ValidateBackends()
	}

	// ─── IP → city / HQ store ─────────────────────────────────────────
	// Tags backend + public usage records with client IP, city (filled in
	// out-of-band by `check --ip2region`), and whether the IP is a HQ/VPN address.
	ipGeoStore := ipgeo.New(cfg.IPGeo.CacheFile, cfg.IPGeo.HQCIDRs)
	proxyH.SetIPGeo(ipGeoStore)
	ipGeoStop := make(chan struct{})
	ipGeoStore.StartFlusher(30*time.Second, ipGeoStop)

	// ─── Public providers initialization ─────────────────────────────
	publicH := publicproxy.NewHandler(collector, keyStore, cfg)
	publicH.SetIPGeo(ipGeoStore)
	if len(cfg.PublicProviders) > 0 {
		var names []string
		for _, p := range cfg.PublicProviders {
			if p.Enabled {
				names = append(names, p.Name)
			}
		}
		if len(names) > 0 {
			logger.Infof("Public providers initialized: %s", strings.Join(names, ", "))
		}
	}

	authH := handler.NewAuthHandler(database, codeStore, sessionStore, &cfg.Auth, cfg)
	keyH := handler.NewAPIKeyHandler(database, keyStore)
	userH := handler.NewUserHandler(database, keyStore)
	statsH := handler.NewStatsHandler(database, cfg, keyStore)
	appH := handler.NewApplicationHandler(database, keyStore)
	awsStatsH := handler.NewAWSStatsHandler(database, cfg, keyStore)
	dbExplorerH := handler.NewDBExplorerHandler(database, keyStore, cfg)
	insightH := handler.NewInsightHandler(database, cfg)
	analyzeH := handler.NewAnalysisHandler(database, cfg.Analyze.MaxRetry)
	configH := handler.NewConfigHandler(cfgPath, cfg, func() error {
		newCfg, err := config.Load(cfgPath)
		if err != nil {
			return err
		}
		lb.UpdateBackends(newCfg.Backends)
		proxyH.UpdateModelReplacements(newCfg.ModelReplacements)
		proxyH.UpdateConfig(newCfg)
		publicH.UpdateConfig(newCfg)
		statsH.UpdateConfig(newCfg)
		awsStatsH.UpdateConfig(newCfg)
		insightH.UpdateConfig(newCfg)
		analyzeH.SetMaxRetry(newCfg.Analyze.MaxRetry)
		*cfg = *newCfg
		return nil
	})

	// ─── Performance test initialization ─────────────────────────────
	// No Bedrock invoker: the AWS channel is retired, so perf tests run
	// against backend and public providers only.
	perfRunner := perftest.NewRunner(lb, nil, cfg)
	perfTestH := handler.NewPerfTestHandler(database, perfRunner, cfg, lb)

	apiAuth := r.Group("/api/auth")
	{
		apiAuth.POST("/send-code", authH.SendCode)
		apiAuth.POST("/login", authH.Login)
		apiAuth.POST("/logout", authH.Logout)
	}

	// /v1/* — dispatch by channel attribute of the API key
	// Priority: public provider (model match) > aws/backend (channel)
	v1 := r.Group("/v1")
	v1.Use(middleware.AuthMiddleware(keyStore))
	{
		v1.Any("/*path", func(c *gin.Context) {
			ch, _ := c.Get("channel")
			keyPrefix, _ := c.Get("raw_api_key")
			path := "/v1" + c.Param("path")
			logger.Infof("v1 request: path=%s key=%s channel=%v", c.Param("path"), keyPrefix, ch)

			// For /models endpoint, return public models alongside channel models
			if strings.HasSuffix(path, "/models") && c.Request.Method == "GET" {
				var itcode string
				if ki, ok := c.Get(middleware.CtxKeyInfo); ok {
					if info, ok := ki.(*auth.KeyInfo); ok {
						itcode = info.Itcode
					}
				}
				publicModels := publicH.Models(itcode)
				serveModelsWithPublic(c, ch, proxyH, publicModels)
				return
			}

			// For mutation requests (POST), peek at the body to detect model
			if c.Request.Method == "POST" {
				body, err := io.ReadAll(c.Request.Body)
				if err != nil {
					c.JSON(400, gin.H{"error": "read request body failed"})
					return
				}

				var reqJSON struct {
					Model string `json:"model"`
				}
				if json.Unmarshal(body, &reqJSON) == nil && reqJSON.Model != "" {
					// Apply the key's locked model BEFORE public-provider routing,
					// so a locked model (e.g. a public Kimi model) can be matched and
					// routed to its provider. Without this, the lock only takes effect
					// inside the backend channel handler — too late to reach the public
					// provider routing below. ReplaceModelInBody is idempotent.
					var itcode string
					if ki, ok := c.Get(middleware.CtxKeyInfo); ok {
						if info, ok := ki.(*auth.KeyInfo); ok {
							itcode = info.Itcode
							if info.LockedModel != "" && info.LockedModel != reqJSON.Model {
								logger.Infof("applying locked model %s (was %s) before routing", info.LockedModel, reqJSON.Model)
								body = proxy.ReplaceModelInBody(body, reqJSON.Model, info.LockedModel)
								reqJSON.Model = info.LockedModel
							}
						}
					}

					if provider := publicH.MatchModel(reqJSON.Model, itcode); provider != nil {
						// Public spend counts toward the shared daily quota —
						// enforce it here since public routing bypasses the
						// backend channel's own check.
						if ki, ok := c.Get(middleware.CtxKeyInfo); ok && publicH.CheckDailyLimit(c, ki) {
							return
						}
						// Also enforce per-provider monthly limit if configured
						if ki, ok := c.Get(middleware.CtxKeyInfo); ok && publicH.CheckMonthlyLimit(c, ki, provider) {
							return
						}
						logger.Infof("routing to public provider %s for model %s", provider.Name, reqJSON.Model)
						publicH.Forward(c, path, body, reqJSON.Model, provider)
						return
					} else if publicH.IsPublicModel(reqJSON.Model) {
						c.JSON(403, gin.H{"error": "model access denied"})
						return
					}
				}

				// OpenAI Responses API (/v1/responses). A whitelisted model with
				// responses:true is forwarded as-is; responses:false is rejected.
				// Models outside the whitelist keep the Anthropic conversion.
				if strings.HasSuffix(path, "/responses") {
					proxyH.ServeResponses(c, body)
					return
				}

				// Restore body for the downstream channel handler
				c.Request.Body = io.NopCloser(bytes.NewReader(body))
			}

			// The AWS channel is retired; a key still marked channel=aws has no
			// upstream to reach.
			if ch == "aws" {
				c.JSON(http.StatusGone, gin.H{"error": gin.H{
					"type":    "invalid_request_error",
					"message": "the aws channel has been retired; please use a backend channel key",
				}})
				return
			}
			proxyH.Passthrough(c)
		})
	}

	// Public API (no auth required)
	r.POST("/api/check_key", keyH.CheckKey)

	// External API (API key auth)
	apiExternal := r.Group("/api/v1")
	apiExternal.Use(middleware.AuthMiddleware(keyStore))
	{
		apiExternal.GET("/quota", statsH.GetMyQuota)
		apiExternal.GET("/usage/by-ua", statsH.GetUsageByUA)
	}

	// User API routes (session auth)
	apiUser := r.Group("/api")
	apiUser.Use(middleware.SessionAuthMiddleware())
	{
		apiUser.GET("/me", authH.Me)
		apiUser.GET("/dashboard", statsH.GetMyDashboard)
		apiUser.GET("/keys", keyH.ListKeys)
		apiUser.POST("/keys", keyH.CreateKey)
		apiUser.PUT("/keys/:id/disable", keyH.DisableKey)
		apiUser.PUT("/keys/:id/enable", keyH.EnableKey)
		apiUser.PUT("/keys/:id/auto-downgrade", keyH.SetAutoDowngrade)
		apiUser.PUT("/keys/:id/rename", keyH.RenameKey)
		apiUser.PUT("/keys/:id/channel", keyH.SwitchChannel) // channel migration
		apiUser.PUT("/keys/:id/locked-model", keyH.SetLockedModel)
		apiUser.DELETE("/keys/:id", keyH.DeleteKey)
		apiUser.GET("/usage", statsH.GetMyUsage)
		apiUser.GET("/usage/daily", statsH.GetMyDailyStats)
		apiUser.GET("/usage/export", statsH.ExportMyUsage)
		apiUser.POST("/applications", appH.Submit)
		apiUser.GET("/applications", appH.ListMine)
	}

	// The per-user AWS API is gone with the channel. Historical AWS usage is
	// served read-only from the admin group below.

	// Quota override handler is shared by the session-authenticated admin API
	// (web console) and the API-key authenticated db group (scripts / skills).
	quotaH := handler.NewQuotaOverrideHandler(database, cfg, keyStore)

	adminAPI := r.Group("/admin/api")
	adminAPI.Use(middleware.SessionAuthMiddleware())
	adminAPI.Use(middleware.AdminRequired())
	{
		adminAPI.GET("/users", userH.ListUsers)
		adminAPI.GET("/users/search", userH.SearchUsers)
		adminAPI.GET("/users/:id", userH.GetUser)
		adminAPI.POST("/users", userH.CreateUser)
		adminAPI.PUT("/users/:id", userH.UpdateUser)
		adminAPI.PUT("/users/:id/itcode", userH.UpdateItcode)
		adminAPI.GET("/keys", keyH.AdminListKeys)
		adminAPI.POST("/keys", keyH.AdminCreateKey)
		adminAPI.PUT("/keys/:id/rename", keyH.RenameKey)
		adminAPI.PUT("/keys/:id/channel", keyH.AdminSwitchChannel)
		adminAPI.PUT("/keys/:id/transfer", keyH.TransferKey)
		adminAPI.PUT("/keys/:id/locked-model", keyH.AdminSetLockedModel)
		adminAPI.GET("/usage", statsH.GetUsage)
		adminAPI.GET("/usage/export", statsH.ExportUsage)
		adminAPI.GET("/usage/daily", statsH.GetDailyStats)
		adminAPI.GET("/usage/user-daily", statsH.GetUserDailyCostRanking)
		adminAPI.GET("/backends/stats", statsH.GetBackendStats)
		adminAPI.GET("/public/providers/:provider/top-users", statsH.GetPublicProviderUsers)
		adminAPI.GET("/backends/status", func(c *gin.Context) {
			backends := lb.GetBackends()
			for i := range backends {
				backends[i].DailyLimit = cfg.LookupBackendDailyLimit(backends[i].Name)
			}
			c.JSON(200, backends)
		})

		// Add one upstream key at runtime. The backend joins the rotation
		// immediately and shares the per-host connection pool. This does NOT
		// write config.yaml: a restart loses it unless the file is updated too.
		adminAPI.POST("/backends", func(c *gin.Context) {
			var req struct {
				Name       string `json:"name"`
				URL        string `json:"url"`
				APIKey     string `json:"api_key"`
				Weight     int    `json:"weight"`
				QuotaReset string `json:"quota_reset"`
			}
			if err := c.ShouldBindJSON(&req); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			if req.Weight <= 0 {
				req.Weight = 1
			}
			err := lb.AddBackend(config.BackendAPI{
				Name:       req.Name,
				URL:        req.URL,
				APIKey:     req.APIKey,
				Weight:     req.Weight,
				Enabled:    true,
				QuotaReset: req.QuotaReset,
			})
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			c.JSON(http.StatusCreated, gin.H{
				"name":   req.Name,
				"note":   "runtime only; update config.yaml to survive a restart",
				"status": "added",
			})
		})

		// Park or restore one backend by name. The entry and its counters are
		// kept either way.
		adminAPI.POST("/backends/:name/disable", func(c *gin.Context) {
			var req struct {
				Reason string `json:"reason"`
			}
			_ = c.ShouldBindJSON(&req)
			name := c.Param("name")
			if err := lb.SetBackendEnabled(name, false); err != nil {
				c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
				return
			}
			logger.Infof("backend %s disabled via admin API (reason=%q)", name, req.Reason)
			c.JSON(http.StatusOK, gin.H{"name": name, "status": "disabled"})
		})

		adminAPI.POST("/backends/:name/enable", func(c *gin.Context) {
			name := c.Param("name")
			if err := lb.SetBackendEnabled(name, true); err != nil {
				c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
				return
			}
			logger.Infof("backend %s re-enabled via admin API", name)
			c.JSON(http.StatusOK, gin.H{"name": name, "status": "enabled"})
		})
		adminAPI.GET("/groups", statsH.GetGroups)
		adminAPI.GET("/groups/stats", statsH.GetGroupStats)
		adminAPI.GET("/applications", appH.ListAll)
		adminAPI.PUT("/applications/:id/review", appH.Review)
		adminAPI.GET("/config/limits", configH.GetLimits)
		adminAPI.PUT("/config/limits", configH.UpdateLimits)
		adminAPI.POST("/perftest/run", perfTestH.StartRun)
		adminAPI.GET("/perftest/run/:id", perfTestH.GetRun)
		adminAPI.GET("/perftest/run/:id/stream", perfTestH.StreamProgress)
		adminAPI.GET("/perftest/runs", perfTestH.ListRuns)
		adminAPI.GET("/perftest/options", perfTestH.GetOptions)
		adminAPI.DELETE("/perftest/run/:id", perfTestH.CancelRun)

		// Insight: usage ranking, per-user report, org tagging (migrated from sky-insight)
		adminAPI.GET("/insight/ranking", insightH.GetRanking)
		adminAPI.GET("/insight/user/:id", insightH.GetUserInsight)
		adminAPI.GET("/insight/org", insightH.GetOrgList)
		adminAPI.PUT("/insight/org/:id", insightH.UpdateOrgTag)
		adminAPI.PUT("/insight/org/:id/leader", insightH.UpdateOrgLeader)
		adminAPI.POST("/insight/org/batch", insightH.BatchUpdateOrgTags)
		adminAPI.GET("/insight/attribution", insightH.GetAttribution)
		adminAPI.GET("/insight/abuse", insightH.GetAbuseInsight)

		// Quota overrides: per-user backend daily spend cap stored in DB
		adminAPI.GET("/quota/overrides", quotaH.List)
		adminAPI.PUT("/quota/overrides/:itcode", quotaH.Upsert)
		adminAPI.DELETE("/quota/overrides/:itcode", quotaH.Delete)
	}

	// Admin AWS API — read-only history. The channel is retired, so nothing
	// here can enable it, issue keys for it, or write new usage; these routes
	// exist to query the rows already in aws_usage_logs / aws_daily_stats.
	adminAWS := r.Group("/admin/api/aws")
	adminAWS.Use(middleware.SessionAuthMiddleware())
	adminAWS.Use(middleware.AdminRequired())
	{
		adminAWS.GET("/usage", awsStatsH.GetUsage)
		adminAWS.GET("/usage/daily", awsStatsH.GetDailyStats)
		adminAWS.GET("/usage/user-daily", awsStatsH.GetUserDailyCostRanking)
		adminAWS.GET("/usage/user-monthly", awsStatsH.GetUserMonthlyCostRanking)
		adminAWS.GET("/bedrock/stats", awsStatsH.GetBedrockStats)
	}

	// DB Explorer API (admin API key auth)
	dbAPI := r.Group("/admin/api/db")
	dbAPI.Use(dbExplorerH.AdminAPIKeyAuth())
	{
		dbAPI.GET("/schema", dbExplorerH.GetSchema)
		dbAPI.POST("/query", dbExplorerH.ExecuteQuery)
		dbAPI.GET("/errors/recent", dbExplorerH.GetRecentErrors)
		dbAPI.GET("/logs/recent", dbExplorerH.GetRecentLogs)

		// Quota read + adjust. Writes go through the same handlers the web
		// console uses, so the in-process override cache stays in sync — a
		// direct SQL UPDATE would not take effect until midnight or restart.
		dbAPI.GET("/quota/status", quotaH.Status)
		dbAPI.GET("/quota/overrides", quotaH.List)
		dbAPI.PUT("/quota/overrides/:itcode", quotaH.Upsert)
		dbAPI.DELETE("/quota/overrides/:itcode", quotaH.Delete)
	}

	// Backend quota sync API (session_secret auth, called by cmd/check)
	r.POST("/admin/api/backends/quota", func(c *gin.Context) {
		raw := c.GetHeader("Authorization")
		raw = strings.TrimPrefix(raw, "Bearer ")
		raw = strings.TrimPrefix(raw, "bearer ")
		if raw == "" || raw != cfg.Auth.SessionSecret {
			c.JSON(401, gin.H{"error": "unauthorized"})
			return
		}

		var req struct {
			Backends []struct {
				Name      string  `json:"name"`
				Exhausted bool    `json:"exhausted"`
				Limit     float64 `json:"limit"`
				Usage     float64 `json:"usage"`
				Operator  bool    `json:"operator"`
			} `json:"backends"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}

		results := make([]gin.H, 0, len(req.Backends))
		for _, b := range req.Backends {
			var found bool
			if b.Operator {
				found = lb.SetOperatorExhausted(b.Name, b.Exhausted)
			} else {
				found = lb.SetQuotaStatus(b.Name, b.Exhausted, b.Limit, b.Usage)
			}
			results = append(results, gin.H{"name": b.Name, "found": found, "exhausted": b.Exhausted})
		}
		c.JSON(200, gin.H{"updated": results})
	})

	// Backend health sync API (session_secret auth, called by cmd/check --health)
	r.POST("/admin/api/backends/health", func(c *gin.Context) {
		raw := c.GetHeader("Authorization")
		raw = strings.TrimPrefix(raw, "Bearer ")
		raw = strings.TrimPrefix(raw, "bearer ")
		if raw == "" || raw != cfg.Auth.SessionSecret {
			c.JSON(401, gin.H{"error": "unauthorized"})
			return
		}

		var req struct {
			Backends []struct {
				Name         string  `json:"name"`
				Healthy      bool    `json:"healthy"`
				LatencyMs    int64   `json:"latency_ms"`
				Error        string  `json:"error"`
				ObservedCode int     `json:"observed_code"`  // optional: HTTP code the probe saw
				RetryAfter   string  `json:"retry_after"`    // optional: raw Retry-After header
				ProbeCostUSD float64 `json:"probe_cost_usd"` // optional: cost of an inference probe
				KeyRotated   bool    `json:"key_rotated"`    // optional: reset auth-quarantine backoff
			} `json:"backends"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}

		// Record only. Reachability is applied by the in-process probe, which
		// calls SetHealthStatusDetailed directly. Applying this payload would
		// let a leftover check --health crontab overwrite isolation and 403 rest.
		results := make([]gin.H, 0, len(req.Backends))
		for _, b := range req.Backends {
			log.Printf("[health] record only name=%s healthy=%v code=%d latency_ms=%d retry_after=%q probe_cost=%.4f key_rotated=%v err=%s",
				b.Name, b.Healthy, b.ObservedCode, b.LatencyMs, b.RetryAfter, b.ProbeCostUSD, b.KeyRotated, b.Error)
			results = append(results, gin.H{"name": b.Name, "recorded": true, "healthy": b.Healthy})
		}
		c.JSON(200, gin.H{"updated": results})
	})

	// Per-backend observability metrics (feature 003, US12): isolation-by-code,
	// failsafe promotions, probe cost, per-state dwell, first-403 calibration.
	r.GET("/admin/api/backends/metrics", func(c *gin.Context) {
		raw := c.GetHeader("Authorization")
		raw = strings.TrimPrefix(raw, "Bearer ")
		raw = strings.TrimPrefix(raw, "bearer ")
		if raw == "" || raw != cfg.Auth.SessionSecret {
			c.JSON(401, gin.H{"error": "unauthorized"})
			return
		}
		c.JSON(200, gin.H{"backends": lb.Metrics()})
	})

	// IP → city cache management (session_secret auth, called by cmd/check --ip2region).
	// GET returns public IPs that have no city yet; POST applies resolved cities.
	r.GET("/admin/api/ipgeo/unresolved", func(c *gin.Context) {
		raw := c.GetHeader("Authorization")
		raw = strings.TrimPrefix(raw, "Bearer ")
		raw = strings.TrimPrefix(raw, "bearer ")
		if raw == "" || raw != cfg.Auth.SessionSecret {
			c.JSON(401, gin.H{"error": "unauthorized"})
			return
		}
		c.JSON(200, gin.H{"ips": ipGeoStore.Unresolved()})
	})
	r.POST("/admin/api/ipgeo/resolve", func(c *gin.Context) {
		raw := c.GetHeader("Authorization")
		raw = strings.TrimPrefix(raw, "Bearer ")
		raw = strings.TrimPrefix(raw, "bearer ")
		if raw == "" || raw != cfg.Auth.SessionSecret {
			c.JSON(401, gin.H{"error": "unauthorized"})
			return
		}
		var req struct {
			Resolved []struct {
				IP   string `json:"ip"`
				City string `json:"city"`
			} `json:"resolved"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
		updated := 0
		for _, r := range req.Resolved {
			if r.City != "" {
				ipGeoStore.Resolve(r.IP, r.City)
				updated++
			}
		}
		// Persist immediately so a crash before the next tick does not lose the work.
		_ = ipGeoStore.Flush()
		c.JSON(200, gin.H{"updated": updated})
	})

	// Offline abuse-analysis queue (session_secret auth, called by cmd/check --analyze).
	// GET pulls not-yet-analyzed records; POST writes verdicts back and clears the queue.
	analyzeAuth := func(c *gin.Context) bool {
		raw := c.GetHeader("Authorization")
		raw = strings.TrimPrefix(raw, "Bearer ")
		raw = strings.TrimPrefix(raw, "bearer ")
		if raw == "" || raw != cfg.Auth.SessionSecret {
			c.JSON(401, gin.H{"error": "unauthorized"})
			return false
		}
		return true
	}
	r.GET("/admin/api/analyze/pending", func(c *gin.Context) {
		if !analyzeAuth(c) {
			return
		}
		analyzeH.GetPending(c)
	})
	r.POST("/admin/api/analyze/results", func(c *gin.Context) {
		if !analyzeAuth(c) {
			return
		}
		analyzeH.PostResults(c)
	})
	r.DELETE("/admin/api/analyze/pending/stale", func(c *gin.Context) {
		if !analyzeAuth(c) {
			return
		}
		analyzeH.PurgeOldPending(c)
	})

	// Serve frontend static files
	r.Static("/assets", "web/dist/assets")
	r.StaticFile("/favicon.ico", "web/dist/favicon.ico")
	r.NoRoute(func(c *gin.Context) {
		c.File("web/dist/index.html")
	})

	// Register SIGHUP before starting server to avoid race
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGHUP)
	go handleReload(sigCh, cfgPath, collector, aggregator,
		lb, proxyH, publicH, statsH, awsStatsH, insightH, analyzeH, database, keyStore, cfg)

	// Graceful shutdown handler
	shutdownCh := make(chan os.Signal, 1)
	signal.Notify(shutdownCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-shutdownCh
		logger.Infof("shutting down gracefully...")
		if err := sessionStore.Close(); err != nil {
			logger.Errorf("save sessions on shutdown: %v", err)
		} else {
			logger.Infof("sessions saved successfully")
		}
		os.Exit(0)
	}()

	addr := fmt.Sprintf(":%d", cfg.Server.Port)
	logger.Infof("Claude Gateway listening on %s", addr)
	if err := r.Run(addr); err != nil {
		logger.Fatalf("server error: %v", err)
	}
}

func loadKeyStore(database *db.DB, ks *auth.KeyStore) error {
	keys, err := database.ListAllActiveAPIKeys()
	if err != nil {
		return err
	}
	users, err := database.ListUsers()
	if err != nil {
		return err
	}
	userMap := make(map[int64]*model.User, len(users))
	for _, u := range users {
		userMap[u.ID] = u
	}
	apiKeys := make([]model.APIKey, len(keys))
	for i, k := range keys {
		apiKeys[i] = *k
	}
	logger.Infof("loadKeyStore: loading %d active keys, %d users", len(keys), len(users))
	ks.Load(apiKeys, userMap)
	return nil
}

func sessionLoader(sessionStore *auth.SessionStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		sess := sessions.Default(c)
		sessionID := sess.ID()

		// Check cookie-based session first
		uid := sess.Get("user_id")
		role := sess.Get("user_role")

		// If cookie session is empty, try to restore from SessionStore
		if uid == nil && sessionID != "" {
			if data, ok := sessionStore.Get(sessionID); ok {
				uid = data.UserID
				role = data.UserRole
				// Restore cookie session from SessionStore
				sess.Set("user_id", data.UserID)
				sess.Set("user_role", data.UserRole)
				_ = sess.Save()
				logger.Debugf("restored session from store: session_id=%s, user_id=%d", sessionID, data.UserID)
			}
		}

		if uid != nil {
			c.Set("session_user_id", uid)
			c.Set(middleware.CtxUserID, uid)
		}
		if role != nil {
			c.Set(middleware.CtxUserRole, role)
		}
		c.Next()
	}
}

// serveModelsWithPublic handles GET /v1/models by injecting public models into
// context before delegating to the backend handler, which picks up
// "extra_models" from the gin context and appends them to the response.
func serveModelsWithPublic(c *gin.Context, ch interface{}, proxyH *proxy.Handler, publicModels []gin.H) {
	// Inject public models into context for handlers to pick up
	c.Set("extra_models", publicModels)

	// The AWS channel is retired and has no model list to serve.
	if ch == "aws" {
		c.JSON(http.StatusGone, gin.H{"error": gin.H{
			"type":    "invalid_request_error",
			"message": "the aws channel has been retired; please use a backend channel key",
		}})
		return
	}
	proxyH.Models(c)
}

func handleReload(sigCh <-chan os.Signal, cfgPath string,
	collector *stats.Collector,
	aggregator *stats.Aggregator,
	lb *proxy.LoadBalancer, proxyH *proxy.Handler,
	publicH *publicproxy.Handler,
	statsH *handler.StatsHandler, awsStatsH *handler.AWSStatsHandler,
	insightH *handler.InsightHandler, analyzeH *handler.AnalysisHandler,
	database *db.DB, keyStore *auth.KeyStore, currentCfg *config.Config) {

	for range sigCh {
		logger.Infof("received SIGHUP, starting reload...")

		// Step 1: flush pending usage records
		logger.Infof("reload: flushing collector...")
		collector.Flush()

		// Step 2: aggregate daily stats
		logger.Infof("reload: aggregating daily stats...")
		aggregator.RunNow()

		// Step 3: reload config file
		logger.Infof("reload: loading config from %s", cfgPath)
		newCfg, err := config.Load(cfgPath)
		if err != nil {
			logger.Errorf("reload: failed to load config: %v — keeping old config", err)
			continue
		}

		// Step 4: apply new config
		lb.UpdateBackends(newCfg.Backends)
		proxyH.UpdateModelReplacements(newCfg.ModelReplacements)
		proxyH.UpdateConfig(newCfg)
		publicH.UpdateConfig(newCfg)
		statsH.UpdateConfig(newCfg)
		awsStatsH.UpdateConfig(newCfg)
		insightH.UpdateConfig(newCfg)
		analyzeH.SetMaxRetry(newCfg.Analyze.MaxRetry)

		// Step 5: reload key store
		if err := loadKeyStore(database, keyStore); err != nil {
			logger.Errorf("reload: failed to reload key store: %v", err)
		}

		*currentCfg = *newCfg
		logger.Infof("reload: completed successfully")
	}
}
