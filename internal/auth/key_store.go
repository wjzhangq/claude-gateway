package auth

import (
	"crypto/rand"
	"fmt"
	"sync"
	"time"

	"github.com/wjzhangq/claude-gateway/internal/model"
)

// PublicMonthlyCostKey uniquely identifies a user + provider monthly cost bucket.
type PublicMonthlyCostKey struct {
	UserID   int64
	Provider string
}

// KeyInfo is the in-memory representation of an active API key.
type KeyInfo struct {
	KeyID            int64
	UserID           int64
	GroupID          int
	Itcode           string
	DailyQuotaUSD    float64   // 0 = unlimited (backend channel daily quota in USD)
	AWSDailyQuotaUSD float64   // 0 = unlimited (aws channel daily quota in USD)
	UserStatus       string    // active | disabled
	AWSEnabled       bool      // whether user has AWS Bedrock access
	CreatedAt        time.Time // key creation time
	AutoDowngrade    bool      // whether auto-downgrade is enabled
	DowngradedUntil  time.Time // if set and in future, skip original model and use GPT directly
	LastUsedAt       time.Time // updated in-memory on every request, flushed to DB periodically
	Channel          string    // "backend" | "aws"
	LockedModel      string    // "" = no lock; non-empty = force this model on every request
	// Cost accumulators (write-back pattern, flushed to DB periodically)
	backendCostDelta float64 // pending backend cost not yet written to DB
	awsCostDelta     float64 // retired with the AWS channel; never accrued, kept for struct stability
	costDirty        bool    // true if cost needs flush
}

// KeyStore holds all active API keys in memory for O(1) lookup.
type KeyStore struct {
	mu                     sync.RWMutex
	keys                   map[string]*KeyInfo              // key string -> KeyInfo
	dailyCosts             map[int64]float64                // userID -> today's accumulated backend cost (USD)
	dailyCostDate          string                           // "YYYY-MM-DD" of the current daily cost window
	awsDailyCosts          map[int64]float64                // userID -> today's accumulated AWS cost (USD)
	awsDailyCostDate       string                           // "YYYY-MM-DD" of the current AWS daily cost window
	awsMonthlyCosts        map[int64]float64                // userID -> this month's accumulated AWS cost (USD)
	awsMonthlyCostMonth    string                           // "YYYY-MM" of the current AWS monthly cost window
	publicMonthlyCosts     map[PublicMonthlyCostKey]float64 // (userID, provider) -> this month's accumulated cost (USD)
	publicMonthlyCostMonth string                           // "YYYY-MM" of the current public monthly cost window
	publicMonthlyRequests  map[PublicMonthlyCostKey]int     // (userID, provider) -> this month's request count
	quotaOverrides         map[int64]float64                // userID -> active quota_usd override (0 = no override)
}

// NewKeyStore creates an empty KeyStore.
func NewKeyStore() *KeyStore {
	return &KeyStore{
		keys:                  make(map[string]*KeyInfo),
		dailyCosts:            make(map[int64]float64),
		awsDailyCosts:         make(map[int64]float64),
		awsMonthlyCosts:       make(map[int64]float64),
		publicMonthlyCosts:    make(map[PublicMonthlyCostKey]float64),
		publicMonthlyRequests: make(map[PublicMonthlyCostKey]int),
		quotaOverrides:        make(map[int64]float64),
	}
}

// Load replaces the entire key map (called at startup or reload).
func (ks *KeyStore) Load(keys []model.APIKey, users map[int64]*model.User) {
	m := make(map[string]*KeyInfo, len(keys))
	for _, k := range keys {
		if k.Status != "active" {
			continue
		}
		u, ok := users[k.UserID]
		if !ok || u.Status != "active" {
			continue
		}
		info := &KeyInfo{
			KeyID:            k.ID,
			UserID:           k.UserID,
			GroupID:          u.GroupID,
			Itcode:           u.Itcode,
			DailyQuotaUSD:    u.DailyQuotaUSD,
			AWSDailyQuotaUSD: u.AWSDailyQuotaUSD,
			UserStatus:       u.Status,
			AWSEnabled:       u.AWSEnabled,
			CreatedAt:        k.CreatedAt,
			AutoDowngrade:    k.AutoDowngrade,
			Channel:          k.Channel,
			LockedModel:      k.LockedModel,
		}
		if k.LastUsedAt != nil {
			info.LastUsedAt = *k.LastUsedAt
		}
		m[k.Key] = info
	}
	ks.mu.Lock()
	ks.keys = m
	ks.mu.Unlock()
}

// Get looks up a key; returns nil if not found or inactive.
func (ks *KeyStore) Get(key string) *KeyInfo {
	ks.mu.RLock()
	info := ks.keys[key]
	ks.mu.RUnlock()
	return info
}

// Count returns the number of keys in the store.
func (ks *KeyStore) Count() int {
	ks.mu.RLock()
	defer ks.mu.RUnlock()
	return len(ks.keys)
}

// Add inserts or updates a key in memory.
func (ks *KeyStore) Add(key string, info *KeyInfo) {
	ks.mu.Lock()
	ks.keys[key] = info
	ks.mu.Unlock()
}

// Remove deletes a key from memory.
func (ks *KeyStore) Remove(key string) {
	ks.mu.Lock()
	delete(ks.keys, key)
	ks.mu.Unlock()
}

// MarkUsed updates the in-memory LastUsedAt for the given key. O(1), no DB write.
func (ks *KeyStore) MarkUsed(key string, t time.Time) {
	ks.mu.RLock()
	info := ks.keys[key]
	ks.mu.RUnlock()
	if info != nil {
		ks.mu.Lock()
		if info2, ok := ks.keys[key]; ok {
			info2.LastUsedAt = t
		}
		ks.mu.Unlock()
	}
}

// AddCost accumulates cost for a key in memory (channel-aware). No DB write.
func (ks *KeyStore) AddCost(key string, channel string, costUSD float64) {
	if costUSD <= 0 {
		return
	}
	// The AWS channel is retired: nothing should still be reporting cost on it,
	// and accruing it would write to a column no longer being read. Drop it
	// rather than silently folding it into the backend total.
	if channel == "aws" {
		return
	}
	ks.mu.Lock()
	if info, ok := ks.keys[key]; ok {
		info.backendCostDelta += costUSD
		info.costDirty = true
	}
	ks.mu.Unlock()
}

// KeyCostUpdate holds pending cost delta for one key.
type KeyCostUpdate struct {
	KeyID          int64
	BackendCostAdd float64
	AWSCostAdd     float64
}

// FlushCosts returns and resets the pending cost deltas for all dirty keys.
// Callers should persist the returned updates to DB.
func (ks *KeyStore) FlushCosts() []KeyCostUpdate {
	ks.mu.Lock()
	defer ks.mu.Unlock()
	var updates []KeyCostUpdate
	for _, info := range ks.keys {
		if !info.costDirty {
			continue
		}
		// AWSCostAdd stays 0: AddCost no longer accrues AWS cost. The field is
		// kept so the DB update shape and api_keys.aws_cost_usd column are
		// untouched while historical values remain readable.
		updates = append(updates, KeyCostUpdate{
			KeyID:          info.KeyID,
			BackendCostAdd: info.backendCostDelta,
		})
		info.backendCostDelta = 0
		info.costDirty = false
	}
	return updates
}

// FlushLastUsed returns a snapshot of keyID -> LastUsedAt for all keys that have
// been used (LastUsedAt != zero), then resets the dirty tracking.
// Callers should persist this map to DB.
func (ks *KeyStore) FlushLastUsed() map[int64]time.Time {
	ks.mu.RLock()
	result := make(map[int64]time.Time, len(ks.keys))
	for _, info := range ks.keys {
		if !info.LastUsedAt.IsZero() {
			result[info.KeyID] = info.LastUsedAt
		}
	}
	ks.mu.RUnlock()
	return result
}

// SetDowngradedUntil sets the time until which this API key should use GPT directly.
func (ks *KeyStore) SetDowngradedUntil(key string, until time.Time) {
	ks.mu.Lock()
	defer ks.mu.Unlock()
	if info, ok := ks.keys[key]; ok {
		info.DowngradedUntil = until
	}
}

// IsDowngraded checks if the key is currently in the downgraded period.
func (ks *KeyStore) IsDowngraded(key string) bool {
	ks.mu.RLock()
	defer ks.mu.RUnlock()
	if info, ok := ks.keys[key]; ok {
		return !info.DowngradedUntil.IsZero() && time.Now().Before(info.DowngradedUntil)
	}
	return false
}

// UpdateUserStatus updates the UserStatus for all keys belonging to a user.
// If the new status is not "active", all keys for this user are removed from the store.
func (ks *KeyStore) UpdateUserStatus(userID int64, status string) {
	ks.mu.Lock()
	defer ks.mu.Unlock()

	if status != "active" {
		for key, info := range ks.keys {
			if info.UserID == userID {
				delete(ks.keys, key)
			}
		}
	} else {
		for _, info := range ks.keys {
			if info.UserID == userID {
				info.UserStatus = status
			}
		}
	}
}

// ── Daily cost tracking ──────────────────────────────────────────────────────

// todayStr returns the current date as "YYYY-MM-DD" in local time.
func todayStr() string {
	return time.Now().Format("2006-01-02")
}

// checkAndResetDaily resets dailyCosts if the date has rolled over.
// Must be called with ks.mu held (write lock).
func (ks *KeyStore) checkAndResetDaily() {
	today := todayStr()
	if ks.dailyCostDate != today {
		ks.dailyCosts = make(map[int64]float64)
		ks.dailyCostDate = today
	}
}

// AddDailyCost accumulates backend spend for a user today. Thread-safe.
func (ks *KeyStore) AddDailyCost(userID int64, costUSD float64) {
	if costUSD <= 0 {
		return
	}
	ks.mu.Lock()
	ks.checkAndResetDaily()
	ks.dailyCosts[userID] += costUSD
	ks.mu.Unlock()
}

// GetDailyCost returns today's accumulated backend spend for a user. Thread-safe.
func (ks *KeyStore) GetDailyCost(userID int64) float64 {
	ks.mu.Lock()
	ks.checkAndResetDaily()
	cost := ks.dailyCosts[userID]
	ks.mu.Unlock()
	return cost
}

// SnapshotDailyCosts returns the current daily cost window and a copy of
// today's accumulated backend spend per user. The map is a copy, so callers
// may filter or serialise it without touching the live counters that gate
// enforcement. Thread-safe.
func (ks *KeyStore) SnapshotDailyCosts() (string, map[int64]float64) {
	ks.mu.Lock()
	ks.checkAndResetDaily()
	date := ks.dailyCostDate
	costs := make(map[int64]float64, len(ks.dailyCosts))
	for uid, c := range ks.dailyCosts {
		costs[uid] = c
	}
	ks.mu.Unlock()
	return date, costs
}

// InitDailyCosts seeds the in-memory daily cost map from a pre-fetched snapshot.
// date must be "YYYY-MM-DD". Costs map is userID -> cost_usd for that date.
// Call this once at startup (after loading daily_stats from DB).
func (ks *KeyStore) InitDailyCosts(date string, costs map[int64]float64) {
	ks.mu.Lock()
	ks.dailyCostDate = date
	ks.dailyCosts = make(map[int64]float64, len(costs))
	for uid, c := range costs {
		ks.dailyCosts[uid] = c
	}
	ks.mu.Unlock()
}

// ResetDailyCosts clears all accumulated daily costs (e.g. called at midnight).
func (ks *KeyStore) ResetDailyCosts() {
	ks.mu.Lock()
	ks.dailyCosts = make(map[int64]float64)
	ks.dailyCostDate = todayStr()
	ks.awsDailyCosts = make(map[int64]float64)
	ks.awsDailyCostDate = todayStr()
	ks.mu.Unlock()
}

// ── AWS Daily cost tracking ───────────────────────────────────────────────────

// checkAndResetAWSDaily resets awsDailyCosts if the date has rolled over.
// Must be called with ks.mu held (write lock).
func (ks *KeyStore) checkAndResetAWSDaily() {
	today := todayStr()
	if ks.awsDailyCostDate != today {
		ks.awsDailyCosts = make(map[int64]float64)
		ks.awsDailyCostDate = today
	}
}

// AddAWSDailyCost accumulates AWS spend for a user today. Thread-safe.
func (ks *KeyStore) AddAWSDailyCost(userID int64, costUSD float64) {
	if costUSD <= 0 {
		return
	}
	ks.mu.Lock()
	ks.checkAndResetAWSDaily()
	ks.awsDailyCosts[userID] += costUSD
	ks.mu.Unlock()
}

// GetAWSDailyCost returns today's accumulated AWS spend for a user. Thread-safe.
func (ks *KeyStore) GetAWSDailyCost(userID int64) float64 {
	ks.mu.Lock()
	ks.checkAndResetAWSDaily()
	cost := ks.awsDailyCosts[userID]
	ks.mu.Unlock()
	return cost
}

// ── AWS Monthly cost tracking ─────────────────────────────────────────────────

// thisMonthStr returns the current month as "YYYY-MM" in local time.
func thisMonthStr() string {
	return time.Now().Format("2006-01")
}

// checkAndResetAWSMonthly resets awsMonthlyCosts if the month has rolled over.
// Must be called with ks.mu held (write lock).
func (ks *KeyStore) checkAndResetAWSMonthly() {
	month := thisMonthStr()
	if ks.awsMonthlyCostMonth != month {
		ks.awsMonthlyCosts = make(map[int64]float64)
		ks.awsMonthlyCostMonth = month
	}
}

// AddAWSMonthlyCost accumulates AWS spend for a user this month. Thread-safe.
func (ks *KeyStore) AddAWSMonthlyCost(userID int64, costUSD float64) {
	if costUSD <= 0 {
		return
	}
	ks.mu.Lock()
	ks.checkAndResetAWSMonthly()
	ks.awsMonthlyCosts[userID] += costUSD
	ks.mu.Unlock()
}

// GetAWSMonthlyCost returns this month's accumulated AWS spend for a user. Thread-safe.
func (ks *KeyStore) GetAWSMonthlyCost(userID int64) float64 {
	ks.mu.Lock()
	ks.checkAndResetAWSMonthly()
	cost := ks.awsMonthlyCosts[userID]
	ks.mu.Unlock()
	return cost
}

// InitAWSMonthlyCosts seeds the in-memory AWS monthly cost map from a pre-fetched snapshot.
func (ks *KeyStore) InitAWSMonthlyCosts(month string, costs map[int64]float64) {
	ks.mu.Lock()
	ks.awsMonthlyCostMonth = month
	ks.awsMonthlyCosts = make(map[int64]float64, len(costs))
	for uid, c := range costs {
		ks.awsMonthlyCosts[uid] = c
	}
	ks.mu.Unlock()
}
func (ks *KeyStore) InitAWSDailyCosts(date string, costs map[int64]float64) {
	ks.mu.Lock()
	ks.awsDailyCostDate = date
	ks.awsDailyCosts = make(map[int64]float64, len(costs))
	for uid, c := range costs {
		ks.awsDailyCosts[uid] = c
	}
	ks.mu.Unlock()
}

// ── Public Monthly cost tracking ─────────────────────────────────────────────

// checkAndResetPublicMonthly resets publicMonthlyCosts if the month has rolled over.
// Must be called with ks.mu held (write lock).
func (ks *KeyStore) checkAndResetPublicMonthly() {
	month := thisMonthStr()
	if ks.publicMonthlyCostMonth != month {
		ks.publicMonthlyCosts = make(map[PublicMonthlyCostKey]float64)
		ks.publicMonthlyRequests = make(map[PublicMonthlyCostKey]int)
		ks.publicMonthlyCostMonth = month
	}
}

// AddPublicMonthlyCost accumulates public provider spend for a user this month. Thread-safe.
func (ks *KeyStore) AddPublicMonthlyCost(userID int64, provider string, costUSD float64) {
	if costUSD <= 0 {
		return
	}
	ks.mu.Lock()
	ks.checkAndResetPublicMonthly()
	key := PublicMonthlyCostKey{UserID: userID, Provider: provider}
	ks.publicMonthlyCosts[key] += costUSD
	ks.mu.Unlock()
}

// GetPublicMonthlyCost returns this month's accumulated public provider spend for a user. Thread-safe.
func (ks *KeyStore) GetPublicMonthlyCost(userID int64, provider string) float64 {
	ks.mu.Lock()
	ks.checkAndResetPublicMonthly()
	key := PublicMonthlyCostKey{UserID: userID, Provider: provider}
	cost := ks.publicMonthlyCosts[key]
	ks.mu.Unlock()
	return cost
}

// InitPublicMonthlyCosts seeds the in-memory public monthly cost map from a pre-fetched snapshot.
func (ks *KeyStore) InitPublicMonthlyCosts(month string, costs map[PublicMonthlyCostKey]float64) {
	ks.mu.Lock()
	ks.publicMonthlyCostMonth = month
	ks.publicMonthlyCosts = make(map[PublicMonthlyCostKey]float64, len(costs))
	for key, c := range costs {
		ks.publicMonthlyCosts[key] = c
	}
	ks.mu.Unlock()
}

// InitPublicMonthlyRequests seeds the in-memory public monthly request counts.
// Call after InitPublicMonthlyCosts with the same month.
func (ks *KeyStore) InitPublicMonthlyRequests(month string, requests map[PublicMonthlyCostKey]int) {
	ks.mu.Lock()
	ks.checkAndResetPublicMonthly()
	if ks.publicMonthlyCostMonth == month {
		ks.publicMonthlyRequests = make(map[PublicMonthlyCostKey]int, len(requests))
		for key, n := range requests {
			ks.publicMonthlyRequests[key] = n
		}
	}
	ks.mu.Unlock()
}

// SnapshotPublicMonthlyCosts returns the current month and a copy of the public monthly
// cost map. The map is a copy, so callers may filter or serialize it without touching
// the live counters that gate enforcement. Thread-safe.
func (ks *KeyStore) SnapshotPublicMonthlyCosts() (string, map[PublicMonthlyCostKey]float64) {
	month, costs, _ := ks.SnapshotPublicMonthlyUsage()
	return month, costs
}

// SnapshotPublicMonthlyUsage returns the current month plus copies of the public
// monthly cost and request-count maps, taken under one lock. Thread-safe.
func (ks *KeyStore) SnapshotPublicMonthlyUsage() (string, map[PublicMonthlyCostKey]float64, map[PublicMonthlyCostKey]int) {
	ks.mu.Lock()
	defer ks.mu.Unlock()
	ks.checkAndResetPublicMonthly()
	costs := make(map[PublicMonthlyCostKey]float64, len(ks.publicMonthlyCosts))
	for key, c := range ks.publicMonthlyCosts {
		costs[key] = c
	}
	requests := make(map[PublicMonthlyCostKey]int, len(ks.publicMonthlyRequests))
	for key, n := range ks.publicMonthlyRequests {
		requests[key] = n
	}
	return ks.publicMonthlyCostMonth, costs, requests
}

// AddPublicMonthlyRequest increments the request count for a user+provider combo.
// Called once per logged public request (including failed, zero-cost ones) so the
// count matches COUNT(*) over usage_logs. Thread-safe.
func (ks *KeyStore) AddPublicMonthlyRequest(userID int64, provider string) {
	ks.mu.Lock()
	ks.checkAndResetPublicMonthly()
	key := PublicMonthlyCostKey{UserID: userID, Provider: provider}
	ks.publicMonthlyRequests[key]++
	ks.mu.Unlock()
}

// unambiguousChars excludes visually confusing characters: 0/O, 1/l/I.
const unambiguousChars = "abcdefghjkmnpqrstuvwxyzABCDEFGHJKMNPQRSTUVWXYZ23456789"

// GenerateKey creates a new API key string with "sk-" prefix using only
// unambiguous alphanumeric characters (no 0, O, 1, l, I).
func GenerateKey() (string, error) {
	const keyLen = 32
	b := make([]byte, keyLen)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate key: %w", err)
	}
	n := byte(len(unambiguousChars))
	for i := range b {
		b[i] = unambiguousChars[b[i]%n]
	}
	return "sk-" + string(b), nil
}

// ── Quota override cache ──────────────────────────────────────────────────────

// isQuotaExpired reports whether an override has passed its expiry date.
// The expiry date itself is still valid — an override expiring "2026-08-04"
// works through that day and lapses at midnight (consistent with the
// is_expired flag shown on the admin page, see db.computeIsExpired).
func isQuotaExpired(o *model.UserQuotaOverride, today string) bool {
	return o.IsTemporary && o.ExpiresAt != nil && *o.ExpiresAt < today
}

// LoadQuotaOverrides replaces the in-memory quota override map from a DB snapshot.
// Non-active (expired) overrides are excluded. Call at startup and at midnight.
func (ks *KeyStore) LoadQuotaOverrides(overrides []*model.UserQuotaOverride) {
	today := time.Now().Format("2006-01-02")
	m := make(map[int64]float64, len(overrides))
	for _, o := range overrides {
		if !isQuotaExpired(o, today) {
			m[o.UserID] = o.QuotaUSD
		}
	}
	ks.mu.Lock()
	ks.quotaOverrides = m
	ks.mu.Unlock()
}

// GetQuotaOverride returns (quota, true) when an active override exists for userID.
func (ks *KeyStore) GetQuotaOverride(userID int64) (float64, bool) {
	ks.mu.RLock()
	v, ok := ks.quotaOverrides[userID]
	ks.mu.RUnlock()
	return v, ok
}

// SetQuotaOverride updates the in-memory cache after an admin upsert.
func (ks *KeyStore) SetQuotaOverride(userID int64, quotaUSD float64) {
	ks.mu.Lock()
	ks.quotaOverrides[userID] = quotaUSD
	ks.mu.Unlock()
}

// DeleteQuotaOverride removes an override from the cache after an admin delete.
func (ks *KeyStore) DeleteQuotaOverride(userID int64) {
	ks.mu.Lock()
	delete(ks.quotaOverrides, userID)
	ks.mu.Unlock()
}
