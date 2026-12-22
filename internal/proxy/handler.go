package proxy

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/wjzhangq/claude-gateway/config"
	"github.com/wjzhangq/claude-gateway/internal/auth"
	"github.com/wjzhangq/claude-gateway/internal/classify"
	"github.com/wjzhangq/claude-gateway/internal/ipgeo"
	"github.com/wjzhangq/claude-gateway/internal/logger"
	"github.com/wjzhangq/claude-gateway/internal/middleware"
	"github.com/wjzhangq/claude-gateway/internal/quota"
	"github.com/wjzhangq/claude-gateway/internal/sanitize"
	"github.com/wjzhangq/claude-gateway/internal/stats"
	"github.com/wjzhangq/claude-gateway/internal/tokenest"
	"github.com/wjzhangq/claude-gateway/internal/usage"
	"github.com/wjzhangq/claude-gateway/internal/websearch"
)

// Buffer pools for zero-allocation streaming.
var (
	// streamBufPool pools 4KB buffers for reading from upstream responses.
	streamBufPool = sync.Pool{
		New: func() interface{} {
			buf := make([]byte, streamReadBufSize)
			return &buf
		},
	}

	// bytesBufferPool pools bytes.Buffer for accumulating response bodies
	// (only used for error responses that need logging).
	bytesBufferPool = sync.Pool{
		New: func() interface{} {
			return new(bytes.Buffer)
		},
	}

	// partialBufPool pools byte slices for SSE line parsing.
	partialBufPool = sync.Pool{
		New: func() interface{} {
			buf := make([]byte, 0, 8192)
			return &buf
		},
	}
)

// Handler forwards requests to upstream Claude backends.
type Handler struct {
	lb                *LoadBalancer
	collector         *stats.Collector
	keyStore          *auth.KeyStore
	config            *config.Config
	mu                sync.RWMutex
	modelReplacements map[string]string
	fallbackClient    *http.Client
	ipGeo             *ipgeo.Store

	// Web-search simulation (backend channel). webSearchCfg is the current
	// config; searchProvider is a lazily-built client rebuilt when the config
	// changes. Both are guarded by mu.
	webSearchCfg   config.WebSearchConfig
	searchProvider websearch.SearchProvider
}

func NewHandler(lb *LoadBalancer, collector *stats.Collector, keyStore *auth.KeyStore, cfg *config.Config, modelReplacements map[string]string) *Handler {
	h := &Handler{
		lb:                lb,
		collector:         collector,
		keyStore:          keyStore,
		config:            cfg,
		modelReplacements: modelReplacements,
		fallbackClient: &http.Client{
			Transport: GetMultiHostTransport(),
			Timeout:   5 * time.Minute,
		},
	}
	if cfg != nil {
		h.webSearchCfg = cfg.WebSearch
		if cfg.WebSearch.Enabled && cfg.WebSearch.SearchURL != "" {
			provider, err := websearch.NewSearchProvider(cfg.WebSearch)
			if err != nil {
				logger.Warnf("websearch: failed to create provider %q: %v", cfg.WebSearch.Provider, err)
			} else {
				h.searchProvider = provider
			}
		}
	}
	return h
}

// SetIPGeo attaches an IP → city/HQ store used to tag usage records. Nil-safe:
// when unset, usage records carry empty IP/city and is_hq=false.
func (h *Handler) SetIPGeo(s *ipgeo.Store) { h.ipGeo = s }

// detectOpenClaw checks if the request is from OpenClaw.
// Criteria: User-Agent contains "OpenAI/JS" AND first 320 bytes of body
// contain "role", "system", "openclaw" (case-insensitive) in order.
func detectOpenClaw(userAgent string, body []byte) bool {
	if !strings.Contains(userAgent, "OpenAI/JS") {
		return false
	}
	snippet := body
	if len(snippet) > 320 {
		snippet = snippet[:320]
	}
	s := strings.ToLower(string(snippet))
	i1 := strings.Index(s, "role")
	if i1 < 0 {
		return false
	}
	i2 := strings.Index(s[i1:], "system")
	if i2 < 0 {
		return false
	}
	i3 := strings.Index(s[i1+i2:], "openclaw")
	return i3 >= 0
}

// detectHermes checks if the request is from a Hermes client.
// Criteria: User-Agent contains "OpenAI/Python" AND first 320 bytes of body
// contain "hermes" (case-insensitive).
func detectHermes(userAgent string, body []byte) bool {
	if !strings.Contains(userAgent, "OpenAI/Python") {
		return false
	}
	snippet := body
	if len(snippet) > 320 {
		snippet = snippet[:320]
	}
	s := strings.ToLower(string(snippet))
	return strings.Contains(s, "hermes")
}

// isClaudeModel checks if the model name refers to a Claude model.
func isClaudeModel(model string) bool {
	m := strings.ToLower(model)
	return strings.Contains(m, "claude") ||
		strings.Contains(m, "sonnet") ||
		strings.Contains(m, "opus") ||
		strings.Contains(m, "haiku")
}

// isValidHealthModel reports whether an error on a request for this model should
// count against a Claude backend's health (US6, FR-015..FR-017). Only the
// sonnet/haiku/opus families are real signal for a Claude backend; errors on
// other/unknown models say nothing about the backend's ability to serve the
// traffic we actually route, so they must not eject or degrade it.
//
// An empty/undeterminable model returns true (count it): treating unknown as
// "ignore" risks keeping a genuinely broken backend routable, which is the
// worse failure (FR-017 documented default).
func isValidHealthModel(model string) bool {
	if strings.TrimSpace(model) == "" {
		return true
	}
	m := strings.ToLower(model)
	return strings.Contains(m, "sonnet") ||
		strings.Contains(m, "opus") ||
		strings.Contains(m, "haiku")
}

// stripThinkingSuffix maps a "-thinking" model pseudo-variant to its base model
// name. claude-cli appends "-thinking" (e.g. claude-sonnet-4-5-20250929-thinking)
// to signal extended thinking, but upstream distributors only register the base
// model, so the variant resolves to "No available channel" (503). Extended
// thinking is driven by the request's "thinking" body field, not the model name,
// so dropping the suffix preserves behaviour while routing to a real channel.
// Returns (base, true) when the suffix was present, else ("", false).
func stripThinkingSuffix(model string) (string, bool) {
	const suffix = "-thinking"
	if strings.HasSuffix(strings.ToLower(model), suffix) {
		return model[:len(model)-len(suffix)], true
	}
	return "", false
}

// parseUA extracts the UA product name from User-Agent header.
// - Takes the part before "/" (if exists)
// - Truncates to max 12 characters
// - If isOpenClaw is true, returns "openclaw" directly
// - If isHermes is true, returns "hermesclaw" directly
// - Returns lowercase
func parseUA(userAgent string, isOpenClaw, isHermes bool) string {
	if isOpenClaw {
		return "openclaw"
	}
	if isHermes {
		return "hermesclaw"
	}
	if userAgent == "" {
		return ""
	}
	ua := userAgent
	if idx := strings.Index(ua, "/"); idx > 0 {
		ua = ua[:idx]
	}
	if len(ua) > 12 {
		ua = ua[:12]
	}
	return strings.ToLower(ua)
}

// ctxBackendAllow restricts backend selection and failover to these names.
// A nil value means every routable backend is eligible.
const ctxBackendAllow = "backend_allow"

// ctxModelResolved marks a request whose model has already been resolved by
// resolveRequestModel, so forward does not apply replacements a second time.
const ctxModelResolved = "model_resolved"

func modelResolved(c *gin.Context) bool {
	if c == nil {
		return false
	}
	v, ok := c.Get(ctxModelResolved)
	if !ok {
		return false
	}
	resolved, _ := v.(bool)
	return resolved
}

func allowFrom(c *gin.Context) map[string]bool {
	if c == nil {
		return nil
	}
	v, ok := c.Get(ctxBackendAllow)
	if !ok || v == nil {
		return nil
	}
	allow, _ := v.(map[string]bool)
	return allow
}

// excludeExcept builds the PickExcluding set: everything outside allow, plus extra.
// A nil allow returns a copy of extra and does not constrain the fleet.
func excludeExcept(all []string, allow, extra map[string]bool) map[string]bool {
	ex := make(map[string]bool, len(all)+len(extra))
	for name, skip := range extra {
		if skip {
			ex[name] = true
		}
	}
	if allow == nil {
		return ex
	}
	for _, name := range all {
		if !allow[name] {
			ex[name] = true
		}
	}
	return ex
}

func (h *Handler) pickAllowed(c *gin.Context) *Backend {
	allow := allowFrom(c)
	if allow == nil {
		return h.lb.Pick()
	}
	if len(allow) == 0 {
		return nil
	}
	return h.lb.PickExcluding(excludeExcept(h.lb.GetBackendNames(), allow, nil))
}

func (h *Handler) routeFor(model, upstreamPath string) config.BackendRoute {
	h.mu.RLock()
	cfg := h.config
	h.mu.RUnlock()
	return cfg.RouteBackends(h.lb.GetBackendNames(), model, config.EndpointForPath(upstreamPath))
}

// topLevelModel returns the top-level "model" value and how many top-level
// "model" keys the body contains. Duplicate keys are ambiguous: gjson reads
// the first while many upstream parsers take the last, so callers reject them.
func topLevelModel(body []byte) (model string, count int) {
	res := gjson.ParseBytes(body)
	if !res.IsObject() {
		return "", 0
	}
	res.ForEach(func(k, v gjson.Result) bool {
		if k.String() == "model" {
			count++
			if count == 1 {
				model = v.String()
			}
		}
		return true
	})
	return model, count
}

// requestModel extracts the model from a request body. JSON bodies are read
// directly; multipart/form-data bodies (image edits/variations) carry the
// model as a form field, so the multipart parts are scanned without altering
// the original body.
func requestModel(contentType string, body []byte) string {
	if model := gjson.GetBytes(body, "model").String(); model != "" {
		return model
	}
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "multipart/form-data" {
		return ""
	}
	boundary := params["boundary"]
	if boundary == "" {
		return ""
	}
	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	for {
		part, err := reader.NextPart()
		if err != nil {
			return ""
		}
		if part.FormName() == "model" {
			value, _ := io.ReadAll(io.LimitReader(part, 512))
			part.Close()
			return strings.TrimSpace(string(value))
		}
		part.Close()
	}
}

// resolveRequestModel applies the key lock, strips a trailing "-thinking"
// pseudo-variant, then applies the first matching model_replacements pattern.
// It rejects bodies with duplicate model keys and verifies the resulting body
// carries the same model the router will authorize. hint is the model already
// extracted from the request (used verbatim for non-JSON multipart bodies,
// which cannot be rewritten in place).
func (h *Handler) resolveRequestModel(body []byte, locked, hint string) (string, []byte, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		if hint == "" {
			return "", body, nil
		}
		if locked != "" && locked != hint {
			return "", body, fmt.Errorf("locked model cannot be applied to a non-JSON request body")
		}
		h.mu.RLock()
		replacements := h.modelReplacements
		h.mu.RUnlock()
		for pattern, replacement := range replacements {
			if pattern != "" && strings.Contains(hint, pattern) && replacement != hint {
				return "", body, fmt.Errorf("model replacements cannot be applied to a non-JSON request body")
			}
		}
		return hint, body, nil
	}
	reqModel, count := topLevelModel(body)
	if count > 1 {
		return "", body, fmt.Errorf("request body has duplicate model fields")
	}
	if locked != "" && locked != reqModel {
		body = ReplaceModelInBody(body, reqModel, locked)
		reqModel = locked
	}
	if base, ok := stripThinkingSuffix(reqModel); ok {
		body = ReplaceModelInBody(body, reqModel, base)
		logger.Infof("thinking variant mapped to base model: %s -> %s", reqModel, base)
		reqModel = base
	}
	h.mu.RLock()
	replacements := h.modelReplacements
	h.mu.RUnlock()
	for pattern, replacement := range replacements {
		if pattern != "" && strings.Contains(reqModel, pattern) {
			body = ReplaceModelInBody(body, reqModel, replacement)
			reqModel = replacement
			break
		}
	}
	got, n := topLevelModel(body)
	if n > 1 {
		return "", body, fmt.Errorf("request body has duplicate model fields")
	}
	if n == 1 && got != reqModel {
		return "", body, fmt.Errorf("request body model %q does not match resolved model %q", got, reqModel)
	}
	return reqModel, body, nil
}

// prepareBackend picks a backend allowed to serve model on upstreamPath.
// stop is true when the response has already been written.
func (h *Handler) prepareBackend(c *gin.Context, model, upstreamPath string) (*Backend, bool) {
	route := h.routeFor(model, upstreamPath)
	if route.Mode == config.RouteDeny {
		h.writeRouteError(c, upstreamPath, route.Status, route.Message)
		return nil, true
	}
	if route.Mode == config.RouteAllow {
		c.Set(ctxBackendAllow, route.Allow)
	}
	backend := h.pickAllowed(c)
	if backend == nil {
		status := http.StatusServiceUnavailable
		msg := "no available backend"
		if route.Mode == config.RouteAllow {
			status = http.StatusNotFound
			msg = "no available backend for model"
		}
		h.writeRouteError(c, upstreamPath, status, msg)
		return nil, true
	}
	return backend, false
}

func (h *Handler) writeRouteError(c *gin.Context, upstreamPath string, status int, msg string) {
	if strings.HasSuffix(upstreamPath, "/responses") {
		respondResponsesError(c, status, "invalid_request_error", msg)
		return
	}
	errType := "invalid_request_error"
	switch status {
	case http.StatusNotFound:
		errType = "not_found_error"
	case http.StatusServiceUnavailable, http.StatusBadGateway:
		errType = "api_error"
	}
	c.JSON(status, gin.H{
		"type":  "error",
		"error": gin.H{"type": errType, "message": msg},
	})
}

// forward is the shared proxy logic for both OpenAI and Anthropic style endpoints.
func (h *Handler) forward(c *gin.Context, upstreamPath string) {
	// Fast-path: /v1/messages/count_tokens is answered locally with a token
	// estimate instead of being forwarded. Most upstream distributors don't
	// implement this endpoint and reply "Invalid URL (POST
	// /v1/messages/count_tokens)" (a 404), which claude-cli calls before every
	// message — the single biggest source of avoidable backend errors. Serving
	// it here removes that class entirely.
	if strings.HasSuffix(upstreamPath, "/count_tokens") {
		h.handleCountTokens(c)
		return
	}

	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "read request body failed"})
		return
	}

	// Extract model name from request body for usage tracking. gjson reads the
	// one field without decoding the rest of the body; multipart image requests
	// carry it as a form field.
	reqModel := requestModel(c.GetHeader("Content-Type"), body)

	// Strip per-session steganographic date markers before forwarding.
	// Only applied to Claude models; the sanitizer's fast path makes this a
	// cheap no-op for requests that don't carry the marker.
	if isClaudeModel(reqModel) {
		if cleaned, ok := sanitize.Body(body); ok {
			body = cleaned
			logger.Infof("stegano marker cleaned on backend channel: model=%s ua=%s", reqModel, c.GetHeader("User-Agent"))
		}
	}

	// Detect OpenClaw request
	isOpenClaw := detectOpenClaw(c.GetHeader("User-Agent"), body)
	if isOpenClaw {
		c.Set("is_openclaw", true)
	}

	// Detect Hermes client (counts as lobster traffic)
	isHermes := !isOpenClaw && detectHermes(c.GetHeader("User-Agent"), body)
	if isHermes {
		c.Set("is_hermes", true)
		logger.Infof("Hermes client detected on backend channel: model=%s ua=%s", reqModel, c.GetHeader("User-Agent"))
	}

	// Get key info for auto-downgrade check
	keyInfo, _ := c.Get(middleware.CtxKeyInfo)
	var autoDowngrade bool
	var keyStr string
	if info, ok := keyInfo.(*auth.KeyInfo); ok {
		autoDowngrade = info.AutoDowngrade
		keyStr = c.GetHeader("Authorization")
		if strings.HasPrefix(keyStr, "Bearer ") {
			keyStr = strings.TrimPrefix(keyStr, "Bearer ")
		}
	}

	// Lobster (openclaw/hermes) handling for Claude models
	if (isOpenClaw || isHermes) && isClaudeModel(reqModel) {
		h.mu.RLock()
		cfg := h.config
		h.mu.RUnlock()

		whitelisted := false
		if cfg != nil {
			if info, ok := keyInfo.(*auth.KeyInfo); ok {
				whitelisted = cfg.IsLobsterWhitelisted(info.Itcode)
			}
		}

		if !whitelisted {
			if cfg != nil && cfg.LobsterAutoForward {
				// Auto-forward to fallback model
				logger.Infof("lobster auto-forward: user=%v model=%s -> fallback", func() interface{} {
					if info, ok := keyInfo.(*auth.KeyInfo); ok {
						return info.Itcode
					}
					return "?"
				}(), reqModel)

				start := time.Now()
				resp, fbModel, fwdErr := h.doRequestWithDowngrade(c, nil, upstreamPath, body, reqModel, isOpenClaw, isHermes)
				if fwdErr != nil || resp == nil {
					c.JSON(http.StatusBadGateway, gin.H{"error": "fallback request failed"})
					return
				}
				defer resp.Body.Close()

				for k, vv := range resp.Header {
					for _, v := range vv {
						c.Header(k, v)
					}
				}
				c.Header("X-Gateway-Model", fbModel)
				c.Status(resp.StatusCode)

				// The fallback request goes to a public provider, not a backend,
				// so label it directly rather than consuming a load-balancer pick.
				usageBackend := "fallback"
				isStream := strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")
				if isStream {
					h.streamResponse(c, resp, usageBackend, fbModel, keyInfo, keyStr, resp.StatusCode, start, isOpenClaw, isHermes, true, body)
				} else {
					h.bufferResponse(c, resp, usageBackend, fbModel, keyInfo, keyStr, resp.StatusCode, start, isOpenClaw, isHermes, true, body)
				}
				return
			}
			// lobster_auto_forward is off — block as before
			logger.Warnf("OpenClaw/Hermes client blocked on backend channel (claude model): user_id=%v model=%s ua=%s",
				func() interface{} {
					if ki, ok := keyInfo.(*auth.KeyInfo); ok {
						return ki.UserID
					}
					return "?"
				}(),
				reqModel, c.GetHeader("User-Agent"))
			c.JSON(http.StatusForbidden, gin.H{
				"type": "error",
				"error": gin.H{
					"type":    "forbidden",
					"message": "OpenClaw client is not allowed to use Claude models on backend channel",
				},
			})
			return
		}
		// whitelisted — fall through to normal routing
		logger.Infof("lobster whitelisted user on backend channel: model=%s", reqModel)
	} else if isOpenClaw {
		logger.Infof("OpenClaw client allowed on backend channel (non-claude model): model=%s", reqModel)
	}

	// Check if we're in the downgraded period (skip original model and go directly to GPT)
	inDowngradedPeriod := autoDowngrade && keyStr != "" && h.keyStore.IsDowngraded(keyStr)

	// Check per-user daily backend spending limit.
	// Resolution is centralized in internal/quota so the enforced limit always
	// equals the limit shown on the dashboard / /api/quota / response headers.
	if info, ok := keyInfo.(*auth.KeyInfo); ok {
		h.mu.RLock()
		globalMax := 0.0
		if h.config != nil {
			globalMax = h.config.BackendDailyMax
		}
		h.mu.RUnlock()

		effectiveLimit := quota.ResolveBackendDaily(h.keyStore, info.UserID, globalMax)
		if effectiveLimit > 0 {
			todayCost := h.keyStore.GetDailyCost(info.UserID)
			if todayCost >= effectiveLimit {
				logger.Warnf("daily backend limit exceeded: user_id=%d today=%.4f limit=%.4f", info.UserID, todayCost, effectiveLimit)
				c.JSON(http.StatusTooManyRequests, gin.H{
					"type": "error",
					"error": gin.H{
						"type":    "rate_limit_error",
						"message": "Daily backend spending limit exceeded. Please try again tomorrow.",
					},
				})
				return
			}
		}
	}

	// Resolve the model that will actually be forwarded (locked model, the
	// "-thinking" pseudo-variant, then model_replacements) before choosing a
	// backend, so the whitelist sees the same name the upstream will.
	if !modelResolved(c) {
		locked := ""
		if info, ok := keyInfo.(*auth.KeyInfo); ok {
			locked = info.LockedModel
		}
		var resolveErr error
		reqModel, body, resolveErr = h.resolveRequestModel(body, locked, reqModel)
		if resolveErr != nil {
			h.writeRouteError(c, upstreamPath, http.StatusBadRequest, resolveErr.Error())
			return
		}
	}

	var backend *Backend
	if inDowngradedPeriod {
		// Downgraded keys go straight to the configured fallback provider, so
		// the backend model whitelist must not reject them first.
		backend = h.lb.Pick()
		if backend == nil {
			h.writeRouteError(c, upstreamPath, http.StatusServiceUnavailable, "no available backend")
			return
		}
	} else {
		var stop bool
		backend, stop = h.prepareBackend(c, reqModel, upstreamPath)
		if stop {
			return
		}
	}

	// Inject stream_options for OpenAI endpoints
	if strings.HasSuffix(upstreamPath, "/chat/completions") {
		body = usage.InjectStreamOptions(body)
	}

	// Rewrite legacy thinking.type values. Clients pinned to an older SDK still
	// send thinking.type "enabled" (with budget_tokens) or "disabled", both of
	// which are a 400 on Opus 5.5 / Sonnet 5.5 / Haiku 5.5. Rewriting here fixes
	// the whole fleet at once instead of waiting for every client to upgrade.
	h.mu.RLock()
	trCfg := config.ThinkingRewriteConfig{}
	if h.config != nil {
		trCfg = h.config.ThinkingRewrite
	}
	h.mu.RUnlock()
	if trCfg.Enabled && thinkingRewriteApplies(trCfg.Models, reqModel) {
		if rewritten, origType, action := RewriteThinking(body); action != "" {
			body = rewritten
			if trCfg.LogRewrites {
				itcode := ""
				if info, ok := keyInfo.(*auth.KeyInfo); ok && info != nil {
					itcode = info.Itcode
				}
				logger.Infof("rewrote thinking: itcode=%s model=%s original=%s action=%s",
					itcode, reqModel, origType, action)
			}
		}
	}

	// Vision content rewrite (backend channel only): if this is a /v1/chat/completions
	// request with OpenAI-format image_url content blocks and the feature is enabled,
	// convert to Anthropic format. This is a content-triggered rewrite: the scan is
	// fast for text-only requests (the common case), and only bodies containing
	// image_url are rewritten. Leave disabled by default; the backend upstreams
	// are third-party relays that already translate OpenAI format themselves.
	h.mu.RLock()
	vrCfg := config.VisionRewriteConfig{}
	if h.config != nil {
		vrCfg = h.config.VisionRewrite
	}
	h.mu.RUnlock()
	if vrCfg.Enabled && strings.HasSuffix(upstreamPath, "/chat/completions") && visionRewriteAppliesToModel(vrCfg.Models, reqModel) {
		if rewritten, action, count := RewriteVisionToAnthropicFormat(body); action != "" {
			body = rewritten
			if vrCfg.LogRewrites {
				itcode := ""
				if info, ok := keyInfo.(*auth.KeyInfo); ok && info != nil {
					itcode = info.Itcode
				}
				logger.Infof("rewrote vision: itcode=%s model=%s action=%s count=%d",
					itcode, reqModel, action, count)
			}
		}
	}

	// Web-search simulation (backend channel only): if this is a /v1/messages
	// request that declares Anthropic's web_search server tool and the feature
	// is enabled, run the gateway agent loop instead of a plain passthrough.
	// The loop rewrites the server tool to a client tool, resolves the model's
	// searches against SearXNG, and emits native server_tool_use +
	// web_search_tool_result blocks. Any other request falls through untouched.
	h.mu.RLock()
	wsEnabled := h.webSearchCfg.Enabled && h.searchProvider != nil
	h.mu.RUnlock()
	if wsEnabled && strings.HasSuffix(upstreamPath, "/messages") && websearch.DetectInBody(body) {
		h.handleWithWebSearch(c, backend, upstreamPath, body, reqModel, keyInfo, keyStr, time.Now(), isOpenClaw, isHermes)
		return
	}

	// Track if we attempted downgrade
	isDowngraded := false

	start := time.Now()
	var resp *http.Response
	var quotaFinal bool

	// If in downgraded period, skip original model and go directly to GPT
	if inDowngradedPeriod {
		logger.Infof("key is in downgraded period, using GPT directly")
		var fbModel string
		resp, fbModel, err = h.doRequestWithDowngrade(c, backend, upstreamPath, body, reqModel, isOpenClaw, isHermes)
		if err == nil && resp != nil {
			isDowngraded = true
			reqModel = fbModel
		}
	} else {
		// 401, a balance/pre-charge 403, and 429 are node-level: retry this request
		// on the next backend. A balance 403 rests for 60s inside the failover.
		// Confirmed 429 balance failures are marked after health accounting so
		// the long quota TTL is not overwritten by the 429 base.
		backend, resp, err, quotaFinal = h.doRequestWithFailover(c, backend, upstreamPath, body, start)
		if err != nil && IsClientCanceled(err) {
			logger.Infof("client canceled request: backend=%s model=%s", backend.Name, reqModel)
			return
		}

		if err != nil {
			// Transport failure: count it against health only for a valid-health
			// model (US6, FR-016); client-canceled was already handled above.
			if isValidHealthModel(reqModel) {
				backend.RecordResult(ClassifyError(0, err))
			}
			logger.Errorf("backend %s error: %v", backend.Name, err)

			// Try downgrade if enabled and this is the first attempt
			if autoDowngrade {
				logger.Infof("attempting auto-downgrade for model %s, isOpenClaw=%v, isHermes=%v", reqModel, isOpenClaw, isHermes)
				var fbModel string
				resp, fbModel, err = h.doRequestWithDowngrade(c, backend, upstreamPath, body, reqModel, isOpenClaw, isHermes)
				if err == nil && resp != nil {
					isDowngraded = true
					reqModel = fbModel
				}
			}

			if err != nil || resp == nil {
				logBackendAnomaly("backend request failed", keyInfo, backend.Name, reqModel, 0, body, nil, time.Since(start), err)
				c.JSON(http.StatusBadGateway, gin.H{"error": "upstream request failed"})
				return
			}
		}
	}

	defer resp.Body.Close()
	// Record the outcome. RecordRequest first so lastHTTPCode is fresh before the
	// health accounting in RecordResultDetailed reads it. On a 429, parse the
	// Retry-After response header into an absolute expiry so the TTL policy can
	// honor it instead of the 30s base.
	backend.RecordRequest(resp.StatusCode, time.Since(start).Milliseconds())
	var retryAfterUnix int64
	if resp.StatusCode == http.StatusTooManyRequests {
		retryAfterUnix = ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	}
	// Model-scoped health (US6): only sonnet/haiku/opus errors count against a
	// Claude backend. For other/unknown models, record the outcome as a no-op
	// class so state/consecErr/TTL are untouched.
	if isValidHealthModel(reqModel) {
		backend.RecordResultDetailed(ClassifyError(resp.StatusCode, nil), retryAfterUnix, false)
	} else {
		backend.RecordResultDetailed(ErrClient, 0, false)
	}
	if quotaFinal {
		h.lb.MarkQuotaExhausted(backend.Name)
	}

	// Check if we need to retry with downgrade (response indicates failure)
	if autoDowngrade && !isDowngraded && resp.StatusCode >= 400 {
		resp.Body.Close()
		backend.RecordRequest(resp.StatusCode, time.Since(start).Milliseconds()) // record the failure first

		logger.Infof("received error status %d, attempting auto-downgrade for model %s, isOpenClaw=%v, isHermes=%v", resp.StatusCode, reqModel, isOpenClaw, isHermes)
		respNew, fbModel, errNew := h.doRequestWithDowngrade(c, backend, upstreamPath, body, reqModel, isOpenClaw, isHermes)
		if errNew == nil && respNew != nil {
			resp = respNew
			isDowngraded = true
			reqModel = fbModel
		} else if errNew != nil {
			// Downgrade also failed, return original error
			c.JSON(http.StatusBadGateway, gin.H{"error": "upstream request failed"})
			return
		}
	}

	// If downgrade succeeded, set the downgraded period
	if isDowngraded && keyStr != "" && h.config != nil && h.config.DowngradedTTL > 0 {
		h.keyStore.SetDowngradedUntil(keyStr, time.Now().Add(h.config.DowngradedTTL))
	}

	// Expose backend name for the request logger
	c.Set("proxy_backend", backend.Name)

	// Claude Code renders a pre-charge 403 as "Please run /login" and does not
	// retry it. Rewrite only the client-facing response after failover and
	// downgrade. Health (recorded above) and usage stay on the original status.
	loggedStatus := resp.StatusCode
	if maybeRewriteClaudeLoginQuota(c.GetHeader("User-Agent"), resp) {
		logger.Warnf("rewrote login-quota 403 as 529 for claude client: backend=%s model=%s", backend.Name, reqModel)
	}

	// Copy response headers
	for k, vv := range resp.Header {
		for _, v := range vv {
			c.Header(k, v)
		}
	}

	// Inject X-Gateway-* informational headers
	if info, ok := keyInfo.(*auth.KeyInfo); ok {
		c.Header("X-Gateway-Model", reqModel)
		c.Header("X-Gateway-Channel", info.Channel)
		// Same resolution as enforcement and dashboard — DB override first,
		// then global backend_daily_max (0 = unlimited). Only the backend
		// channel reaches this handler; the AWS channel is retired.
		h.mu.RLock()
		globalMax := 0.0
		if h.config != nil {
			globalMax = h.config.BackendDailyMax
		}
		h.mu.RUnlock()
		quotaUSD := quota.ResolveBackendDaily(h.keyStore, info.UserID, globalMax)
		c.Header("X-Gateway-Daily-Quota", strconv.FormatFloat(quotaUSD, 'f', 4, 64))
	}

	c.Status(resp.StatusCode)

	// Stream or buffer. loggedStatus is the upstream code (403 for a rewritten
	// login-quota error) so usage and anomaly logs do not record the 529.
	isStream := strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")
	if isStream {
		h.streamResponse(c, resp, backend.Name, reqModel, keyInfo, keyStr, loggedStatus, start, isOpenClaw, isHermes, isDowngraded, body)
	} else {
		h.bufferResponse(c, resp, backend.Name, reqModel, keyInfo, keyStr, loggedStatus, start, isOpenClaw, isHermes, isDowngraded, body)
	}
}

// handleCountTokens answers POST /v1/messages/count_tokens locally with an
// estimated input token count, matching Anthropic's response shape
// ({"input_tokens": N}). It never touches an upstream backend. The estimate
// reuses the same tokenest heuristic used as the usage fallback elsewhere, so
// counts are consistent with what we bill.
func (h *Handler) handleCountTokens(c *gin.Context) {
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"type":  "error",
			"error": gin.H{"type": "invalid_request_error", "message": "read request body failed"},
		})
		return
	}
	n := tokenest.EstimateString(tokenest.ExtractRequestText(body), tokenest.Default)
	if n < 1 {
		n = 1
	}
	c.Header("X-Gateway-Count-Tokens", "estimated")
	c.JSON(http.StatusOK, gin.H{"input_tokens": n})
}

// doRequest performs the actual HTTP request to the backend
func (h *Handler) doRequest(c *gin.Context, backend *Backend, upstreamPath, targetURL string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(c.Request.Context(), c.Request.Method, targetURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}

	// Copy headers, replace Authorization
	for k, vv := range c.Request.Header {
		k = http.CanonicalHeaderKey(k)
		if k == "Authorization" || k == "X-Api-Key" {
			continue
		}
		for _, v := range vv {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("Authorization", "Bearer "+backend.APIKey)
	req.Header.Set("x-api-key", backend.APIKey)
	req.Header.Set("Content-Type", "application/json")

	return backend.Client().Do(req)
}

// switchKind is why an upstream response should be retried on another backend.
type switchKind int

const (
	switchNone      switchKind = iota
	switchAuth                 // 401: quarantine this node, still try the next one
	switchBalance              // balance/pre-charge 403: one retry, then a 60s self-probe rest
	switchQuota                // confirmed 429 balance failure: long quota gate
	switchRateLimit            // other 429: short isolation
)

// maxBalanceFailovers is the single extra backend a balance/pre-charge 403 may try.
const maxBalanceFailovers = 1

// doRequestWithFailover sends the request and, on 401, a balance/pre-charge
// 403, or 429, retries the same body on the next backend. A balance 403 is
// tried on one other backend only. quotaFinal is true when the returned
// response is a confirmed 429 balance failure; the caller must record health
// first and then MarkQuotaExhausted, so the long quota TTL wins over the 429
// base. Abandoned attempts are recorded here. A balance 403 also puts that
// backend into the 60s self-probe rest before the function returns.
func (h *Handler) doRequestWithFailover(c *gin.Context, backend *Backend, upstreamPath string, body []byte, start time.Time) (*Backend, *http.Response, error, bool) {
	tried := map[string]bool{backend.Name: true}
	failovers := 0
	chainDeadline := start.Add(failoverBudgetSecs * time.Second)

	for {
		targetURL := strings.TrimRight(backend.URL, "/") + upstreamPath
		resp, err := h.doRequest(c, backend, upstreamPath, targetURL, body)
		if err != nil && IsClientCanceled(err) {
			backend.RecordResult(ErrCanceled)
			return backend, nil, err, false
		}
		if err != nil {
			return backend, nil, err, false
		}

		kind, peek := classifySwitch(resp)
		if kind == switchNone {
			return backend, resp, nil, false
		}
		resp.Body.Close()
		next, stop := h.nextSwitchBackend(c, tried, &failovers, chainDeadline, kind)
		if stop {
			if kind == switchBalance {
				h.lb.enterBalanceRest(backend)
			}
			resp.Body = io.NopCloser(bytes.NewReader(peek))
			logger.Warnf("node failover stopped (backend=%s kind=%d failovers=%d cascade=%v)", backend.Name, kind, failovers, h.lb.QuotaCascadeActive())
			return backend, resp, nil, kind == switchQuota
		}
		h.recordAbandoned(backend, kind, resp.StatusCode, resp.Header.Get("Retry-After"), start)
		logger.Warnf("backend %s node failure (status=%d kind=%d): failing over to %s", backend.Name, resp.StatusCode, kind, next.Name)
		backend = next
		tried[backend.Name] = true
	}
}

// nextSwitchBackend picks a backend not yet tried. stop is true when the chain
// must return the current response. A quota cascade fast-fails only a confirmed
// 429 balance failure. A balance 403 gets one retry and is not cascade-blocked,
// so the caller still leaves the dead account.
func (h *Handler) nextSwitchBackend(c *gin.Context, tried map[string]bool, failovers *int, deadline time.Time, kind switchKind) (next *Backend, stop bool) {
	*failovers++
	exclude := tried
	if allow := allowFrom(c); allow != nil {
		exclude = excludeExcept(h.lb.GetBackendNames(), allow, tried)
	}
	next = h.lb.PickExcluding(exclude)
	limit := maxQuotaFailovers
	if kind == switchBalance {
		limit = maxBalanceFailovers
	}
	if next == nil || *failovers > limit || time.Now().After(deadline) || (kind == switchQuota && h.lb.QuotaCascadeActive()) {
		return nil, true
	}
	return next, false
}

// recordAbandoned accounts for a backend this request is leaving. Confirmed
// quota is marked after the health write so MarkQuotaExhausted's long TTL is
// not replaced by the 30s 429 base.
func (h *Handler) recordAbandoned(backend *Backend, kind switchKind, status int, retryAfter string, start time.Time) {
	backend.RecordRequest(status, time.Since(start).Milliseconds())
	switch kind {
	case switchAuth:
		backend.RecordResult(ErrAuth)
	case switchBalance:
		// Not a bad gateway key and not the 6h quota gate. The account rests
		// for 60s and the process probes it itself.
		h.lb.enterBalanceRest(backend)
	case switchQuota:
		backend.RecordResultDetailed(ErrRateLimit, ParseRetryAfter(retryAfter, time.Now()), false)
		h.lb.MarkQuotaExhausted(backend.Name)
	case switchRateLimit:
		backend.RecordResultDetailed(ErrRateLimit, ParseRetryAfter(retryAfter, time.Now()), false)
	}
}

// doRequestWithDowngrade retries the request with a downgraded model.
// If a fallback model is configured in config and served by a public provider,
// the request is forwarded to that provider. Otherwise returns an error.
// Returns the response, the actual fallback model name used, and any error.
func (h *Handler) doRequestWithDowngrade(c *gin.Context, backend *Backend, upstreamPath string, body []byte, originalModel string, isOpenClaw, isHermes bool) (*http.Response, string, error) {
	h.mu.RLock()
	cfg := h.config
	h.mu.RUnlock()

	// Try config-based fallback to public provider
	if cfg != nil && cfg.Fallback != "" {
		fallbackModel := cfg.Fallback
		provider := cfg.LookupPublicProvider(fallbackModel, "")
		if provider != nil {
			newBody := h.replaceModelInBody(body, originalModel, fallbackModel)
			if newBody == nil {
				newBody = body // use original body if model replacement failed
			}

			// Inject stream_options for OpenAI fallback endpoints
			if strings.HasSuffix(upstreamPath, "/chat/completions") {
				newBody = usage.InjectStreamOptions(newBody)
			}

			// Determine target base URL based on request path (same logic as publicproxy)
			var baseURL string
			if strings.HasSuffix(upstreamPath, "/messages") {
				baseURL = provider.AnthropicURL
			} else {
				baseURL = provider.OpenAIURL
			}

			if baseURL != "" {
				targetURL := buildPublicTargetURL(baseURL, upstreamPath)
				logger.Infof("fallback to public provider %s model=%s url=%s", provider.Name, fallbackModel, targetURL)
				resp, err := h.doRequestToProvider(c, targetURL, newBody, provider.APIKey)
				return resp, fallbackModel, err
			}
		}
	}

	return nil, "", fmt.Errorf("no fallback configured")
}

// doRequestToProvider performs an HTTP request to a public provider with the given API key.
func (h *Handler) doRequestToProvider(c *gin.Context, targetURL string, body []byte, apiKey string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(c.Request.Context(), c.Request.Method, targetURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}

	// Copy headers, replace Authorization
	for k, vv := range c.Request.Header {
		k = http.CanonicalHeaderKey(k)
		if k == "Authorization" || k == "X-Api-Key" {
			continue
		}
		for _, v := range vv {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("x-api-key", apiKey)
	req.Header.Set("Content-Type", "application/json")

	return h.fallbackClient.Do(req)
}

// buildPublicTargetURL constructs the full upstream URL for a public provider.
// Avoids double /v1 prefix when baseURL already ends with /v1.
func buildPublicTargetURL(baseURL, path string) string {
	base := strings.TrimRight(baseURL, "/")
	if strings.HasSuffix(base, "/v1") && strings.HasPrefix(path, "/v1") {
		path = strings.TrimPrefix(path, "/v1")
	}
	return base + path
}

// replaceModelInBody creates a new body with the model replaced
func (h *Handler) replaceModelInBody(body []byte, oldModel, newModel string) []byte {
	// Try both formats: "model":"value" and "model": "value"
	oldToken := `"model":"` + oldModel + `"`
	newToken := `"model":"` + newModel + `"`
	newBody := bytes.Replace(body, []byte(oldToken), []byte(newToken), 1)
	if len(newBody) == len(body) {
		// Try with space format
		oldTokenSpace := `"model": "` + oldModel + `"`
		newTokenSpace := `"model": "` + newModel + `"`
		newBody = bytes.Replace(body, []byte(oldTokenSpace), []byte(newTokenSpace), 1)
	}
	if len(newBody) == len(body) {
		return nil
	}
	return newBody
}

// maxQuotaFailovers caps how many alternate backends a single request will try
// after hitting an upstream quota-exhaustion 429, bounding worst-case latency.
const maxQuotaFailovers = 2

// peekQuotaExhausted reads the (small) error body of a 429 response and reports
// whether it is an upstream account-suspended / insufficient-balance error
// (Anthropic/new-api type "exceeded_current_quota_error"). It returns the bytes
// it consumed so the caller can restore resp.Body. Detection is intentionally
// broad: it matches either the structured error type or the balance phrasing,
// so it survives minor upstream wording changes.
// parseRetryAfter parses an HTTP Retry-After header into an absolute unix-second
// expiry, supporting both the delta-seconds form ("Retry-After: 120") and the
// HTTP-date form ("Retry-After: Fri, 31 Dec 2027 23:59:59 GMT"). Returns 0 when
// the header is absent or unparseable, or resolves to a time in the past.
func ParseRetryAfter(header string, now time.Time) int64 {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0
	}
	// Delta-seconds form.
	if secs, err := strconv.ParseInt(header, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		return now.Unix() + secs
	}
	// HTTP-date form.
	if t, err := http.ParseTime(header); err == nil {
		if t.After(now) {
			return t.Unix()
		}
	}
	return 0
}

func peekQuotaExhausted(resp *http.Response) ([]byte, bool) {
	const maxPeek = 8192
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPeek))
	if err != nil {
		return body, false
	}
	decoded := body
	if dec, ok := tryGunzip(resp.Header.Get("Content-Encoding"), body); ok {
		decoded = dec
	}
	return body, isQuotaBody(decoded)
}

func isQuotaBody(body []byte) bool {
	s := strings.ToLower(string(body))
	return strings.Contains(s, "exceeded_current_quota_error") ||
		strings.Contains(s, "insufficient balance") ||
		strings.Contains(s, "suspended due to")
}

// isBalanceBody reports an upstream account that cannot pay for the request:
// a negative balance, a pre-charge failure, or the English quota phrases.
// A permission error does not match.
func isBalanceBody(body []byte) bool {
	if isQuotaBody(body) || isLoginQuotaBody(body) {
		return true
	}
	s := string(body)
	return strings.Contains(s, "额度不足") ||
		strings.Contains(s, "余额不足") ||
		strings.Contains(s, "余额为负")
}

// classifySwitch decides whether this response is a node failure the request
// should leave. 401 and 429 always switch. A 403 switches when the body is an
// account balance or pre-charge failure. A permission 403 stays on this backend
// so a real access denial is not hidden by another account. Other statuses,
// including a normal 200, are left untouched. On a non-match the body stays
// readable. On a match the caller closes it.
func classifySwitch(resp *http.Response) (switchKind, []byte) {
	if resp == nil || resp.Body == nil {
		return switchNone, nil
	}
	code := resp.StatusCode
	if code != http.StatusUnauthorized && code != http.StatusForbidden && code != http.StatusTooManyRequests {
		return switchNone, nil
	}
	orig := resp.Body
	raw, err := io.ReadAll(io.LimitReader(orig, 8192))
	if err != nil {
		resp.Body = stitchBody(raw, orig)
		return switchNone, raw
	}
	decoded := raw
	gunzipped := false
	if dec, ok := tryGunzip(resp.Header.Get("Content-Encoding"), raw); ok {
		decoded = dec
		gunzipped = true
	}
	var kind switchKind
	switch code {
	case http.StatusUnauthorized:
		kind = switchAuth
	case http.StatusTooManyRequests:
		if isQuotaBody(decoded) {
			kind = switchQuota
		} else {
			kind = switchRateLimit
		}
	case http.StatusForbidden:
		if isBalanceBody(decoded) {
			kind = switchBalance
		}
	}
	if kind == switchNone {
		resp.Body = stitchBody(raw, orig)
		return switchNone, raw
	}
	// Hand the caller plain bytes when we had to gunzip to see the prompt.
	// Leaving Content-Encoding set would make the client decode twice.
	if gunzipped {
		if resp.Header != nil {
			resp.Header.Del("Content-Encoding")
		}
		return kind, decoded
	}
	return kind, raw
}

// stitchBody puts already-read bytes back in front of the unread remainder and
// closes the original body when the caller closes the response.
func stitchBody(already []byte, rest io.ReadCloser) io.ReadCloser {
	return &stitchedBody{Reader: io.MultiReader(bytes.NewReader(already), rest), Closer: rest}
}

type stitchedBody struct {
	io.Reader
	io.Closer
}

func tryGunzip(contentEncoding string, body []byte) ([]byte, bool) {
	if !strings.Contains(strings.ToLower(contentEncoding), "gzip") || len(body) == 0 {
		return nil, false
	}
	r, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, false
	}
	defer r.Close()
	dec, err := io.ReadAll(r)
	if err != nil {
		return nil, false
	}
	return dec, true
}

// isLoginQuotaBody reports a pre-charge / login prompt. "/login" is matched
// case-insensitively. "API Error: 403" alone is not a signal: it also appears
// on unrelated 403s.
func isLoginQuotaBody(body []byte) bool {
	s := string(body)
	low := strings.ToLower(s)
	return strings.Contains(s, "预扣费") ||
		strings.Contains(low, "/login") ||
		strings.Contains(s, "用户剩余额度")
}

// statusOverloaded is Anthropic's overloaded status. Claude Code retries it;
// it does not retry 403.
const statusOverloaded = 529

// overloadedErrorBody is the Anthropic overloaded error Claude Code retries.
var overloadedErrorBody = []byte(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)

// isClaudeCodeUA reports whether the client is Claude Code (User-Agent contains
// "claude", e.g. "claude-cli/2.1.0 (external, cli)").
func isClaudeCodeUA(userAgent string) bool {
	return strings.Contains(strings.ToLower(userAgent), "claude")
}

// maybeRewriteClaudeLoginQuota replaces a pre-charge 403 with 529 overloaded
// when the client is Claude Code and no other backend could take the request.
// It is a client retry hint, not the failover itself. Health and usage must
// already have been recorded from the original status.
func maybeRewriteClaudeLoginQuota(ua string, resp *http.Response) bool {
	if resp == nil || resp.StatusCode != http.StatusForbidden || !isClaudeCodeUA(ua) {
		return false
	}
	// Leave the original body for the caller to Close (both call sites defer it).
	// The bytes are copied onto a new reader so the client write sees either the
	// original payload or the overloaded replacement.
	orig := resp.Body
	if orig == nil {
		return false
	}
	body, err := io.ReadAll(orig)
	if err != nil || !isLoginQuotaBody(body) {
		resp.Body = io.NopCloser(bytes.NewReader(body))
		resp.ContentLength = int64(len(body))
		return false
	}
	resp.StatusCode = statusOverloaded
	resp.Status = fmt.Sprintf("%d Overloaded", statusOverloaded)
	resp.Body = io.NopCloser(bytes.NewReader(overloadedErrorBody))
	resp.ContentLength = int64(len(overloadedErrorBody))
	if resp.Header == nil {
		resp.Header = make(http.Header)
	}
	resp.Header.Del("Content-Encoding")
	resp.Header.Set("Content-Type", "application/json")
	resp.Header.Set("Content-Length", strconv.Itoa(len(overloadedErrorBody)))
	return true
}

// rewriteClaudeLoginQuotaBody is the already-buffered form of
// maybeRewriteClaudeLoginQuota, used when the upstream error body was read
// before the client response is written.
func rewriteClaudeLoginQuotaBody(ua string, status int, body []byte) (int, []byte, bool) {
	if status != http.StatusForbidden || !isClaudeCodeUA(ua) || !isLoginQuotaBody(body) {
		return status, body, false
	}
	return statusOverloaded, overloadedErrorBody, true
}

const streamReadBufSize = 4096

// maxLoggedBodyBytes caps how much of an error response body is accumulated
// for anomaly logging. Beyond this the body is truncated — the logger itself
// only keeps a prefix, so holding more wastes memory on large error payloads.
const maxLoggedBodyBytes = 64 << 10 // 64KB

// getStreamBuf borrows a read buffer from the pool.
func getStreamBuf() (*[]byte, []byte) {
	p := streamBufPool.Get().(*[]byte)
	return p, *p
}

// putStreamBuf returns a read buffer to the pool.
func putStreamBuf(p *[]byte) {
	streamBufPool.Put(p)
}

// getBytesBuffer borrows a reset bytes.Buffer from the pool.
func getBytesBuffer() *bytes.Buffer {
	b := bytesBufferPool.Get().(*bytes.Buffer)
	b.Reset()
	return b
}

// putBytesBuffer returns a bytes.Buffer to the pool. Buffers that grew beyond
// the logging cap are dropped so the pool does not retain large allocations.
func putBytesBuffer(b *bytes.Buffer) {
	if b.Cap() > maxLoggedBodyBytes {
		return
	}
	bytesBufferPool.Put(b)
}

// getPartialBuf borrows a zero-length SSE line buffer from the pool.
func getPartialBuf() *[]byte {
	p := partialBufPool.Get().(*[]byte)
	*p = (*p)[:0]
	return p
}

// putPartialBuf returns an SSE line buffer to the pool, dropping ones that
// grew past the cap to keep pooled capacity bounded.
func putPartialBuf(p *[]byte) {
	if cap(*p) > maxLoggedBodyBytes {
		return
	}
	*p = (*p)[:0]
	partialBufPool.Put(p)
}

// streamResponse proxies an SSE stream from the upstream backend to the client,
// accumulating usage tokens as they arrive and estimating when none are present.
// Buffers are borrowed from sync.Pool to minimize allocations; successful responses
// skip body accumulation entirely, while errors buffer up to maxLoggedBodyBytes.
//
//noalloc:root
func (h *Handler) streamResponse(c *gin.Context, resp *http.Response, backendName, model string, keyInfo interface{}, keyStr string, statusCode int, start time.Time, isOpenClaw, isHermes, isDowngraded bool, reqBody []byte) {
	defer resp.Body.Close()

	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("X-Accel-Buffering", "no")

	flusher, canFlush := c.Writer.(http.Flusher)
	ctx := c.Request.Context()

	// acc merges usage across SSE events field-by-field. Anthropic reports
	// input_tokens (+ cache tokens) once in message_start, then only
	// output_tokens in message_delta — a wholesale overwrite would lose input.
	var acc usage.Accumulator
	var outCounts tokenest.Counts

	// Borrow pooled buffers. The read buffer is returned immediately after the
	// loop; partial and respBuf (if allocated) are kept alive until logging.
	bufPtr, buf := getStreamBuf()
	defer putStreamBuf(bufPtr)

	partialPtr := getPartialBuf()
	defer putPartialBuf(partialPtr)
	partial := *partialPtr

	// respBuf is only allocated for error responses (statusCode >= 400) that
	// need their body logged. Successful streams skip the allocation entirely.
	var respBuf *bytes.Buffer
	if statusCode >= 400 {
		respBuf = getBytesBuffer()
		defer putBytesBuffer(respBuf)
	}

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		n, err := resp.Body.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			// Sanitize upstream domains from error responses (status >= 400)
			if statusCode >= 400 {
				chunk = sanitize.RemoveUpstreamDomains(chunk)
			}
			c.Writer.Write(chunk)
			if canFlush {
				flusher.Flush()
			}

			// Accumulate response body only for errors, capped at maxLoggedBodyBytes.
			if respBuf != nil && respBuf.Len() < maxLoggedBodyBytes {
				toWrite := len(chunk)
				if respBuf.Len()+toWrite > maxLoggedBodyBytes {
					toWrite = maxLoggedBodyBytes - respBuf.Len()
				}
				respBuf.Write(chunk[:toWrite])
			}

			// Parse SSE lines incrementally for token counting. consumed tracks
			// how much of partial has been parsed; the remainder is compacted to
			// the front below so the pooled array is reused instead of resliced
			// forward (which would eventually force append to reallocate).
			partial = append(partial, chunk...)
			consumed := 0
			for {
				rest := partial[consumed:]
				idx := bytes.IndexByte(rest, '\n')
				if idx < 0 {
					break
				}
				line := bytes.TrimSpace(rest[:idx])
				consumed += idx + 1
				if !bytes.HasPrefix(line, []byte("data:")) {
					continue
				}
				payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
				if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
					continue
				}
				if i, o, cr, cw := usage.ParseTokens(payload); i > 0 || o > 0 || cr > 0 || cw > 0 {
					acc.Add(i, o, cr, cw)
				}
				if t := tokenest.ExtractDeltaText(payload); t != "" {
					outCounts.Add(t)
				}
			}
			// Compact remaining unparsed bytes to the front of the pooled buffer.
			if consumed > 0 && consumed < len(partial) {
				copy(partial, partial[consumed:])
			}
			partial = partial[:len(partial)-consumed]
		}
		if err != nil {
			break
		}
	}

	// Store the final partial buffer state back before returning it to the pool.
	*partialPtr = partial

	// Estimate only when the stream carried NO usage data at all. A legitimate
	// cache-hit response can report input_tokens=0 with large cache_read — that
	// must not trigger estimation (which would bill the full prompt text).
	if !acc.SawUsage {
		acc.Input = tokenest.EstimateString(tokenest.ExtractRequestText(reqBody), tokenest.Default)
		acc.Output = outCounts.Estimate(tokenest.Default)
		logger.WithFields(logrus.Fields{
			"backend":       backendName,
			"model":         model,
			"estimated_in":  acc.Input,
			"estimated_out": acc.Output,
			"source":        "estimation_fallback",
		}).Warn("stream carried no usage, tokens estimated")
	} else {
		// Log actual usage for comparison
		logger.WithFields(logrus.Fields{
			"backend":     backendName,
			"model":       model,
			"actual_in":   acc.Input,
			"actual_out":  acc.Output,
			"cache_read":  acc.CacheRead,
			"cache_write": acc.CacheWrite,
			"source":      "upstream_usage",
		}).Debug("stream usage from upstream")
	}
	// rawZero after fallback: a genuinely empty stream (no request text, no
	// streamed delta content). This avoids flagging truncated-but-successful
	// streams — where usage tokens never arrived but real deltas did — as
	// "backend zero tokens".
	rawZero := acc.Input == 0 && acc.Output == 0

	latency := time.Since(start)
	h.emitUsage(keyInfo, keyStr, backendName, model, statusCode, acc.Input, acc.Output, acc.CacheRead, acc.CacheWrite, latency, isOpenClaw, isHermes, isDowngraded, c.Request.Header.Get("User-Agent"), c.ClientIP(), reqBody)

	if statusCode >= 400 || rawZero {
		msg := "backend zero tokens"
		if statusCode >= 400 {
			msg = "backend error response"
		}
		// Pass respBuf.Bytes() if we accumulated a body; nil otherwise.
		var bodyForLog []byte
		if respBuf != nil {
			bodyForLog = respBuf.Bytes()
		}
		logBackendAnomaly(msg, keyInfo, backendName, model, statusCode, reqBody, bodyForLog, latency, nil)
	}
}

func (h *Handler) bufferResponse(c *gin.Context, resp *http.Response, backendName, model string, keyInfo interface{}, keyStr string, statusCode int, start time.Time, isOpenClaw, isHermes, isDowngraded bool, reqBody []byte) {
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		logger.Errorf("read response body: %v", err)
		return
	}

	// Sanitize upstream domains from error responses (status >= 400)
	if statusCode >= 400 {
		respBody = sanitize.RemoveUpstreamDomains(respBody)
	}

	c.Writer.Write(respBody)

	// Decompress gzip for parsing/logging; the raw bytes have already been forwarded above.
	if resp.Header.Get("Content-Encoding") == "gzip" {
		if r, err2 := gzip.NewReader(bytes.NewReader(respBody)); err2 == nil {
			if decoded, err3 := io.ReadAll(r); err3 == nil {
				respBody = decoded
			}
		}
	}

	in, out, cacheRead, cacheWrite := usage.ParseTokens(respBody)
	sawUsage := in > 0 || out > 0 || cacheRead > 0 || cacheWrite > 0
	rawZero := !sawUsage
	if !sawUsage {
		in = tokenest.EstimateString(tokenest.ExtractRequestText(reqBody), tokenest.Default)
		out = tokenest.EstimateString(tokenest.ExtractResponseText(respBody), tokenest.Default)
	}
	latency := time.Since(start)
	h.emitUsage(keyInfo, keyStr, backendName, model, statusCode, in, out, cacheRead, cacheWrite, latency, isOpenClaw, isHermes, isDowngraded, c.Request.Header.Get("User-Agent"), c.ClientIP(), reqBody)

	if statusCode >= 400 || rawZero {
		msg := "backend zero tokens"
		if statusCode >= 400 {
			msg = "backend error response"
		}
		logBackendAnomaly(msg, keyInfo, backendName, model, statusCode, reqBody, respBody, latency, nil)
	}
}

// costUSD estimates cost based on token counts and model, including prompt
// cache tokens (cache_read at a discount, cache_write at a premium).
// If pricing map is provided, it uses glob-pattern matching (same as AWS channel).
// Falls back to built-in prices when no pattern matches.
func costUSD(model string, inputTokens, outputTokens, cacheRead, cacheWrite int, pricing map[string]config.ModelPricingEntry) float64 {
	if len(pricing) > 0 {
		p := resolvePricing(model, pricing)
		// Entries that configure only input/output derive cache prices from the
		// standard Anthropic ratios (read = 10% of input, write = 125%).
		if p.CacheRead == 0 && p.CacheWrite == 0 {
			p.CacheRead = p.Input * 0.1
			p.CacheWrite = p.Input * 1.25
		}
		return (float64(inputTokens)*p.Input + float64(outputTokens)*p.Output +
			float64(cacheRead)*p.CacheRead + float64(cacheWrite)*p.CacheWrite) / 1_000_000
	}

	// Built-in fallback prices (per 1M tokens); cache follows Anthropic's
	// standard ratios: read = 10% of input price, write = 125%.
	inputPrice := 3.0
	outputPrice := 15.0

	m := strings.ToLower(model)
	switch {
	case strings.Contains(m, "claude-haiku"):
		inputPrice, outputPrice = 1.0, 5.0
	case strings.Contains(m, "claude-opus"):
		inputPrice, outputPrice = 5.0, 25.0
	case strings.Contains(m, "claude-sonnet"):
		inputPrice, outputPrice = 3.0, 15.0
	case strings.Contains(m, "gpt-5.3-codex"):
		inputPrice, outputPrice = 1.75, 14.0
	case strings.Contains(m, "gpt-5.4"):
		inputPrice, outputPrice = 2.5, 15.0
	case strings.Contains(m, "gpt-4o"):
		inputPrice, outputPrice = 2.5, 10.0
	case strings.Contains(m, "gpt-4"):
		inputPrice, outputPrice = 30.0, 60.0
	case strings.Contains(m, "gpt-3.5"):
		inputPrice, outputPrice = 0.5, 1.5
	}

	return (float64(inputTokens)*inputPrice + float64(outputTokens)*outputPrice +
		float64(cacheRead)*inputPrice*0.1 + float64(cacheWrite)*inputPrice*1.25) / 1_000_000
}

// resolvePricing matches a model name against glob patterns in the pricing map.
func resolvePricing(model string, pricing map[string]config.ModelPricingEntry) config.ModelPricingEntry {
	m := strings.ToLower(model)
	bestPattern := ""
	var bestEntry config.ModelPricingEntry
	for pattern, entry := range pricing {
		if matched, _ := filepath.Match(pattern, m); matched {
			if len(pattern) > len(bestPattern) {
				bestPattern = pattern
				bestEntry = entry
			}
		}
	}
	if bestPattern != "" {
		return bestEntry
	}
	return config.ModelPricingEntry{Input: 3.0, Output: 15.0}
}

func (h *Handler) emitUsage(keyInfo interface{}, keyStr, backendName, model string, statusCode, inputTokens, outputTokens, cacheRead, cacheWrite int, latency time.Duration, isOpenClaw, isHermes, isDowngraded bool, userAgent, clientIP string, reqBody []byte) {
	if h.collector == nil || keyInfo == nil {
		return
	}
	info, ok := keyInfo.(*auth.KeyInfo)
	if !ok {
		return
	}

	total := inputTokens + outputTokens
	h.mu.RLock()
	pricing := map[string]config.ModelPricingEntry{}
	var analyzeCfg config.AnalyzeConfig
	if h.config != nil {
		pricing = h.config.BackendModelPricing
		analyzeCfg = h.config.Analyze
	}
	h.mu.RUnlock()

	// Feature 004: extract a compressed signal + request role for offline abuse
	// analysis. This runs AFTER the response has been written to the client (this
	// path is off the forward hot path) and only touches the in-memory reqBody, so
	// SC-001 (no measurable P99 impact) holds. Only successful requests are
	// analyzed (user constraint "logs only handle successful ones"), and the
	// analyzer's own Haiku calls are skipped to prevent self-recursion (FR, R6).
	//
	// OPTIMIZATION NOTE: ParseRequest + Extract on 6-9w token bodies (240-360KB JSON)
	// can consume ~5-10ms CPU per request. With actual usage at 0.0008% (5/611547),
	// consider disabling this feature if CPU spikes persist. The primary bottleneck
	// is SQLite batch-insert lock time, not classification.
	var signalJSON, requestRole string
	if analyzeCfg.Enabled && statusCode < 400 && len(reqBody) > 0 &&
		!(analyzeCfg.AnalyzerUA != "" && userAgent == analyzeCfg.AnalyzerUA) {
		if req, err := classify.ParseRequest(reqBody); err == nil {
			role := classify.RequestRole(req)
			requestRole = string(role)
			if role == classify.RoleUserInitiated {
				sig := classify.Extract(req, classify.FromAnalyzeConfig(analyzeCfg))
				if b, err := json.Marshal(sig); err == nil {
					signalJSON = string(b)
				}
			}
		}
	}
	// Calculate cost: only charge for successful requests (statusCode < 400)
	cost := 0.0
	if statusCode < 400 {
		cost = costUSD(model, inputTokens, outputTokens, cacheRead, cacheWrite, pricing)
	}

	ua := parseUA(userAgent, isOpenClaw, isHermes)
	// For DB is_openclaw field: both openclaw and hermes count as lobster traffic
	isLobster := isOpenClaw || isHermes
	// Tag with geolocation: Observe counts the request and returns the known
	// city (empty until check --ip2region resolves it) plus HQ classification.
	var city string
	var isHQ bool
	if h.ipGeo != nil {
		city, isHQ = h.ipGeo.Observe(clientIP)
	}

	h.collector.Emit(stats.Record{
		UserID:           info.UserID,
		GroupID:          info.GroupID,
		APIKeyID:         info.KeyID,
		KeyStr:           keyStr,
		Model:            model,
		Backend:          backendName,
		InputTokens:      inputTokens,
		OutputTokens:     outputTokens,
		TotalTokens:      total,
		CacheReadTokens:  cacheRead,
		CacheWriteTokens: cacheWrite,
		CostUSD:          cost,
		StatusCode:       statusCode,
		Latency:          latency,
		IsOpenClaw:       isLobster,
		IsDowngraded:     isDowngraded,
		UA:               ua,
		ErrorReason:      reasonCode(ClassifyError(statusCode, nil), statusCode, false),
		IP:               clientIP,
		City:             city,
		IsHQ:             isHQ,
		SignalJSON:       signalJSON,
		RequestRole:      requestRole,
	})

	// Accumulate backend daily cost for per-user quota tracking (统一统计所有请求)
	if cost > 0 {
		h.keyStore.AddDailyCost(info.UserID, cost)
	}
}

func logBackendAnomaly(msg string, keyInfo interface{}, backendName, model string, statusCode int, reqBody, respBody []byte, latency time.Duration, reqErr error) {
	fields := logrus.Fields{
		"backend":     backendName,
		"model":       model,
		"status_code": statusCode,
		"latency_ms":  latency.Milliseconds(),
	}
	if reqErr != nil {
		fields["error"] = reqErr.Error()
	}
	if info, ok := keyInfo.(*auth.KeyInfo); ok && info != nil {
		fields["itcode"] = info.Itcode
		fields["user_id"] = info.UserID
	}
	if len(reqBody) > 0 {
		body := string(reqBody)
		if len(body) > 4096 {
			body = body[:4096] + "...(truncated)"
		}
		fields["request_body"] = body
	}
	if len(respBody) > 0 {
		resp := string(respBody)
		if len(resp) > 4096 {
			resp = resp[:4096] + "...(truncated)"
		}
		fields["response_body"] = resp
	}
	logger.LogBackendRequest(msg, fields, "request_body", "response_body")
}

// ChatCompletions handles POST /v1/chat/completions (OpenAI style).
func (h *Handler) ChatCompletions(c *gin.Context) {
	h.forward(c, "/v1/chat/completions")
}

// Messages handles POST /v1/messages (Anthropic style).
func (h *Handler) Messages(c *gin.Context) {
	h.forward(c, "/v1/messages")
}

// Models handles GET /v1/models. When a backend model whitelist is configured,
// the response is the union of those lists for prefixes that currently have a
// routable backend. Otherwise it fetches from an upstream backend and keeps
// only Claude models. Public models are appended from the extra_models context.
func (h *Handler) Models(c *gin.Context) {
	h.mu.RLock()
	cfg := h.config
	h.mu.RUnlock()
	if cfg != nil && len(cfg.BackendModelWhitelist) > 0 {
		if h.modelsFromWhitelist(c, cfg) {
			return
		}
	}

	backend := h.lb.Pick()
	if backend == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "no available backend"})
		return
	}

	url := strings.TrimRight(backend.URL, "/") + "/v1/models"
	req, err := http.NewRequestWithContext(c.Request.Context(), "GET", url, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "create request failed"})
		return
	}
	req.Header.Set("Authorization", "Bearer "+backend.APIKey)

	resp, err := backend.Client().Do(req)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "upstream request failed"})
		return
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "read upstream response failed"})
		return
	}

	var result struct {
		Data []gin.H `json:"data"`
	}
	if err := json.Unmarshal(respBody, &result); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "parse upstream response failed"})
		return
	}

	// Filter: keep only models whose id contains "claude"
	var filtered []gin.H
	for _, m := range result.Data {
		id, _ := m["id"].(string)
		if strings.Contains(strings.ToLower(id), "claude") {
			filtered = append(filtered, m)
		}
	}

	if extra, ok := c.Get("extra_models"); ok {
		if extraModels, ok := extra.([]gin.H); ok {
			filtered = append(filtered, extraModels...)
		}
	}

	c.JSON(http.StatusOK, gin.H{"object": "list", "data": filtered})
}

// modelsFromWhitelist writes the configured model ids for prefixes that have
// a routable backend, then appends public models from the request context.
// It returns false when no covered prefix is routable so the caller can fall
// back to the legacy upstream listing.
func (h *Handler) modelsFromWhitelist(c *gin.Context, cfg *config.Config) bool {
	ids := cfg.AdvertisedModels(h.lb.RoutableNames())
	if len(ids) == 0 {
		return false
	}
	filtered := make([]gin.H, 0, len(ids))
	for _, id := range ids {
		filtered = append(filtered, gin.H{"id": id, "object": "model"})
	}
	if extra, ok := c.Get("extra_models"); ok {
		if extraModels, ok := extra.([]gin.H); ok {
			filtered = append(filtered, extraModels...)
		}
	}
	c.JSON(http.StatusOK, gin.H{"object": "list", "data": filtered})
	return true
}

// Passthrough forwards any other /v1/* path to the upstream backend.
func (h *Handler) Passthrough(c *gin.Context) {
	h.forward(c, "/v1"+c.Param("path"))
}

// UpdateModelReplacements hot-swaps the model replacement map.
func (h *Handler) UpdateModelReplacements(m map[string]string) {
	h.mu.Lock()
	h.modelReplacements = m
	h.mu.Unlock()
}

// UpdateConfig updates the handler config and rebuilds the web-search client
// when the websearch section changed (SIGHUP hot-reload).
func (h *Handler) UpdateConfig(cfg *config.Config) {
	h.mu.Lock()
	h.config = cfg
	if cfg != nil {
		h.webSearchCfg = cfg.WebSearch
		if cfg.WebSearch.Enabled && cfg.WebSearch.SearchURL != "" {
			provider, err := websearch.NewSearchProvider(cfg.WebSearch)
			if err != nil {
				logger.Warnf("websearch: failed to create provider %q: %v", cfg.WebSearch.Provider, err)
				h.searchProvider = nil
			} else {
				h.searchProvider = provider
			}
		} else {
			h.searchProvider = nil
		}
	}
	h.mu.Unlock()
}

// ReplaceModelInBody rewrites the "model" field in a JSON request body from
// oldModel to newModel. Fast-path byte replacement handles the common
// "model":"value" and "model": "value" forms while preserving exact formatting;
// other valid JSON whitespace falls back to sjson so the forwarded body cannot
// silently keep the old model. It is idempotent: when oldModel == newModel (or
// oldModel is absent) the body is returned unchanged.
func ReplaceModelInBody(body []byte, oldModel, newModel string) []byte {
	if oldModel == newModel {
		return body
	}
	replaced := bytes.Replace(body, []byte(`"model":"`+oldModel+`"`), []byte(`"model":"`+newModel+`"`), 1)
	if !bytes.Equal(replaced, body) {
		return replaced
	}
	replaced = bytes.Replace(body, []byte(`"model": "`+oldModel+`"`), []byte(`"model": "`+newModel+`"`), 1)
	if !bytes.Equal(replaced, body) {
		return replaced
	}
	if got, n := topLevelModel(body); n == 1 && got == oldModel {
		if out, err := sjson.SetBytes(body, "model", newModel); err == nil {
			return out
		}
	}
	return body
}
