package identity

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	defaultMFAIssuer          = "RAG Platform"
	defaultMFAChallengeTTLSec = 300
	minMFAChallengeTTLSec     = 60
	maxMFAChallengeTTLSec     = 600
	maxConsumedMFAChallenges  = 16384
	maxMFAChallengeFailures   = 5
	mfaChallengeTTLSlack      = 5 * time.Second
	mfaRedisJTIKeyPrefix      = "mfa:jti:"
	mfaRedisFailKeyPrefix     = "mfa:fail:"
	mfaRedisOpTimeout         = 2 * time.Second
)

// MFARedisClient is the minimal Redis/Valkey command surface required for
// cross-replica MFA challenge single-use consumption and per-challenge failure
// caps. Both *redis.Client and redis.UniversalClient satisfy this interface.
type MFARedisClient interface {
	Exists(ctx context.Context, keys ...string) *redis.IntCmd
	SetNX(ctx context.Context, key string, value any, expiration time.Duration) *redis.BoolCmd
	Set(ctx context.Context, key string, value any, expiration time.Duration) *redis.StatusCmd
	Del(ctx context.Context, keys ...string) *redis.IntCmd
	Incr(ctx context.Context, key string) *redis.IntCmd
	Expire(ctx context.Context, key string, expiration time.Duration) *redis.BoolCmd
}

// SecretCipher encrypts and decrypts TOTP shared secrets at rest.
// *secrets.Cipher satisfies this interface directly.
type SecretCipher interface {
	EncryptContext(ctx context.Context, plaintext []byte) (string, error)
	DecryptContext(ctx context.Context, encoded string) ([]byte, error)
}

type MFAStatusView struct {
	Enabled                bool       `json:"enabled"`
	EnrolledAt             *time.Time `json:"enrolledAt,omitempty"`
	RecoveryCodesRemaining int        `json:"recoveryCodesRemaining"`
	Required               bool       `json:"required"`
}

type MFASetupView struct {
	Secret      string `json:"secret"`
	OtpauthURI  string `json:"otpauthUri"`
	Issuer      string `json:"issuer"`
	AccountName string `json:"accountName"`
}

type MFAConfirmView struct {
	Enabled                bool       `json:"enabled"`
	EnrolledAt             *time.Time `json:"enrolledAt,omitempty"`
	RecoveryCodes          []string   `json:"recoveryCodes"`
	RecoveryCodesRemaining int        `json:"recoveryCodesRemaining"`
}

type MFARecoveryCodesView struct {
	RecoveryCodes          []string `json:"recoveryCodes"`
	RecoveryCodesRemaining int      `json:"recoveryCodesRemaining"`
}

type mfaFailureEntry struct {
	count     int
	expiresAt time.Time
}

type mfaChallengeStore struct {
	mu                      sync.Mutex
	redis                   MFARedisClient
	consumed                map[string]time.Time
	failures                map[string]mfaFailureEntry
	lastSweep               time.Time
	maxEntries              int
	recoveryPepper          string
	recoveryPreviousPeppers []string
}

func newMFAChallengeStore() *mfaChallengeStore {
	return &mfaChallengeStore{
		consumed:   make(map[string]time.Time, 64),
		failures:   make(map[string]mfaFailureEntry, 64),
		maxEntries: maxConsumedMFAChallenges,
	}
}

func (c *mfaChallengeStore) setRedis(client MFARedisClient) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.redis = client
	c.mu.Unlock()
}

func (c *mfaChallengeStore) redisClient() MFARedisClient {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	rc := c.redis
	c.mu.Unlock()
	return rc
}

func mfaChallengeRemainingTTL(expiresAt, now time.Time) time.Duration {
	rem := expiresAt.Sub(now)
	if rem < 0 {
		rem = 0
	}
	return rem + mfaChallengeTTLSlack
}

func (c *mfaChallengeStore) pruneExpiredLocked(now time.Time) {
	for k, exp := range c.consumed {
		if !exp.IsZero() && now.After(exp) {
			delete(c.consumed, k)
		}
	}
	for k, entry := range c.failures {
		if !entry.expiresAt.IsZero() && now.After(entry.expiresAt) {
			delete(c.failures, k)
		}
	}
	c.lastSweep = now
}

func (c *mfaChallengeStore) isAtCapacity(now time.Time) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.redis != nil || c.maxEntries <= 0 {
		return false
	}
	if len(c.consumed) < c.maxEntries && len(c.failures) < c.maxEntries {
		return false
	}
	c.pruneExpiredLocked(now)
	return len(c.consumed) >= c.maxEntries || len(c.failures) >= c.maxEntries
}

func (c *mfaChallengeStore) isConsumed(ctx context.Context, jti string, now time.Time) (bool, error) {
	if c == nil || jti == "" {
		return true, nil
	}
	if rc := c.redisClient(); rc != nil {
		opCtx, cancel := context.WithTimeout(ctx, mfaRedisOpTimeout)
		defer cancel()
		n, err := rc.Exists(opCtx, mfaRedisJTIKeyPrefix+jti).Result()
		if err != nil {
			return true, fmt.Errorf("check mfa challenge state: %w", err)
		}
		return n > 0, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	exp, ok := c.consumed[jti]
	if !ok {
		return false, nil
	}
	if !exp.IsZero() && now.After(exp) {
		delete(c.consumed, jti)
		delete(c.failures, jti)
		return false, nil
	}
	return true, nil
}

func (c *mfaChallengeStore) tryConsume(ctx context.Context, jti string, expiresAt, now time.Time) (bool, error) {
	if c == nil || jti == "" {
		return false, nil
	}
	if rc := c.redisClient(); rc != nil {
		opCtx, cancel := context.WithTimeout(ctx, mfaRedisOpTimeout)
		defer cancel()
		ttl := mfaChallengeRemainingTTL(expiresAt, now)
		ok, err := rc.SetNX(opCtx, mfaRedisJTIKeyPrefix+jti, "1", ttl).Result()
		if err != nil {
			return false, fmt.Errorf("consume mfa challenge: %w", err)
		}
		return ok, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastSweep.IsZero() || now.Sub(c.lastSweep) >= time.Minute || len(c.consumed) >= c.maxEntries {
		c.pruneExpiredLocked(now)
	}
	if exp, exists := c.consumed[jti]; exists && (exp.IsZero() || !now.After(exp)) {
		return false, nil
	}
	// Never evict unexpired jtis: fail closed if the in-memory table is full.
	if c.maxEntries > 0 && len(c.consumed) >= c.maxEntries {
		return false, nil
	}
	c.consumed[jti] = expiresAt
	delete(c.failures, jti)
	return true, nil
}

func (c *mfaChallengeStore) release(_ context.Context, jti string) {
	if c == nil || jti == "" {
		return
	}
	if rc := c.redisClient(); rc != nil {
		opCtx, cancel := context.WithTimeout(context.Background(), mfaRedisOpTimeout)
		defer cancel()
		_ = rc.Del(opCtx, mfaRedisJTIKeyPrefix+jti).Err()
		return
	}
	c.mu.Lock()
	delete(c.consumed, jti)
	c.mu.Unlock()
}

func (c *mfaChallengeStore) burn(ctx context.Context, jti string, expiresAt, now time.Time) error {
	if c == nil || jti == "" {
		return nil
	}
	if rc := c.redisClient(); rc != nil {
		opCtx, cancel := context.WithTimeout(ctx, mfaRedisOpTimeout)
		defer cancel()
		ttl := mfaChallengeRemainingTTL(expiresAt, now)
		if err := rc.Set(opCtx, mfaRedisJTIKeyPrefix+jti, "1", ttl).Err(); err != nil {
			return fmt.Errorf("burn mfa challenge: %w", err)
		}
		_ = rc.Del(opCtx, mfaRedisFailKeyPrefix+jti).Err()
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastSweep.IsZero() || now.Sub(c.lastSweep) >= time.Minute || len(c.consumed) >= c.maxEntries {
		c.pruneExpiredLocked(now)
	}
	delete(c.failures, jti)
	if _, exists := c.consumed[jti]; exists {
		c.consumed[jti] = expiresAt
		return nil
	}
	// Never evict unexpired jtis; if full, tryConsume already fails closed.
	if c.maxEntries > 0 && len(c.consumed) >= c.maxEntries {
		return nil
	}
	c.consumed[jti] = expiresAt
	return nil
}

func (c *mfaChallengeStore) recordFailure(ctx context.Context, jti string, expiresAt, now time.Time) (bool, error) {
	if c == nil || jti == "" {
		return true, nil
	}
	if rc := c.redisClient(); rc != nil {
		opCtx, cancel := context.WithTimeout(ctx, mfaRedisOpTimeout)
		defer cancel()
		ttl := mfaChallengeRemainingTTL(expiresAt, now)
		failKey := mfaRedisFailKeyPrefix + jti
		count, err := rc.Incr(opCtx, failKey).Result()
		if err != nil {
			return true, fmt.Errorf("increment mfa challenge failures: %w", err)
		}
		if count >= maxMFAChallengeFailures {
			if err := rc.Set(opCtx, mfaRedisJTIKeyPrefix+jti, "1", ttl).Err(); err != nil {
				return true, fmt.Errorf("burn exhausted mfa challenge: %w", err)
			}
			_ = rc.Del(opCtx, failKey).Err()
			return true, nil
		}
		_ = rc.Expire(opCtx, failKey, ttl).Err()
		return false, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastSweep.IsZero() || now.Sub(c.lastSweep) >= time.Minute || len(c.failures) >= c.maxEntries || len(c.consumed) >= c.maxEntries {
		c.pruneExpiredLocked(now)
	}
	if exp, exists := c.consumed[jti]; exists && (exp.IsZero() || !now.After(exp)) {
		return true, nil
	}
	entry, exists := c.failures[jti]
	if !exists {
		if c.maxEntries > 0 && len(c.failures) >= c.maxEntries {
			// Fail closed at capacity without evicting unexpired entries.
			if len(c.consumed) < c.maxEntries {
				c.consumed[jti] = expiresAt
			}
			return true, nil
		}
		entry = mfaFailureEntry{expiresAt: expiresAt}
	}
	entry.count++
	if entry.count >= maxMFAChallengeFailures {
		delete(c.failures, jti)
		if c.maxEntries <= 0 || len(c.consumed) < c.maxEntries {
			c.consumed[jti] = expiresAt
		}
		return true, nil
	}
	c.failures[jti] = entry
	return false, nil
}

// SetRedisClient configures the Redis/Valkey backend used for cross-replica
// MFA challenge single-use enforcement and per-challenge failure caps.
func (s *Service) SetRedisClient(client MFARedisClient) {
	if s == nil {
		return
	}
	if client != nil {
		v := reflect.ValueOf(client)
		if v.Kind() == reflect.Ptr && v.IsNil() {
			client = nil
		}
	}
	if s.mfaChallenges == nil {
		s.mfaChallenges = newMFAChallengeStore()
	}
	s.mfaChallenges.setRedis(client)
}

// SetSecretCipher configures the encryption cipher used to protect TOTP secrets
// at rest (typically the deployment's KMS-aware *secrets.Cipher).
func (s *Service) SetSecretCipher(c SecretCipher) {
	if s == nil {
		return
	}
	s.secretCipher = c
}

// SetMFARecoveryPeppers configures dedicated MFA recovery code peppers
// decoupled from API_KEY_PEPPER. Passing an empty active pepper preserves
// backwards-compatible fallback to API_KEY_PEPPER (and then the active JWT
// signing key). Previous peppers are accepted for verification during rotation.
func (s *Service) SetMFARecoveryPeppers(active string, previous []string) {
	if s == nil {
		return
	}
	if s.mfaChallenges == nil {
		s.mfaChallenges = newMFAChallengeStore()
	}
	cleanedPrev := make([]string, 0, len(previous))
	for _, raw := range previous {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			cleanedPrev = append(cleanedPrev, trimmed)
		}
	}
	s.mfaChallenges.mu.Lock()
	s.mfaChallenges.recoveryPepper = strings.TrimSpace(active)
	s.mfaChallenges.recoveryPreviousPeppers = cleanedPrev
	s.mfaChallenges.mu.Unlock()
}

// DecryptMFAFallbackSecret decrypts legacy pre-KMS fallback MFA secret
// envelopes ("mfa-fallback-v1:" / "mfa-fallback-v2:") using the service's
// signing-key-derived fallback cipher. Intended for wiring into
// compliance.Service.SetMFAFallbackDecryptor during KMS credential rotation.
func (s *Service) DecryptMFAFallbackSecret(ctx context.Context, ciphertext string) ([]byte, error) {
	if s == nil || s.fallbackCipher == nil {
		return nil, fmt.Errorf("fallback mfa cipher is not configured")
	}
	if !isFallbackMFACiphertext(ciphertext) {
		return nil, fmt.Errorf("unsupported fallback mfa ciphertext prefix")
	}
	return s.fallbackCipher.DecryptContext(ctx, ciphertext)
}

func (s *Service) activeSecretCipher() (SecretCipher, error) {
	if s == nil {
		return nil, fmt.Errorf("identity service is nil")
	}
	if s.secretCipher != nil {
		return s.secretCipher, nil
	}
	if s.fallbackCipher != nil {
		return s.fallbackCipher, nil
	}
	return nil, fmt.Errorf("mfa secret cipher is not configured")
}

// decryptMFASecret routes fallback ciphertexts ("mfa-fallback-v*:") to
// s.fallbackCipher even when s.secretCipher is configured, ensuring seamless
// decryption across transitions to KMS-backed encryption and key rotations.
func (s *Service) decryptMFASecret(ctx context.Context, encoded string) ([]byte, error) {
	if s == nil {
		return nil, fmt.Errorf("identity service is nil")
	}
	if isFallbackMFACiphertext(encoded) {
		if s.fallbackCipher == nil {
			return nil, fmt.Errorf("fallback mfa cipher is not configured")
		}
		return s.fallbackCipher.DecryptContext(ctx, encoded)
	}
	cipherImpl, err := s.activeSecretCipher()
	if err != nil {
		return nil, err
	}
	return cipherImpl.DecryptContext(ctx, encoded)
}

func lockUserRowForUpdate(tx *gorm.DB) *gorm.DB {
	if tx != nil && tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
		return tx.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	return tx
}

func recoveryCodeCASCondition(tx *gorm.DB) string {
	if tx != nil && tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
		return "mfa_recovery_code_hashes = CAST(? AS jsonb)"
	}
	return "mfa_recovery_code_hashes = ?"
}

func challengeInvalidatedByUserState(claims mfaChallengeClaims, authSource string, passwordUpdatedAt, mfaEnrolledAt *time.Time) bool {
	if authSource == models.AuthSourceLocal && passwordUpdatedAt != nil && claims.IssuedAt.Before(*passwordUpdatedAt) {
		return true
	}
	if mfaEnrolledAt != nil && claims.IssuedAt.Before(*mfaEnrolledAt) {
		return true
	}
	return false
}

func (s *Service) mfaIssuer() string {
	if s != nil {
		if issuer := strings.TrimSpace(s.cfg.MFA.Issuer); issuer != "" {
			return issuer
		}
	}
	return defaultMFAIssuer
}

func (s *Service) mfaChallengeTTL() time.Duration {
	sec := defaultMFAChallengeTTLSec
	if s != nil && s.cfg.MFA.ChallengeTTLSeconds > 0 {
		sec = s.cfg.MFA.ChallengeTTLSeconds
	}
	if sec < minMFAChallengeTTLSec {
		sec = minMFAChallengeTTLSec
	}
	if sec > maxMFAChallengeTTLSec {
		sec = maxMFAChallengeTTLSec
	}
	return time.Duration(sec) * time.Second
}

func (s *Service) mfaRequiredForUser(authSource string) bool {
	if s == nil {
		return false
	}
	if authSource == "" {
		authSource = models.AuthSourceExternal
	}
	return authSource == models.AuthSourceLocal && s.cfg.LocalAdmin.MFARequired
}

func (s *Service) mfaSetupRequired(authSource string, mfaEnabled bool) bool {
	return s.mfaRequiredForUser(authSource) && !mfaEnabled
}

func (s *Service) recoveryCodePepper() []byte {
	if s != nil && s.mfaChallenges != nil {
		s.mfaChallenges.mu.Lock()
		explicit := s.mfaChallenges.recoveryPepper
		s.mfaChallenges.mu.Unlock()
		if explicit != "" {
			return []byte(explicit)
		}
	}
	if s != nil && strings.TrimSpace(s.cfg.APIKeyPepper) != "" {
		return []byte(s.cfg.APIKeyPepper)
	}
	if s != nil && s.signer != nil {
		if active := s.signer.activeSecret(); len(active) > 0 {
			return active
		}
	}
	return []byte("rag-platform-mfa-recovery-pepper")
}

func (s *Service) recoveryCodeVerificationPeppers() [][]byte {
	active := s.recoveryCodePepper()
	var previous []string
	if s != nil && s.mfaChallenges != nil {
		s.mfaChallenges.mu.Lock()
		if len(s.mfaChallenges.recoveryPreviousPeppers) > 0 {
			previous = append([]string(nil), s.mfaChallenges.recoveryPreviousPeppers...)
		}
		s.mfaChallenges.mu.Unlock()
	}
	out := make([][]byte, 0, 1+len(previous))
	seen := make(map[string]struct{}, 1+len(previous))
	if len(active) > 0 {
		out = append(out, active)
		seen[string(active)] = struct{}{}
	}
	for _, prev := range previous {
		if prev == "" {
			continue
		}
		if _, dup := seen[prev]; dup {
			continue
		}
		seen[prev] = struct{}{}
		out = append(out, []byte(prev))
	}
	return out
}

func consumeRecoveryCodeWithPeppers(entries []recoveryCodeEntry, candidate string, peppers [][]byte) ([]recoveryCodeEntry, bool) {
	var matchedRemaining []recoveryCodeEntry
	matched := false
	for _, pepper := range peppers {
		if len(pepper) == 0 {
			continue
		}
		remaining, ok := consumeRecoveryCode(entries, candidate, pepper)
		if ok && !matched {
			matchedRemaining = remaining
			matched = true
		}
	}
	if !matched {
		return entries, false
	}
	return matchedRemaining, true
}

func (s *Service) scimUserDeactivatedTx(tx *gorm.DB, tenantID, userID string) (bool, error) {
	if tx == nil || tenantID == "" || userID == "" {
		return false, nil
	}
	if tx.Dialector.Name() != "postgres" && !s.hasSCIMUsersTable.Load() && !tx.Migrator().HasTable(&models.SCIMUser{}) {
		return false, nil
	}
	var row models.SCIMUser
	err := tx.Where("tenant_id = ? AND user_id = ?", tenantID, userID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check scim user active state: %w", err)
	}
	return !row.Active, nil
}

func (s *Service) recordMFAAudit(tx *gorm.DB, tenantID, actorID, action string, allowed bool, reason, requestID, ipAddress, userAgent string) error {
	if tx == nil || strings.TrimSpace(tenantID) == "" {
		return nil
	}
	if tx.Dialector.Name() != "postgres" && !tx.Migrator().HasTable(&models.AuditLog{}) {
		return nil
	}
	return tx.Create(&models.AuditLog{
		TenantID:     tenantID,
		ActorID:      actorID,
		Action:       action,
		ResourceType: "user",
		ResourceID:   actorID,
		Allowed:      allowed,
		Reason:       reason,
		RequestID:    truncate(requestID, 128),
		IPAddress:    truncate(ipAddress, 128),
		UserAgent:    truncate(userAgent, 512),
	}).Error
}

// ChallengeSubject verifies a signed MFA challenge token and returns its
// subject ID for per-subject rate limiting before database lookup. Returns an
// empty string if the token is missing, malformed, or invalid.
func (s *Service) ChallengeSubject(rawChallenge string) string {
	if s == nil || s.signer == nil {
		return ""
	}
	claims, err := s.signer.verifyMFAChallenge(strings.TrimSpace(rawChallenge))
	if err != nil {
		return ""
	}
	return claims.Subject
}

// IsMFAChallengeTerminal reports whether an MFA challenge token is invalid,
// expired, already consumed, or burned after reaching the failure cap.
func (s *Service) IsMFAChallengeTerminal(ctx context.Context, rawChallenge string) bool {
	if s == nil || s.signer == nil {
		return true
	}
	claims, err := s.signer.verifyMFAChallenge(strings.TrimSpace(rawChallenge))
	if err != nil {
		return true
	}
	consumed, err := s.mfaChallenges.isConsumed(ctx, claims.TokenID, s.currentTime().UTC())
	return err == nil && consumed
}

func (s *Service) beginMFAChallenge(ctx context.Context, user models.User, membership models.Membership, userAgent, ipAddress, auditAction, auditReason string) (SessionResult, error) {
	now := s.currentTime().UTC()
	if s.mfaChallenges.isAtCapacity(now) {
		return SessionResult{}, fmt.Errorf("%w: mfa challenge store at capacity", apperror.ErrRateLimited)
	}
	expiresAt := now.Add(s.mfaChallengeTTL())
	tokenID, err := newIdentityID("mfa")
	if err != nil {
		return SessionResult{}, err
	}
	authSource := user.AuthSource
	if authSource == "" {
		authSource = models.AuthSourceExternal
	}
	challengeToken, err := s.signer.issueMFAChallenge(mfaChallengeClaims{
		Subject:     user.ID,
		TenantID:    membership.TenantID,
		TokenID:     tokenID,
		AuthSource:  authSource,
		AuditAction: auditAction,
		AuditReason: auditReason,
		ExpiresAt:   expiresAt,
		IssuedAt:    now,
	})
	if err != nil {
		return SessionResult{}, err
	}
	if err := s.recordMFAAudit(s.db.WithContext(ctx), membership.TenantID, user.ID, "mfa_challenge_issued", true, "auth_source="+authSource, "", ipAddress, userAgent); err != nil {
		return SessionResult{}, fmt.Errorf("record mfa challenge audit: %w", err)
	}
	return SessionResult{
		Token:     "",
		ExpiresAt: expiresAt,
		User:      user,
		Principal: authz.Principal{
			SubjectID:          user.ID,
			TenantID:           membership.TenantID,
			AuthSource:         authSource,
			MustChangePassword: authSource == models.AuthSourceLocal && user.MustChangePassword,
			MFAEnabled:         true,
			MFASetupRequired:   false,
		},
		MFARequired:           true,
		MFAChallengeToken:     challengeToken,
		MFAChallengeExpiresAt: &expiresAt,
	}, nil
}

// GetMFAStatus returns the authenticated user's MFA enrollment status.
func (s *Service) GetMFAStatus(ctx context.Context, principal authz.Principal) (MFAStatusView, error) {
	if principal.CredentialType == "api_key" {
		return MFAStatusView{}, apperror.ErrForbidden
	}
	if s.db == nil {
		return MFAStatusView{}, apperror.ErrUnauthenticated
	}
	var user models.User
	if err := s.db.WithContext(ctx).
		Select("id, auth_source, mfa_enabled, mfa_enrolled_at, mfa_recovery_code_hashes").
		First(&user, "id = ?", principal.SubjectID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if principal.CredentialType == "dev" {
				return MFAStatusView{Enabled: false, Required: false}, nil
			}
			return MFAStatusView{}, apperror.ErrUnauthenticated
		}
		return MFAStatusView{}, fmt.Errorf("load user mfa status: %w", err)
	}
	entries, err := parseRecoveryCodeEntries(user.MFARecoveryCodeHashes)
	if err != nil {
		return MFAStatusView{}, err
	}
	return MFAStatusView{
		Enabled:                user.MFAEnabled,
		EnrolledAt:             user.MFAEnrolledAt,
		RecoveryCodesRemaining: len(entries),
		Required:               s.mfaRequiredForUser(user.AuthSource),
	}, nil
}

// BeginMFASetup generates a fresh RFC 6238 TOTP secret, encrypts it into
// users.mfa_totp_pending_cipher, and returns the enrollment secret and
// otpauth:// URI.
func (s *Service) BeginMFASetup(ctx context.Context, principal authz.Principal) (MFASetupView, error) {
	if principal.CredentialType != "session" {
		return MFASetupView{}, apperror.ErrForbidden
	}
	cipherImpl, err := s.activeSecretCipher()
	if err != nil {
		return MFASetupView{}, err
	}
	var user models.User
	if err := s.db.WithContext(ctx).
		Select("id, email, auth_source, mfa_enabled").
		First(&user, "id = ?", principal.SubjectID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return MFASetupView{}, apperror.ErrUnauthenticated
		}
		return MFASetupView{}, fmt.Errorf("load user for mfa setup: %w", err)
	}
	if user.MFAEnabled {
		return MFASetupView{}, fmt.Errorf("%w: MFA is already enabled; disable it before re-enrolling", apperror.ErrConflict)
	}

	secretBytes, secretB32, err := generateTOTPSecret()
	if err != nil {
		return MFASetupView{}, err
	}
	defer clear(secretBytes)

	pendingCipher, err := cipherImpl.EncryptContext(ctx, secretBytes)
	if err != nil {
		return MFASetupView{}, fmt.Errorf("encrypt pending mfa secret: %w", err)
	}

	now := s.currentTime().UTC()
	res := s.db.WithContext(ctx).Model(&models.User{}).
		Where("id = ? AND mfa_enabled = ?", user.ID, false).
		Updates(map[string]any{
			"mfa_totp_pending_cipher": pendingCipher,
			"updated_at":              now,
		})
	if res.Error != nil {
		return MFASetupView{}, fmt.Errorf("store pending mfa secret: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return MFASetupView{}, fmt.Errorf("%w: MFA is already enabled", apperror.ErrConflict)
	}
	_ = s.recordMFAAudit(s.db.WithContext(ctx), principal.TenantID, user.ID, "mfa_setup_started", true, "totp", principal.RequestID, principal.IPAddress, principal.UserAgent)

	issuer := s.mfaIssuer()
	accountName := firstNonEmpty(user.Email, user.ID)
	return MFASetupView{
		Secret:      secretB32,
		OtpauthURI:  buildOTPAuthURI(issuer, accountName, secretB32),
		Issuer:      issuer,
		AccountName: accountName,
	}, nil
}

// ConfirmMFASetup verifies the caller's first TOTP code against the pending
// secret, promotes it to active MFA, stores hashed recovery codes, and returns
// the plaintext recovery codes once.
func (s *Service) ConfirmMFASetup(ctx context.Context, principal authz.Principal, rawCode string) (MFAConfirmView, error) {
	if principal.CredentialType != "session" {
		return MFAConfirmView{}, apperror.ErrForbidden
	}
	code := strings.TrimSpace(rawCode)
	if code == "" {
		return MFAConfirmView{}, apperror.Invalidf("code is required")
	}
	cipherImpl, err := s.activeSecretCipher()
	if err != nil {
		return MFAConfirmView{}, err
	}
	var user models.User
	if err := s.db.WithContext(ctx).
		Select("id, auth_source, mfa_enabled, mfa_totp_pending_cipher").
		First(&user, "id = ?", principal.SubjectID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return MFAConfirmView{}, apperror.ErrUnauthenticated
		}
		return MFAConfirmView{}, fmt.Errorf("load user for mfa confirm: %w", err)
	}
	if user.MFAEnabled {
		return MFAConfirmView{}, fmt.Errorf("%w: MFA is already enabled", apperror.ErrConflict)
	}
	if strings.TrimSpace(user.MFATOTPPendingCipher) == "" {
		return MFAConfirmView{}, apperror.Invalidf("no pending MFA setup found; initiate setup first")
	}

	secretBytes, err := s.decryptMFASecret(ctx, user.MFATOTPPendingCipher)
	if err != nil {
		return MFAConfirmView{}, fmt.Errorf("decrypt pending mfa secret: %w", err)
	}
	defer clear(secretBytes)

	now := s.currentTime().UTC()
	matchedStep, ok := verifyTOTP(secretBytes, code, now, 0)
	if !ok {
		_ = s.recordMFAAudit(s.db.WithContext(ctx), principal.TenantID, user.ID, "mfa_enrolled", false, "invalid_totp_code", principal.RequestID, principal.IPAddress, principal.UserAgent)
		return MFAConfirmView{}, apperror.ErrUnauthenticated
	}

	// Re-encrypt under the currently active cipher/key outside the DB transaction
	// so promoted secrets never carry an older key or fallback envelope.
	activeSecretCipher, err := cipherImpl.EncryptContext(ctx, secretBytes)
	if err != nil {
		return MFAConfirmView{}, fmt.Errorf("re-encrypt active mfa secret: %w", err)
	}

	plainCodes, entries, err := generateRecoveryCodes(s.recoveryCodePepper())
	if err != nil {
		return MFAConfirmView{}, err
	}
	hashesJSON, err := marshalRecoveryCodeEntries(entries)
	if err != nil {
		return MFAConfirmView{}, err
	}

	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var live models.User
		if err := lockUserRowForUpdate(tx).
			Select("id, mfa_enabled, mfa_totp_pending_cipher").
			First(&live, "id = ?", user.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrUnauthenticated
			}
			return fmt.Errorf("reload user for mfa confirm: %w", err)
		}
		if live.MFAEnabled || live.MFATOTPPendingCipher != user.MFATOTPPendingCipher {
			return fmt.Errorf("%w: pending MFA setup changed or already confirmed", apperror.ErrConflict)
		}
		res := tx.Model(&models.User{}).
			Where("id = ? AND mfa_enabled = ? AND mfa_totp_pending_cipher = ?", user.ID, false, user.MFATOTPPendingCipher).
			Updates(map[string]any{
				"mfa_enabled":              true,
				"mfa_totp_secret_cipher":   activeSecretCipher,
				"mfa_totp_pending_cipher":  "",
				"mfa_recovery_code_hashes": hashesJSON,
				"mfa_enrolled_at":          &now,
				"mfa_last_totp_step":       matchedStep,
				"updated_at":               now,
			})
		if res.Error != nil {
			return fmt.Errorf("confirm mfa setup: %w", res.Error)
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("%w: pending MFA setup changed or already confirmed", apperror.ErrConflict)
		}
		if tx.Dialector.Name() == "postgres" || tx.Migrator().HasTable(&models.AuthSession{}) {
			if err := tenantdb.Unscoped(tx, "mfa_confirm_revoke_other_sessions").
				Model(&models.AuthSession{}).
				Where("user_id = ? AND id <> ? AND revoked_at IS NULL", user.ID, principal.CredentialID).
				Updates(map[string]any{"revoked_at": &now, "updated_at": now}).Error; err != nil {
				return fmt.Errorf("revoke pre-mfa sessions: %w", err)
			}
		}
		if err := s.recordMFAAudit(tx, principal.TenantID, user.ID, "mfa_enrolled", true, "totp", principal.RequestID, principal.IPAddress, principal.UserAgent); err != nil {
			return fmt.Errorf("record mfa enrolled audit: %w", err)
		}
		return nil
	})
	if err != nil {
		return MFAConfirmView{}, err
	}

	return MFAConfirmView{
		Enabled:                true,
		EnrolledAt:             &now,
		RecoveryCodes:          plainCodes,
		RecoveryCodesRemaining: len(plainCodes),
	}, nil
}

// DisableMFA disables TOTP MFA for the authenticated user after verifying a
// live TOTP code (or valid recovery code) and, for local accounts, their
// current password.
func (s *Service) DisableMFA(ctx context.Context, principal authz.Principal, rawCode, currentPassword string) (MFAStatusView, error) {
	if principal.CredentialType != "session" {
		return MFAStatusView{}, apperror.ErrForbidden
	}
	code := strings.TrimSpace(rawCode)
	if code == "" {
		return MFAStatusView{}, apperror.Invalidf("code is required")
	}
	var user models.User
	if err := s.db.WithContext(ctx).
		Select("id, auth_source, password_hash, mfa_enabled, mfa_totp_secret_cipher, mfa_recovery_code_hashes, mfa_last_totp_step").
		First(&user, "id = ?", principal.SubjectID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return MFAStatusView{}, apperror.ErrUnauthenticated
		}
		return MFAStatusView{}, fmt.Errorf("load user for mfa disable: %w", err)
	}
	if !user.MFAEnabled || strings.TrimSpace(user.MFATOTPSecretCipher) == "" {
		return MFAStatusView{}, apperror.Invalidf("MFA is not enabled")
	}
	if user.AuthSource == models.AuthSourceLocal {
		if strings.TrimSpace(currentPassword) == "" {
			return MFAStatusView{}, apperror.Invalidf("currentPassword is required for local accounts")
		}
		if user.PasswordHash == "" {
			return MFAStatusView{}, apperror.ErrUnauthenticated
		}
		verified, verifyErr := verifyPasswordHashContext(ctx, user.PasswordHash, currentPassword)
		if verifyErr != nil {
			return MFAStatusView{}, verifyErr
		}
		if !verified {
			_ = s.recordMFAAudit(s.db.WithContext(ctx), principal.TenantID, user.ID, "mfa_disabled", false, "invalid_current_password", principal.RequestID, principal.IPAddress, principal.UserAgent)
			return MFAStatusView{}, apperror.ErrUnauthenticated
		}
	}

	secretBytes, err := s.decryptMFASecret(ctx, user.MFATOTPSecretCipher)
	if err != nil {
		return MFAStatusView{}, fmt.Errorf("decrypt mfa secret: %w", err)
	}
	defer clear(secretBytes)

	now := s.currentTime().UTC()
	var verifyFailed bool
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var live models.User
		if err := lockUserRowForUpdate(tx).
			Select("id, mfa_enabled, mfa_totp_secret_cipher, mfa_last_totp_step, mfa_recovery_code_hashes").
			First(&live, "id = ?", user.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrUnauthenticated
			}
			return fmt.Errorf("reload user for mfa disable: %w", err)
		}
		if !live.MFAEnabled {
			return apperror.Invalidf("MFA is not enabled")
		}
		if live.MFATOTPSecretCipher != user.MFATOTPSecretCipher {
			return fmt.Errorf("%w: MFA secret changed concurrently; please retry", apperror.ErrConflict)
		}
		factor := ""
		var matchedStep int64
		if step, ok := verifyTOTP(secretBytes, code, now, live.MFALastTOTPStep); ok {
			factor = "totp"
			matchedStep = step
		} else {
			entries, parseErr := parseRecoveryCodeEntries(live.MFARecoveryCodeHashes)
			if parseErr != nil {
				return parseErr
			}
			if _, ok := consumeRecoveryCodeWithPeppers(entries, code, s.recoveryCodeVerificationPeppers()); ok {
				factor = "recovery_code"
			}
		}
		if factor == "" {
			verifyFailed = true
			return apperror.ErrUnauthenticated
		}

		updateQuery := tx.Model(&models.User{}).
			Where("id = ? AND mfa_enabled = ? AND mfa_totp_secret_cipher = ?", user.ID, true, user.MFATOTPSecretCipher)
		if factor == "totp" {
			updateQuery = updateQuery.Where("mfa_last_totp_step < ?", matchedStep)
		} else {
			updateQuery = updateQuery.Where(recoveryCodeCASCondition(tx), live.MFARecoveryCodeHashes)
		}
		res := updateQuery.Updates(map[string]any{
			"mfa_enabled":              false,
			"mfa_totp_secret_cipher":   "",
			"mfa_totp_pending_cipher":  "",
			"mfa_recovery_code_hashes": "[]",
			"mfa_enrolled_at":          nil,
			"mfa_last_totp_step":       int64(0),
			"updated_at":               now,
		})
		if res.Error != nil {
			return fmt.Errorf("disable mfa: %w", res.Error)
		}
		if res.RowsAffected == 0 {
			verifyFailed = true
			return apperror.ErrUnauthenticated
		}
		if err := s.recordMFAAudit(tx, principal.TenantID, user.ID, "mfa_disabled", true, factor, principal.RequestID, principal.IPAddress, principal.UserAgent); err != nil {
			return fmt.Errorf("record mfa disable audit: %w", err)
		}
		return nil
	})
	if err != nil {
		if verifyFailed {
			_ = s.recordMFAAudit(s.db.WithContext(ctx), principal.TenantID, user.ID, "mfa_disabled", false, "invalid_code", principal.RequestID, principal.IPAddress, principal.UserAgent)
		}
		return MFAStatusView{}, err
	}

	return MFAStatusView{
		Enabled:                false,
		EnrolledAt:             nil,
		RecoveryCodesRemaining: 0,
		Required:               s.mfaRequiredForUser(user.AuthSource),
	}, nil
}

// RegenerateMFARecoveryCodes replaces all remaining recovery codes after
// verifying a fresh, non-replayed TOTP code.
func (s *Service) RegenerateMFARecoveryCodes(ctx context.Context, principal authz.Principal, rawCode string) (MFARecoveryCodesView, error) {
	if principal.CredentialType != "session" {
		return MFARecoveryCodesView{}, apperror.ErrForbidden
	}
	code := strings.TrimSpace(rawCode)
	if code == "" {
		return MFARecoveryCodesView{}, apperror.Invalidf("code is required")
	}
	var user models.User
	if err := s.db.WithContext(ctx).
		Select("id, mfa_enabled, mfa_totp_secret_cipher, mfa_last_totp_step").
		First(&user, "id = ?", principal.SubjectID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return MFARecoveryCodesView{}, apperror.ErrUnauthenticated
		}
		return MFARecoveryCodesView{}, fmt.Errorf("load user for recovery code regeneration: %w", err)
	}
	if !user.MFAEnabled || strings.TrimSpace(user.MFATOTPSecretCipher) == "" {
		return MFARecoveryCodesView{}, apperror.Invalidf("MFA is not enabled")
	}

	secretBytes, err := s.decryptMFASecret(ctx, user.MFATOTPSecretCipher)
	if err != nil {
		return MFARecoveryCodesView{}, fmt.Errorf("decrypt mfa secret: %w", err)
	}
	defer clear(secretBytes)

	plainCodes, entries, err := generateRecoveryCodes(s.recoveryCodePepper())
	if err != nil {
		return MFARecoveryCodesView{}, err
	}
	hashesJSON, err := marshalRecoveryCodeEntries(entries)
	if err != nil {
		return MFARecoveryCodesView{}, err
	}

	now := s.currentTime().UTC()
	var verifyFailed bool
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var live models.User
		if err := lockUserRowForUpdate(tx).
			Select("id, mfa_enabled, mfa_totp_secret_cipher, mfa_last_totp_step").
			First(&live, "id = ?", user.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrUnauthenticated
			}
			return fmt.Errorf("reload user for recovery code regeneration: %w", err)
		}
		if !live.MFAEnabled {
			return apperror.Invalidf("MFA is not enabled")
		}
		if live.MFATOTPSecretCipher != user.MFATOTPSecretCipher {
			return fmt.Errorf("%w: MFA secret changed concurrently; please retry", apperror.ErrConflict)
		}
		matchedStep, ok := verifyTOTP(secretBytes, code, now, live.MFALastTOTPStep)
		if !ok {
			verifyFailed = true
			return apperror.ErrUnauthenticated
		}
		res := tx.Model(&models.User{}).
			Where("id = ? AND mfa_enabled = ? AND mfa_totp_secret_cipher = ? AND mfa_last_totp_step < ?", user.ID, true, user.MFATOTPSecretCipher, matchedStep).
			Updates(map[string]any{
				"mfa_recovery_code_hashes": hashesJSON,
				"mfa_last_totp_step":       matchedStep,
				"updated_at":               now,
			})
		if res.Error != nil {
			return fmt.Errorf("save regenerated recovery codes: %w", res.Error)
		}
		if res.RowsAffected == 0 {
			verifyFailed = true
			return apperror.ErrUnauthenticated
		}
		if err := s.recordMFAAudit(tx, principal.TenantID, user.ID, "mfa_recovery_codes_regenerated", true, "totp", principal.RequestID, principal.IPAddress, principal.UserAgent); err != nil {
			return fmt.Errorf("record mfa regeneration audit: %w", err)
		}
		return nil
	})
	if err != nil {
		if verifyFailed {
			_ = s.recordMFAAudit(s.db.WithContext(ctx), principal.TenantID, user.ID, "mfa_recovery_codes_regenerated", false, "invalid_totp_code", principal.RequestID, principal.IPAddress, principal.UserAgent)
		}
		return MFARecoveryCodesView{}, err
	}

	return MFARecoveryCodesView{
		RecoveryCodes:          plainCodes,
		RecoveryCodesRemaining: len(plainCodes),
	}, nil
}

// VerifyMFAChallenge completes the second factor for a login MFA challenge
// token using either a live RFC 6238 TOTP code or a single-use recovery code,
// atomically consuming the challenge token and creating the AuthSession.
func (s *Service) VerifyMFAChallenge(ctx context.Context, rawChallenge, rawCode, userAgent, ipAddress string) (SessionResult, error) {
	claims, err := s.signer.verifyMFAChallenge(strings.TrimSpace(rawChallenge))
	if err != nil {
		return SessionResult{}, apperror.ErrUnauthenticated
	}
	now := s.currentTime().UTC()
	consumed, consumeCheckErr := s.mfaChallenges.isConsumed(ctx, claims.TokenID, now)
	if consumeCheckErr != nil {
		return SessionResult{}, consumeCheckErr
	}
	if consumed {
		return SessionResult{}, apperror.ErrUnauthenticated
	}
	code := strings.TrimSpace(rawCode)
	if code == "" {
		return SessionResult{}, apperror.Invalidf("code is required")
	}

	var user models.User
	if err := s.db.WithContext(ctx).First(&user, "id = ?", claims.Subject).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return SessionResult{}, apperror.ErrUnauthenticated
		}
		return SessionResult{}, fmt.Errorf("load user for mfa verify: %w", err)
	}
	authSource := user.AuthSource
	if authSource == "" {
		authSource = models.AuthSourceExternal
	}
	if authSource == models.AuthSourceLocal && !s.LocalAdminEnabled() {
		return SessionResult{}, apperror.ErrUnauthenticated
	}
	if !user.MFAEnabled || strings.TrimSpace(user.MFATOTPSecretCipher) == "" {
		_ = s.mfaChallenges.burn(ctx, claims.TokenID, claims.ExpiresAt, now)
		return SessionResult{}, apperror.ErrUnauthenticated
	}
	if challengeInvalidatedByUserState(claims, authSource, user.PasswordUpdatedAt, user.MFAEnrolledAt) {
		_ = s.mfaChallenges.burn(ctx, claims.TokenID, claims.ExpiresAt, now)
		return SessionResult{}, apperror.ErrUnauthenticated
	}

	var membership models.Membership
	if err := s.db.WithContext(ctx).First(&membership, "tenant_id = ? AND user_id = ?", claims.TenantID, user.ID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return SessionResult{}, apperror.ErrForbidden
		}
		return SessionResult{}, fmt.Errorf("load membership for mfa verify: %w", err)
	}
	if authSource == models.AuthSourceLocal && membership.Role != "owner" && membership.Role != "admin" {
		return SessionResult{}, apperror.ErrForbidden
	}
	deactivated, err := s.scimUserDeactivated(ctx, membership.TenantID, user.ID)
	if err != nil {
		return SessionResult{}, err
	}
	if deactivated {
		return SessionResult{}, apperror.ErrForbidden
	}

	secretBytes, err := s.decryptMFASecret(ctx, user.MFATOTPSecretCipher)
	if err != nil {
		return SessionResult{}, fmt.Errorf("decrypt mfa secret for verify: %w", err)
	}
	defer clear(secretBytes)

	expiresAt := now.Add(s.signer.ttl)
	sessionID, err := newIdentityID("ses")
	if err != nil {
		return SessionResult{}, err
	}
	tokenID, err := newIdentityID("tok")
	if err != nil {
		return SessionResult{}, err
	}
	sessionToken, err := s.signer.issue(sessionClaims{
		Subject:   user.ID,
		TenantID:  membership.TenantID,
		SessionID: sessionID,
		TokenID:   tokenID,
		ExpiresAt: expiresAt,
		IssuedAt:  now,
	})
	if err != nil {
		return SessionResult{}, err
	}

	var verifyFailed bool
	var staleChallenge bool
	consumedHere := false
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var live models.User
		if err := lockUserRowForUpdate(tx).
			Select("id, auth_source, mfa_enabled, mfa_totp_secret_cipher, mfa_last_totp_step, mfa_recovery_code_hashes, password_updated_at, mfa_enrolled_at").
			First(&live, "id = ?", user.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				staleChallenge = true
				return apperror.ErrUnauthenticated
			}
			return fmt.Errorf("reload user for mfa verify: %w", err)
		}
		liveAuthSource := live.AuthSource
		if liveAuthSource == "" {
			liveAuthSource = models.AuthSourceExternal
		}
		if liveAuthSource == models.AuthSourceLocal && !s.LocalAdminEnabled() {
			staleChallenge = true
			return apperror.ErrUnauthenticated
		}
		if !live.MFAEnabled || challengeInvalidatedByUserState(claims, liveAuthSource, live.PasswordUpdatedAt, live.MFAEnrolledAt) {
			staleChallenge = true
			return apperror.ErrUnauthenticated
		}
		if live.MFATOTPSecretCipher != user.MFATOTPSecretCipher {
			return fmt.Errorf("%w: MFA secret changed concurrently; please retry", apperror.ErrConflict)
		}

		// Recheck challenge consumption/burn state and authorization membership
		// inside the FOR UPDATE transaction to close concurrent TOCTOU windows.
		consumedNow, recheckErr := s.mfaChallenges.isConsumed(ctx, claims.TokenID, now)
		if recheckErr != nil {
			return recheckErr
		}
		if consumedNow {
			return apperror.ErrUnauthenticated
		}
		var liveMembership models.Membership
		if err := tx.First(&liveMembership, "tenant_id = ? AND user_id = ?", claims.TenantID, user.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				staleChallenge = true
				return apperror.ErrForbidden
			}
			return fmt.Errorf("reload membership for mfa verify: %w", err)
		}
		if liveAuthSource == models.AuthSourceLocal && liveMembership.Role != "owner" && liveMembership.Role != "admin" {
			staleChallenge = true
			return apperror.ErrForbidden
		}
		deactivatedNow, err := s.scimUserDeactivatedTx(tx, liveMembership.TenantID, user.ID)
		if err != nil {
			return err
		}
		if deactivatedNow {
			staleChallenge = true
			return apperror.ErrForbidden
		}

		factor := ""
		if matchedStep, ok := verifyTOTP(secretBytes, code, now, live.MFALastTOTPStep); ok {
			res := tx.Model(&models.User{}).
				Where("id = ? AND mfa_enabled = ? AND mfa_totp_secret_cipher = ? AND mfa_last_totp_step < ?", user.ID, true, user.MFATOTPSecretCipher, matchedStep).
				Updates(map[string]any{
					"mfa_last_totp_step": matchedStep,
					"updated_at":         now,
				})
			if res.Error != nil {
				return fmt.Errorf("update mfa last totp step: %w", res.Error)
			}
			if res.RowsAffected == 0 {
				verifyFailed = true
				return apperror.ErrUnauthenticated
			}
			factor = "totp"
		} else {
			entries, parseErr := parseRecoveryCodeEntries(live.MFARecoveryCodeHashes)
			if parseErr != nil {
				return parseErr
			}
			remaining, ok := consumeRecoveryCodeWithPeppers(entries, code, s.recoveryCodeVerificationPeppers())
			if !ok {
				verifyFailed = true
				return apperror.ErrUnauthenticated
			}
			nextHashes, marshalErr := marshalRecoveryCodeEntries(remaining)
			if marshalErr != nil {
				return marshalErr
			}
			res := tx.Model(&models.User{}).
				Where("id = ? AND mfa_enabled = ? AND mfa_totp_secret_cipher = ? AND "+recoveryCodeCASCondition(tx), user.ID, true, user.MFATOTPSecretCipher, live.MFARecoveryCodeHashes).
				Updates(map[string]any{
					"mfa_recovery_code_hashes": nextHashes,
					"updated_at":               now,
				})
			if res.Error != nil {
				return fmt.Errorf("consume mfa recovery code: %w", res.Error)
			}
			if res.RowsAffected == 0 {
				verifyFailed = true
				return apperror.ErrUnauthenticated
			}
			factor = "recovery_code"
		}

		consumedOK, consumeErr := s.mfaChallenges.tryConsume(ctx, claims.TokenID, claims.ExpiresAt, now)
		if consumeErr != nil {
			return consumeErr
		}
		if !consumedOK {
			return apperror.ErrUnauthenticated
		}
		consumedHere = true

		session := models.AuthSession{
			ID:         sessionID,
			UserID:     user.ID,
			TenantID:   membership.TenantID,
			TokenID:    tokenID,
			ExpiresAt:  expiresAt,
			LastSeenAt: now,
			UserAgent:  truncate(userAgent, 512),
			IPAddress:  truncate(ipAddress, 128),
		}
		if err := tx.Create(&session).Error; err != nil {
			return fmt.Errorf("create mfa-verified auth session: %w", err)
		}

		auditAction := firstNonEmpty(claims.AuditAction, "login")
		auditReason := firstNonEmpty(claims.AuditReason, "credential_type=session") + ";mfa=" + factor
		if tx.Dialector.Name() == "postgres" || tx.Migrator().HasTable(&models.AuditLog{}) {
			if err := tx.Create(&models.AuditLog{
				TenantID:     membership.TenantID,
				ActorID:      user.ID,
				Action:       auditAction,
				ResourceType: "session",
				ResourceID:   sessionID,
				Allowed:      true,
				Reason:       auditReason,
				IPAddress:    truncate(ipAddress, 128),
				UserAgent:    truncate(userAgent, 512),
			}).Error; err != nil {
				return fmt.Errorf("record mfa login audit: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		if consumedHere {
			s.mfaChallenges.release(ctx, claims.TokenID)
		}
		if staleChallenge {
			_ = s.mfaChallenges.burn(ctx, claims.TokenID, claims.ExpiresAt, now)
		}
		if verifyFailed {
			burned, recordErr := s.mfaChallenges.recordFailure(ctx, claims.TokenID, claims.ExpiresAt, now)
			if recordErr != nil {
				slog.Warn("mfa_challenge_record_failure_failed", "tenant_id", membership.TenantID, "user_id", user.ID, "error", recordErr)
				_ = s.recordMFAAudit(s.db.WithContext(ctx), membership.TenantID, user.ID, "mfa_verify", false, "failure_tracking_error", "", ipAddress, userAgent)
				return SessionResult{}, fmt.Errorf("record mfa challenge failure: %w", recordErr)
			}
			reason := "invalid_code"
			if burned {
				reason = "challenge_exhausted"
			}
			_ = s.recordMFAAudit(s.db.WithContext(ctx), membership.TenantID, user.ID, "mfa_verify", false, reason, "", ipAddress, userAgent)
		}
		return SessionResult{}, err
	}

	return SessionResult{
		Token:     sessionToken,
		ExpiresAt: expiresAt,
		User:      user,
		Principal: authz.Principal{
			SubjectID:          user.ID,
			TenantID:           membership.TenantID,
			CredentialType:     "session",
			CredentialID:       sessionID,
			AuthSource:         authSource,
			MustChangePassword: authSource == models.AuthSourceLocal && user.MustChangePassword,
			MFAEnabled:         true,
			MFASetupRequired:   false,
		},
	}, nil
}
