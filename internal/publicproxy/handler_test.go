package publicproxy

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/wjzhangq/claude-gateway/config"
	"github.com/wjzhangq/claude-gateway/internal/auth"
	"github.com/wjzhangq/claude-gateway/internal/tokenest"
	"github.com/wjzhangq/claude-gateway/internal/usage"
)

func TestConsumeSSELines(t *testing.T) {
	cases := []struct {
		name                            string
		input                           []byte
		wantRemainder                   string
		wantIn, wantOut, wantCR, wantCW int
		wantSawUsage                    bool
		wantOutCountsCJK                int // tokenest.Counts.CJK as proxy
	}{
		{
			name: "anthropic message_start with cache",
			input: []byte(`data: {"type":"message_start","message":{"usage":{"input_tokens":12,"output_tokens":1,"cache_read_input_tokens":2000,"cache_creation_input_tokens":300}}}
data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"你好"}}
`),
			wantRemainder: "",
			wantIn:        12, wantOut: 1, wantCR: 2000, wantCW: 300,
			wantSawUsage:     true,
			wantOutCountsCJK: 2, // "你好"
		},
		{
			name: "anthropic message_delta overwrites output",
			input: []byte(`data: {"type":"message_start","message":{"usage":{"input_tokens":50}}}
data: {"type":"message_delta","usage":{"output_tokens":200}}
`),
			wantRemainder: "",
			wantIn:        50, wantOut: 200, wantCR: 0, wantCW: 0,
			wantSawUsage: true,
		},
		{
			name:          "partial line kept as remainder",
			input:         []byte("data: {\"usage\":{\"input_tokens\":10}}\ndata: partial"),
			wantRemainder: "data: partial",
			wantIn:        10, wantOut: 0, wantCR: 0, wantCW: 0,
			wantSawUsage:     true,
			wantOutCountsCJK: 0,
		},
		{
			name:          "no usage events",
			input:         []byte("data: {\"type\":\"ping\"}\ndata: [DONE]\n"),
			wantRemainder: "",
			wantIn:        0, wantOut: 0, wantCR: 0, wantCW: 0,
			wantSawUsage:     false,
			wantOutCountsCJK: 0,
		},
		{
			name:          "openai format",
			input:         []byte(`data: {"usage":{"prompt_tokens":77,"completion_tokens":33}}` + "\n"),
			wantRemainder: "",
			wantIn:        77, wantOut: 33, wantCR: 0, wantCW: 0,
			wantSawUsage:     true,
			wantOutCountsCJK: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var acc usage.Accumulator
			var outCounts tokenest.Counts
			remainder, acc := consumeSSELines(tc.input, acc, &outCounts)

			if string(remainder) != tc.wantRemainder {
				t.Errorf("remainder: got %q, want %q", remainder, tc.wantRemainder)
			}
			if acc.Input != tc.wantIn {
				t.Errorf("Input: got %d, want %d", acc.Input, tc.wantIn)
			}
			if acc.Output != tc.wantOut {
				t.Errorf("Output: got %d, want %d", acc.Output, tc.wantOut)
			}
			if acc.CacheRead != tc.wantCR {
				t.Errorf("CacheRead: got %d, want %d", acc.CacheRead, tc.wantCR)
			}
			if acc.CacheWrite != tc.wantCW {
				t.Errorf("CacheWrite: got %d, want %d", acc.CacheWrite, tc.wantCW)
			}
			if acc.SawUsage != tc.wantSawUsage {
				t.Errorf("SawUsage: got %v, want %v", acc.SawUsage, tc.wantSawUsage)
			}
			if outCounts.CJK != tc.wantOutCountsCJK {
				t.Errorf("outCounts.CJK: got %d, want %d", outCounts.CJK, tc.wantOutCountsCJK)
			}
		})
	}
}

// TestConsumeSSELinesMultipleCallsAccumulate verifies value-passing semantics:
// the caller must capture returned acc on every call.
func TestConsumeSSELinesMultipleCallsAccumulate(t *testing.T) {
	chunk1 := []byte("data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10}}}\n")
	chunk2 := []byte("data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":20}}\n")

	var acc usage.Accumulator
	var outCounts tokenest.Counts

	_, acc = consumeSSELines(chunk1, acc, &outCounts)
	if acc.Input != 10 || acc.Output != 0 {
		t.Fatalf("after chunk1: got (%d,%d), want (10,0)", acc.Input, acc.Output)
	}

	_, acc = consumeSSELines(chunk2, acc, &outCounts)
	if acc.Input != 10 || acc.Output != 20 {
		t.Errorf("after chunk2: got (%d,%d), want (10,20) — accumulation failed", acc.Input, acc.Output)
	}
}

// ─── Tests for per-provider monthly limit enforcement ───

// newTestContext builds a gin context with a recorder so CheckMonthlyLimit's
// 429 response can be inspected.
func newTestContext() (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	return c, w
}

func TestCheckMonthlyLimit_UnlimitedWhenZero(t *testing.T) {
	ks := auth.NewKeyStore()
	h := NewHandler(nil, ks, nil)
	// Spend far above any plausible cap; the provider has no limit configured.
	ks.AddPublicMonthlyCost(1, "kimi", 9999)

	provider := &config.PublicProvider{Name: "kimi", MonthlyLimitUSD: 0}
	c, w := newTestContext()

	if h.CheckMonthlyLimit(c, &auth.KeyInfo{UserID: 1}, provider) {
		t.Error("CheckMonthlyLimit rejected the request although monthly_limit_usd is 0 (unlimited)")
	}
	if w.Code == 429 {
		t.Error("handler wrote 429 despite no configured limit")
	}
}

func TestCheckMonthlyLimit_AllowsUnderLimit(t *testing.T) {
	ks := auth.NewKeyStore()
	h := NewHandler(nil, ks, nil)
	ks.AddPublicMonthlyCost(1, "kimi", 9.99)

	provider := &config.PublicProvider{Name: "kimi", MonthlyLimitUSD: 10}
	c, _ := newTestContext()

	if h.CheckMonthlyLimit(c, &auth.KeyInfo{UserID: 1}, provider) {
		t.Error("CheckMonthlyLimit rejected a user still under the cap (9.99 < 10)")
	}
}

func TestCheckMonthlyLimit_RejectsAtOrOverLimit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		spent float64
	}{
		{"exactly at limit", 10},
		{"over limit", 12.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ks := auth.NewKeyStore()
			h := NewHandler(nil, ks, nil)
			ks.AddPublicMonthlyCost(1, "kimi", tc.spent)

			provider := &config.PublicProvider{Name: "kimi", MonthlyLimitUSD: 10}
			c, w := newTestContext()

			if !h.CheckMonthlyLimit(c, &auth.KeyInfo{UserID: 1}, provider) {
				t.Fatalf("CheckMonthlyLimit allowed the request at spend=%v, limit=10", tc.spent)
			}
			if w.Code != 429 {
				t.Errorf("status = %d, want 429", w.Code)
			}
			if body := w.Body.String(); !strings.Contains(body, "kimi") {
				t.Errorf("response body %q does not name the provider", body)
			}
		})
	}
}

// Each provider carries its own budget: exhausting kimi must not block minimax.
func TestCheckMonthlyLimit_BudgetsAreIndependentPerProvider(t *testing.T) {
	ks := auth.NewKeyStore()
	h := NewHandler(nil, ks, nil)
	ks.AddPublicMonthlyCost(1, "kimi", 20)

	kimi := &config.PublicProvider{Name: "kimi", MonthlyLimitUSD: 10}
	minimax := &config.PublicProvider{Name: "minimax", MonthlyLimitUSD: 10}
	info := &auth.KeyInfo{UserID: 1}

	c1, _ := newTestContext()
	if !h.CheckMonthlyLimit(c1, info, kimi) {
		t.Error("kimi should be rejected after spending 20 against a 10 cap")
	}
	c2, _ := newTestContext()
	if h.CheckMonthlyLimit(c2, info, minimax) {
		t.Error("minimax was rejected; kimi spend must not consume the minimax budget")
	}
}

// One user's spend must not count against another's cap.
func TestCheckMonthlyLimit_BudgetsAreIndependentPerUser(t *testing.T) {
	ks := auth.NewKeyStore()
	h := NewHandler(nil, ks, nil)
	ks.AddPublicMonthlyCost(1, "kimi", 20)

	provider := &config.PublicProvider{Name: "kimi", MonthlyLimitUSD: 10}

	c, _ := newTestContext()
	if h.CheckMonthlyLimit(c, &auth.KeyInfo{UserID: 2}, provider) {
		t.Error("user 2 was rejected for user 1's spend")
	}
}

// A nil provider or an unusable keyInfo must not reject the request: the
// limit cannot be evaluated, and failing closed would break public routing.
func TestCheckMonthlyLimit_NilInputsDoNotReject(t *testing.T) {
	h := NewHandler(nil, auth.NewKeyStore(), nil)
	provider := &config.PublicProvider{Name: "kimi", MonthlyLimitUSD: 10}

	c, _ := newTestContext()
	if h.CheckMonthlyLimit(c, &auth.KeyInfo{UserID: 1}, nil) {
		t.Error("nil provider must not reject")
	}
	if h.CheckMonthlyLimit(c, nil, provider) {
		t.Error("nil keyInfo must not reject")
	}
	if h.CheckMonthlyLimit(c, "not-a-keyinfo", provider) {
		t.Error("keyInfo of the wrong type must not reject")
	}
}
