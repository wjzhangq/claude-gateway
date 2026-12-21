package proxy

import (
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wjzhangq/claude-gateway/config"
	"github.com/wjzhangq/claude-gateway/internal/auth"
	"github.com/wjzhangq/claude-gateway/internal/middleware"
)

func whitelistConfig() *config.Config {
	return &config.Config{
		BackendModelWhitelist: []config.BackendModelWhitelist{
			{
				Prefix: "lianxiang",
				Models: []config.BackendModelRule{
					{Name: "claude-sonnet-5-5", Responses: false},
					{Name: "claude-only-lx", Responses: false},
				},
			},
			{
				Prefix: "dasheng",
				Models: []config.BackendModelRule{
					{Name: "claude-sonnet-5-5", Responses: false},
					{Name: "gpt-6.3-astra", Responses: true},
				},
			},
		},
	}
}

func whitelistHandler(lxURL, dsURL string, cfg *config.Config) (*Handler, *Backend, *Backend) {
	lb := &LoadBalancer{nowFn: time.Now, rng: rand.New(rand.NewSource(1))}
	lx := lb.newBackend(config.BackendAPI{Name: "lianxiang-01", URL: lxURL, APIKey: "k", Weight: 100, Enabled: true})
	ds := lb.newBackend(config.BackendAPI{Name: "dasheng-01", URL: dsURL, APIKey: "k", Weight: 1, Enabled: true})
	lb.backends = []*Backend{lx, ds}
	lb.updateCapacities()
	return NewHandler(lb, nil, nil, cfg, nil), lx, ds
}

func postJSON(h *Handler, path, body string) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	if strings.HasSuffix(path, "/responses") {
		h.ServeResponses(c, []byte(body))
		return w
	}
	h.forward(c, path)
	return w
}

func TestForward_GPTSkipsLianxiang(t *testing.T) {
	var lxHits, dsHits atomic.Int32
	lx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lxHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer lx.Close()
	ds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dsHits.Add(1)
		if r.URL.Path != "/v1/messages" {
			t.Errorf("path = %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer ds.Close()

	h, _, _ := whitelistHandler(lx.URL, ds.URL, whitelistConfig())
	w := postJSON(h, "/v1/messages", `{"model":"gpt-6.3-astra","messages":[]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
	}
	if lxHits.Load() != 0 || dsHits.Load() != 1 {
		t.Fatalf("hits lianxiang=%d dasheng=%d", lxHits.Load(), dsHits.Load())
	}
}

func TestForward_ThinkingSuffixUsesBaseModel(t *testing.T) {
	var sawModel atomic.Value
	handler := func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sawModel.Store(string(body))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}
	ds := httptest.NewServer(http.HandlerFunc(handler))
	defer ds.Close()
	lx := httptest.NewServer(http.HandlerFunc(handler))
	defer lx.Close()

	h, _, _ := whitelistHandler(lx.URL, ds.URL, whitelistConfig())
	w := postJSON(h, "/v1/messages", `{"model":"claude-sonnet-5-5-thinking","messages":[]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
	}
	got, _ := sawModel.Load().(string)
	if !strings.Contains(got, `"model":"claude-sonnet-5-5"`) || strings.Contains(got, "-thinking") {
		t.Fatalf("forwarded body = %s", got)
	}
}

func TestForward_UnknownModelIs404(t *testing.T) {
	lx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("unlisted model must not be forwarded")
	}))
	defer lx.Close()
	ds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("unlisted model must not be forwarded")
	}))
	defer ds.Close()

	h, _, _ := whitelistHandler(lx.URL, ds.URL, whitelistConfig())
	w := postJSON(h, "/v1/messages", `{"model":"gpt-nope","messages":[]}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"type":"error"`) || !strings.Contains(w.Body.String(), `"message"`) {
		t.Fatalf("body = %s, want structured error", w.Body.String())
	}
}

func TestServeResponses_Flag(t *testing.T) {
	var path atomic.Value
	var hits atomic.Int32
	ds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		path.Store(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp","output":[]}`)
	}))
	defer ds.Close()
	lx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("lianxiang must not receive gpt responses traffic")
	}))
	defer lx.Close()

	h, _, _ := whitelistHandler(lx.URL, ds.URL, whitelistConfig())

	rejected := postJSON(h, "/v1/responses", `{"model":"claude-sonnet-5-5","input":"hi"}`)
	if rejected.Code != http.StatusBadRequest {
		t.Fatalf("responses false status = %d body = %s", rejected.Code, rejected.Body.String())
	}
	if hits.Load() != 0 {
		t.Fatal("responses false must not call upstream")
	}

	native := postJSON(h, "/v1/responses", `{"model":"gpt-6.3-astra","input":"hi"}`)
	if native.Code != http.StatusOK {
		t.Fatalf("responses true status = %d body = %s", native.Code, native.Body.String())
	}
	gotPath, _ := path.Load().(string)
	if gotPath != "/v1/responses" || hits.Load() != 1 {
		t.Fatalf("path=%s hits=%d", gotPath, hits.Load())
	}
}

// TestServeResponses_NativeResolvesModelOnce guards against resolving the
// model twice on the native responses path: model_replacements runs once, so
// a second pass must not chain "foo" -> "bar" -> "baz".
func TestServeResponses_NativeResolvesModelOnce(t *testing.T) {
	var gotBody atomic.Value
	ds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody.Store(string(b))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp","output":[]}`)
	}))
	defer ds.Close()

	lb := &LoadBalancer{nowFn: time.Now, rng: rand.New(rand.NewSource(1))}
	be := lb.newBackend(config.BackendAPI{Name: "dasheng-01", URL: ds.URL, APIKey: "k", Weight: 1, Enabled: true})
	lb.backends = []*Backend{be}
	lb.updateCapacities()
	cfg := &config.Config{
		BackendModelWhitelist: []config.BackendModelWhitelist{{
			Prefix: "dasheng",
			Models: []config.BackendModelRule{{Name: "bar", Responses: true}},
		}},
	}
	h := NewHandler(lb, nil, nil, cfg, map[string]string{"foo": "bar", "bar": "baz"})

	w := postJSON(h, "/v1/responses", `{"model":"foo","input":"hi"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
	}
	got, _ := gotBody.Load().(string)
	if !strings.Contains(got, `"model":"bar"`) || strings.Contains(got, "baz") {
		t.Fatalf("forwarded body = %s, want single replacement to bar", got)
	}
}

// TestServeResponses_AllowedModelNoBackendIs404 checks that the conversion
// path reports 404 (not a retryable 503) when the whitelist restricts the
// request to backends that are currently unroutable.
func TestServeResponses_AllowedModelNoBackendIs404(t *testing.T) {
	cfg := &config.Config{
		BackendModelWhitelist: []config.BackendModelWhitelist{{
			Prefix: "dasheng",
			Models: []config.BackendModelRule{{Name: "claude-sonnet-5-5", Responses: false}},
		}},
	}
	h, lx, _ := whitelistHandler("http://lx", "http://ds", cfg)
	lx.state.Store(stateIsolated)

	w := postJSON(h, "/v1/responses", `{"model":"claude-unlisted","input":"hi"}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d body = %s, want 404", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"invalid_request_error"`) {
		t.Fatalf("body = %s, want invalid_request_error", w.Body.String())
	}
}

func TestModels_UnionOfRoutablePrefixes(t *testing.T) {
	h, lx, _ := whitelistHandler("http://lx", "http://ds", whitelistConfig())
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	c.Set("extra_models", []gin.H{{"id": "kimi-k2.5", "object": "model"}})
	h.Models(c)
	body := w.Body.String()
	for _, id := range []string{"claude-sonnet-5-5", "claude-only-lx", "gpt-6.3-astra", "kimi-k2.5"} {
		if !strings.Contains(body, id) {
			t.Fatalf("missing %s in %s", id, body)
		}
	}

	lx.state.Store(stateIsolated)
	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	h.Models(c)
	body = w.Body.String()
	if strings.Contains(body, "claude-only-lx") || !strings.Contains(body, "gpt-6.3-astra") {
		t.Fatalf("routable filter failed: %s", body)
	}
}

func TestFailover_StaysInsideAllowSet(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"type":"error","error":{"message":"invalid x-api-key"}}`)
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("failover left the allow set")
		w.WriteHeader(http.StatusOK)
	}))
	defer good.Close()

	h, badBE := failoverHandler(t, bad.URL, good.URL)
	c := failoverGinContext()
	c.Set(ctxBackendAllow, map[string]bool{"bad": true})
	got, resp, err, _ := h.doRequestWithFailover(c, badBE, "/v1/messages", []byte(`{}`), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if got.Name != "bad" || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("backend=%s status=%d", got.Name, resp.StatusCode)
	}
}

func TestForward_DuplicateModelKeyRejected(t *testing.T) {
	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	lx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer lx.Close()

	h, _, _ := whitelistHandler(lx.URL, srv.URL, whitelistConfig())
	w := postJSON(h, "/v1/messages", `{"model":"gpt-6.3-astra","model":"gpt-unlisted","messages":[]}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body = %s, want 400", w.Code, w.Body.String())
	}
	if hit {
		t.Fatal("duplicate model body must not reach upstream")
	}
}

func TestForward_ModelReplacementHandlesWhitespace(t *testing.T) {
	var got atomic.Value
	record := func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.Store(string(b))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}
	ds := httptest.NewServer(http.HandlerFunc(record))
	defer ds.Close()
	lx := httptest.NewServer(http.HandlerFunc(record))
	defer lx.Close()

	h, _, _ := whitelistHandler(lx.URL, ds.URL, whitelistConfig())
	body := "{\n  \"model\" : \"claude-sonnet-5-5-thinking\",\n  \"messages\":[]\n}"
	w := postJSON(h, "/v1/messages", body)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
	}
	fwd, _ := got.Load().(string)
	if !strings.Contains(fwd, `"claude-sonnet-5-5"`) || strings.Contains(fwd, "-thinking") {
		t.Fatalf("forwarded body = %s, want base model", fwd)
	}
}

func TestModels_FallsBackToLegacyUpstream(t *testing.T) {
	lx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("path = %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"claude-legacy-model"}]}`)
	}))
	defer lx.Close()
	cfg := &config.Config{
		BackendModelWhitelist: []config.BackendModelWhitelist{{
			Prefix: "dasheng",
			Models: []config.BackendModelRule{{Name: "claude-sonnet-5-5"}},
		}},
	}
	h, _, ds := whitelistHandler(lx.URL, "http://ds", cfg)
	ds.state.Store(stateIsolated)

	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	h.Models(c)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "claude-legacy-model") {
		t.Fatalf("status = %d body = %s, want legacy upstream models", w.Code, w.Body.String())
	}
}

func TestForward_DowngradedPeriodBypassesWhitelist(t *testing.T) {
	fb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer fb.Close()

	h, _, _ := whitelistHandler("http://lx", "http://ds", whitelistConfig())
	h.config.Fallback = "claude-fallback"
	h.config.DowngradedTTL = time.Hour
	h.config.PublicProviders = []config.PublicProvider{{
		Name: "fb", AnthropicURL: fb.URL, APIKey: "k", Enabled: true,
		Models: []string{"claude-fallback"},
	}}
	ks := auth.NewKeyStore()
	info := &auth.KeyInfo{
		UserID: 1, Itcode: "u1", Channel: "backend",
		AutoDowngrade: true, DowngradedUntil: time.Now().Add(time.Hour),
	}
	ks.Add("sk-test", info)
	h.keyStore = ks

	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"gpt-unlisted","messages":[]}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("Authorization", "Bearer sk-test")
	c.Set(middleware.CtxKeyInfo, info)
	h.forward(c, "/v1/messages")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s, want downgraded fallback success", w.Code, w.Body.String())
	}
}
