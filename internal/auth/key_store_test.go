package auth_test

import (
	"sync"
	"testing"
	"time"

	"github.com/wjzhangq/claude-gateway/internal/auth"
)

func TestSnapshotDailyCosts_ReturnsSeededValues(t *testing.T) {
	ks := auth.NewKeyStore()
	today := time.Now().Format("2006-01-02")
	ks.InitDailyCosts(today, map[int64]float64{1: 12.5, 2: 0.25})

	date, costs := ks.SnapshotDailyCosts()

	if date != today {
		t.Errorf("date = %q, want %q", date, today)
	}
	if len(costs) != 2 {
		t.Fatalf("len(costs) = %d, want 2", len(costs))
	}
	if costs[1] != 12.5 {
		t.Errorf("costs[1] = %v, want 12.5", costs[1])
	}
	if costs[2] != 0.25 {
		t.Errorf("costs[2] = %v, want 0.25", costs[2])
	}
}

// The snapshot must be a copy: callers hand it to JSON encoders and filters,
// and must not be able to corrupt the live counters that gate enforcement.
func TestSnapshotDailyCosts_ReturnsCopy(t *testing.T) {
	ks := auth.NewKeyStore()
	ks.InitDailyCosts(time.Now().Format("2006-01-02"), map[int64]float64{1: 10})

	_, costs := ks.SnapshotDailyCosts()
	costs[1] = 999
	costs[42] = 777

	if got := ks.GetDailyCost(1); got != 10 {
		t.Errorf("mutating the snapshot changed the store: GetDailyCost(1) = %v, want 10", got)
	}
	if got := ks.GetDailyCost(42); got != 0 {
		t.Errorf("mutating the snapshot added an entry: GetDailyCost(42) = %v, want 0", got)
	}
}

// Seeded with a stale date, the snapshot must report today and no spend —
// same rollover semantics as GetDailyCost.
func TestSnapshotDailyCosts_ResetsOnDateRollover(t *testing.T) {
	ks := auth.NewKeyStore()
	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	ks.InitDailyCosts(yesterday, map[int64]float64{1: 10, 2: 20})

	date, costs := ks.SnapshotDailyCosts()

	if want := time.Now().Format("2006-01-02"); date != want {
		t.Errorf("date = %q, want %q", date, want)
	}
	if len(costs) != 0 {
		t.Errorf("costs = %v, want empty after rollover", costs)
	}
}

func TestSnapshotDailyCosts_Concurrent(t *testing.T) {
	ks := auth.NewKeyStore()
	ks.InitDailyCosts(time.Now().Format("2006-01-02"), nil)

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			ks.AddDailyCost(int64(n%5), 1)
		}(i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, costs := ks.SnapshotDailyCosts(); costs == nil {
				t.Error("snapshot returned a nil map")
			}
		}()
	}
	wg.Wait()

	_, costs := ks.SnapshotDailyCosts()
	var total float64
	for _, c := range costs {
		total += c
	}
	if total != 50 {
		t.Errorf("total spend = %v, want 50", total)
	}
}

// ─── Tests for public monthly cost tracking ───

func TestPublicMonthlyCost_AddAndGet(t *testing.T) {
	ks := auth.NewKeyStore()

	// Add cost for user 1, provider kimi
	ks.AddPublicMonthlyCost(1, "kimi", 5.5)
	ks.AddPublicMonthlyCost(1, "kimi", 2.5)

	got := ks.GetPublicMonthlyCost(1, "kimi")
	if got != 8.0 {
		t.Errorf("GetPublicMonthlyCost(1, kimi) = %.1f, want 8.0", got)
	}

	// Different provider, same user
	ks.AddPublicMonthlyCost(1, "minimax", 3.0)
	got = ks.GetPublicMonthlyCost(1, "minimax")
	if got != 3.0 {
		t.Errorf("GetPublicMonthlyCost(1, minimax) = %.1f, want 3.0", got)
	}

	// Verify kimi cost unaffected
	got = ks.GetPublicMonthlyCost(1, "kimi")
	if got != 8.0 {
		t.Errorf("after adding minimax, kimi cost = %.1f, want 8.0", got)
	}
}

func TestPublicMonthlyCost_InitAndReset(t *testing.T) {
	ks := auth.NewKeyStore()
	month := time.Now().Format("2006-01")

	// Seed initial costs
	initial := map[auth.PublicMonthlyCostKey]float64{
		{UserID: 1, Provider: "kimi"}:     10.0,
		{UserID: 2, Provider: "minimax"}: 5.0,
	}
	ks.InitPublicMonthlyCosts(month, initial)

	// Verify seeded values
	if got := ks.GetPublicMonthlyCost(1, "kimi"); got != 10.0 {
		t.Errorf("after init, GetPublicMonthlyCost(1, kimi) = %.1f, want 10.0", got)
	}
	if got := ks.GetPublicMonthlyCost(2, "minimax"); got != 5.0 {
		t.Errorf("after init, GetPublicMonthlyCost(2, minimax) = %.1f, want 5.0", got)
	}

	// Add more cost (should accumulate, not overwrite)
	ks.AddPublicMonthlyCost(1, "kimi", 1.0)
	if got := ks.GetPublicMonthlyCost(1, "kimi"); got != 11.0 {
		t.Errorf("after AddPublicMonthlyCost, GetPublicMonthlyCost(1, kimi) = %.1f, want 11.0", got)
	}
}

func TestPublicMonthlyCost_IgnoresNonPositive(t *testing.T) {
	ks := auth.NewKeyStore()

	ks.AddPublicMonthlyCost(1, "kimi", 0)
	ks.AddPublicMonthlyCost(1, "kimi", -5.0)

	if got := ks.GetPublicMonthlyCost(1, "kimi"); got != 0 {
		t.Errorf("after adding non-positive costs, got %.1f, want 0", got)
	}
}

func TestPublicMonthlyCost_ThreadSafe(t *testing.T) {
	ks := auth.NewKeyStore()
	var wg sync.WaitGroup

	// 20 goroutines, each adding cost for different user+provider pairs
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(uid int64, prov string) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				ks.AddPublicMonthlyCost(uid, prov, 1.0)
			}
		}(int64(i%5), []string{"kimi", "minimax", "deepseek"}[i%3])
	}
	wg.Wait()

	// Verify total (should be stable despite concurrent access)
	var total float64
	for uid := int64(0); uid < 5; uid++ {
		for _, prov := range []string{"kimi", "minimax", "deepseek"} {
			total += ks.GetPublicMonthlyCost(uid, prov)
		}
	}
	if total != 200.0 {
		t.Errorf("total accumulated = %.1f, want 200.0", total)
	}
}
