// Package compliance coordinates B8 financial minimum compliance controls:
// KMS envelope status and credential rotation, per-tenant model egress
// narrowing policies, and the unified compliance status overview.
package compliance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/dlp"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/redispubsub"
	"github.com/hzc19970630/rag-platform/internal/platform/secrets"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

const egressCacheTTL = 30 * time.Second

// Options supplies deployment-level compliance metadata and ports without
// importing internal/config or storage provider adapters.
type Options struct {
	DB                      *gorm.DB
	Cipher                  *secrets.Cipher
	Authorization           *authz.Service
	DLP                     *dlp.Service
	BaseEgress              *egress.Policy
	CryptoProfile           string
	S3SSEMode               string
	S3SSEKMSKeyID           string
	ObjectCipher            string
	SM2SigningEnabled       bool
	SM2KeyID                string
	SM2PublicKeyFingerprint string
	Metrics                 metrics.Recorder
}

// Status summarizes the tenant's active compliance controls for security review.
type Status struct {
	TenantID                string                  `json:"tenantId"`
	RLSMode                 string                  `json:"rlsMode"`
	CryptoProfile           string                  `json:"cryptoProfile"`
	CredentialCipher        string                  `json:"credentialCipher"`
	ObjectCipher            string                  `json:"objectCipher"`
	SM2SigningEnabled       bool                    `json:"sm2SigningEnabled"`
	SM2KeyID                string                  `json:"sm2KeyId,omitempty"`
	SM2PublicKeyFingerprint string                  `json:"sm2PublicKeyFingerprint,omitempty"`
	KMSProvider             string                  `json:"kmsProvider"`
	KMSKeyID                string                  `json:"kmsKeyId"`
	KMSHealthy              bool                    `json:"kmsHealthy"`
	KMSError                string                  `json:"kmsError,omitempty"`
	S3SSEMode               string                  `json:"s3SseMode"`
	S3SSEKMSKeyID           string                  `json:"s3SseKmsKeyId,omitempty"`
	AuditChain              authz.AuditChainSummary `json:"auditChain"`
	EgressMode              string                  `json:"egressMode"`
	EgressDeployHosts       []string                `json:"egressDeployHosts"`
	EgressTenantHosts       []string                `json:"egressTenantHosts"`
	EgressDenyPrivate       bool                    `json:"egressDenyPrivate"`
	EgressRequireTLS        bool                    `json:"egressRequireTls"`
	DLPEnabled              bool                    `json:"dlpEnabled"`
	DLPMode                 string                  `json:"dlpMode"`
	DLPKBOverrides          int                     `json:"dlpKbOverrides"`
	GeneratedAt             time.Time               `json:"generatedAt"`
}

// RotationReport reports how many stored envelopes were re-wrapped under the
// currently active KEK/keyring key.
type RotationReport struct {
	Provider            string    `json:"provider"`
	KeyID               string    `json:"keyId"`
	RotatedConnectors   int       `json:"rotatedConnectors"`
	RotatedProviders    int       `json:"rotatedProviders"`
	RotatedMFASecrets   int       `json:"rotatedMfaSecrets,omitempty"`
	SkippedAlreadyFresh int       `json:"skippedAlreadyFresh"`
	CompletedAt         time.Time `json:"completedAt"`
}

// EgressPolicyView combines the read-only deployment baseline with the
// tenant's optional narrowing override.
type EgressPolicyView struct {
	DeploymentMode        string     `json:"deploymentMode"`
	DeploymentAllowlist   []string   `json:"deploymentAllowlist"`
	DeploymentDenyPrivate bool       `json:"deploymentDenyPrivate"`
	DeploymentRequireTLS  bool       `json:"deploymentRequireTls"`
	TenantEnabled         bool       `json:"tenantEnabled"`
	TenantAllowedHosts    []string   `json:"tenantAllowedHosts"`
	TenantDenyPrivate     bool       `json:"tenantDenyPrivate"`
	TenantRequireTLS      bool       `json:"tenantRequireTls"`
	UpdatedBy             string     `json:"updatedBy,omitempty"`
	UpdatedAt             *time.Time `json:"updatedAt,omitempty"`
}

// EgressPolicyInput updates the tenant-level narrowing policy.
type EgressPolicyInput struct {
	Enabled        bool
	AllowedHosts   []string
	DenyPrivateIPs bool
	RequireHTTPS   bool
}

type cachedEgress struct {
	policy    *egress.Policy
	expiresAt time.Time
}

// Service owns compliance overview, KMS credential re-wrapping, and tenant
// egress policy narrowing.
type Service struct {
	db                      *gorm.DB
	cipher                  *secrets.Cipher
	authorization           *authz.Service
	dlp                     *dlp.Service
	baseEgress              *egress.Policy
	cryptoProfile           string
	s3SSEMode               string
	s3SSEKMSKeyID           string
	objectCipher            string
	sm2SigningEnabled       bool
	sm2KeyID                string
	sm2PublicKeyFingerprint string
	metrics                 metrics.Recorder

	mu                   sync.RWMutex
	egressCache          map[string]cachedEgress
	mfaFallbackDecryptor func(ctx context.Context, ciphertext string) ([]byte, error)

	invalidation *redispubsub.TenantInvalidator
}

func NewService(opts Options) *Service {
	rec := opts.Metrics
	if rec == nil {
		rec = metrics.Nop{}
	}
	profile := strings.ToLower(strings.TrimSpace(opts.CryptoProfile))
	if profile == "" {
		if opts.Cipher != nil {
			profile = string(opts.Cipher.Profile())
		} else {
			profile = "standard"
		}
	}
	sseMode := strings.ToLower(strings.TrimSpace(opts.S3SSEMode))
	if sseMode == "" {
		sseMode = "none"
	}
	objectCipher := strings.TrimSpace(opts.ObjectCipher)
	if objectCipher == "" {
		switch sseMode {
		case "s3":
			objectCipher = "sse-s3-aes256"
		case "kms":
			objectCipher = "sse-kms"
		case "sm4":
			objectCipher = "sm4-gcm-v1"
		default:
			objectCipher = "none"
		}
	}
	s := &Service{
		db:                      opts.DB,
		cipher:                  opts.Cipher,
		authorization:           opts.Authorization,
		dlp:                     opts.DLP,
		baseEgress:              opts.BaseEgress,
		cryptoProfile:           profile,
		s3SSEMode:               sseMode,
		s3SSEKMSKeyID:           strings.TrimSpace(opts.S3SSEKMSKeyID),
		objectCipher:            objectCipher,
		sm2SigningEnabled:       opts.SM2SigningEnabled,
		sm2KeyID:                strings.TrimSpace(opts.SM2KeyID),
		sm2PublicKeyFingerprint: strings.TrimSpace(opts.SM2PublicKeyFingerprint),
		metrics:                 rec,
		egressCache:             make(map[string]cachedEgress, 16),
	}
	s.invalidation = redispubsub.NewTenantInvalidator(redispubsub.SubscriberConfig{
		Channel:           InvalidationChannel,
		ErrorPrefix:       "subscribe egress invalidation channel",
		ReconnectLogEvent: "egress_invalidation_pubsub_reconnecting",
		OnTenant:          s.invalidateEgress,
		OnReset:           s.invalidateAllEgress,
	})
	return s
}

func (s *Service) DLP() *dlp.Service { return s.dlp }

// SetMFAFallbackDecryptor registers an optional decryptor for legacy pre-KMS
// fallback MFA secret envelopes ("mfa-fallback-v1:" / "mfa-fallback-v2:") so
// RotateCredentials can migrate them into the active KMS/keyring cipher.
func (s *Service) SetMFAFallbackDecryptor(fn func(ctx context.Context, ciphertext string) ([]byte, error)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.mfaFallbackDecryptor = fn
	s.mu.Unlock()
}

func (s *Service) decryptMFASecretForRotation(ctx context.Context, ciphertext string) ([]byte, error) {
	if strings.HasPrefix(ciphertext, "mfa-fallback-v") {
		s.mu.RLock()
		decryptor := s.mfaFallbackDecryptor
		s.mu.RUnlock()
		if decryptor == nil {
			return nil, fmt.Errorf("fallback mfa decryptor is not configured")
		}
		return decryptor(ctx, ciphertext)
	}
	return s.cipher.DecryptContext(ctx, ciphertext)
}

func (s *Service) requireRole(ctx context.Context, principal authz.Principal, ownerOnly bool) error {
	if ownerOnly {
		_, err := authz.CheckTenantAdminSession(ctx, s.db, principal, "owner")
		return err
	}
	_, err := authz.CheckTenantAdminSession(ctx, s.db, principal, "owner", "admin")
	return err
}

// Status returns the aggregated compliance posture for the caller's tenant.
func (s *Service) Status(ctx context.Context, principal authz.Principal) (Status, error) {
	if err := s.requireRole(ctx, principal, false); err != nil {
		return Status{}, err
	}
	provider, keyID := secrets.KMSProviderLocal, ""
	kmsHealthy := true
	kmsErr := ""
	if s.cipher != nil {
		provider, keyID = s.cipher.ActiveKeyRef()
		checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := s.cipher.Ready(checkCtx)
		cancel()
		if err != nil {
			kmsHealthy = false
			kmsErr = err.Error()
		}
	}

	var chainSummary authz.AuditChainSummary
	if s.authorization != nil {
		var err error
		chainSummary, err = s.authorization.AuditChainStatus(ctx, principal.TenantID)
		if err != nil {
			return Status{}, err
		}
	}

	egressView, err := s.loadEgressView(ctx, principal.TenantID)
	if err != nil {
		return Status{}, err
	}
	effectiveEgressMode := egressView.DeploymentMode
	if egressView.TenantEnabled {
		effectiveEgressMode = egress.ModeEnforce
	}

	dlpEnabled, dlpMode, dlpOverrides, err := s.dlp.SummaryForTenant(ctx, principal.TenantID)
	if err != nil {
		return Status{}, err
	}

	credCipher := "aes-256-gcm"
	if s.cipher != nil {
		credCipher = s.cipher.CipherAlgorithm()
	} else if s.cryptoProfile == "sm" {
		credCipher = "sm4-gcm"
	}

	return Status{
		TenantID:                principal.TenantID,
		RLSMode:                 string(tenantdb.CurrentRLSMode()),
		CryptoProfile:           s.cryptoProfile,
		CredentialCipher:        credCipher,
		ObjectCipher:            s.objectCipher,
		SM2SigningEnabled:       s.sm2SigningEnabled,
		SM2KeyID:                s.sm2KeyID,
		SM2PublicKeyFingerprint: s.sm2PublicKeyFingerprint,
		KMSProvider:             provider,
		KMSKeyID:                keyID,
		KMSHealthy:              kmsHealthy,
		KMSError:                kmsErr,
		S3SSEMode:               s.s3SSEMode,
		S3SSEKMSKeyID:           s.s3SSEKMSKeyID,
		AuditChain:              chainSummary,
		EgressMode:              effectiveEgressMode,
		EgressDeployHosts:       nonNilSlice(egressView.DeploymentAllowlist),
		EgressTenantHosts:       nonNilSlice(egressView.TenantAllowedHosts),
		EgressDenyPrivate:       egressView.DeploymentDenyPrivate || (egressView.TenantEnabled && egressView.TenantDenyPrivate),
		EgressRequireTLS:        egressView.DeploymentRequireTLS || (egressView.TenantEnabled && egressView.TenantRequireTLS),
		DLPEnabled:              dlpEnabled,
		DLPMode:                 dlpMode,
		DLPKBOverrides:          dlpOverrides,
		GeneratedAt:             time.Now().UTC(),
	}, nil
}

// RotateCredentials re-encrypts all stored connector credentials and model
// provider API keys belonging to the caller's tenant using the active KEK/key
// in a single linear O(n) pass. External KMS DecryptContext/EncryptContext
// calls run outside DB write transactions, and writes use optimistic compare on
// the previous ciphertext so DB locks are never held across KMS latency and
// concurrent credential updates are never overwritten. Requires tenant owner role.
func (s *Service) RotateCredentials(ctx context.Context, principal authz.Principal) (RotationReport, error) {
	if err := s.requireRole(ctx, principal, true); err != nil {
		return RotationReport{}, err
	}
	if s.cipher == nil {
		return RotationReport{}, apperror.ErrNotReady
	}
	// Refresh external KMS key version metadata (e.g. Vault latest_version)
	// once in O(1) before scanning stored envelopes.
	if err := s.cipher.Ready(ctx); err != nil {
		return RotationReport{}, fmt.Errorf("kms not ready for rotation: %w", err)
	}
	provider, keyID := s.cipher.ActiveKeyRef()
	report := RotationReport{
		Provider: provider,
		KeyID:    keyID,
	}

	// Phase 1: snapshot candidate encrypted rows inside a short read transaction.
	var connectors []models.Connector
	var providers []models.ModelProvider
	var mfaUsers []models.User
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		if err := tenantdb.MustScoped(tx, principal.TenantID).
			Select("id, credential_ref").
			Find(&connectors).Error; err != nil {
			return fmt.Errorf("load connectors for rotation: %w", err)
		}
		if err := tenantdb.MustScoped(tx, principal.TenantID).
			Select("id, api_key_cipher").
			Find(&providers).Error; err != nil {
			return fmt.Errorf("load model providers for rotation: %w", err)
		}
		if tx.Dialector.Name() == "postgres" || (tx.Migrator().HasTable(&models.Membership{}) && tx.Migrator().HasTable(&models.User{})) {
			if err := tx.Model(&models.User{}).
				Select("users.id, users.mfa_totp_secret_cipher, users.mfa_totp_pending_cipher").
				Joins("JOIN memberships m ON m.user_id = users.id AND m.tenant_id = ?", principal.TenantID).
				Where("users.mfa_totp_secret_cipher <> '' OR users.mfa_totp_pending_cipher <> ''").
				Find(&mfaUsers).Error; err != nil {
				return fmt.Errorf("load user mfa secrets for rotation: %w", err)
			}
		}
		return nil
	}); err != nil {
		return RotationReport{}, err
	}

	// Phase 2: decrypt and re-encrypt via KMS/keyring completely outside any DB
	// transaction so row locks and DB connections are not held across network I/O.
	type rotatedSecret struct {
		id        string
		oldCipher string
		newCipher string
	}
	rotatedConnectors := make([]rotatedSecret, 0)
	for _, conn := range connectors {
		if strings.TrimSpace(conn.CredentialRef) == "" {
			continue
		}
		if !s.cipher.NeedsRotation(conn.CredentialRef) {
			report.SkippedAlreadyFresh++
			continue
		}
		plain, err := s.cipher.DecryptContext(ctx, conn.CredentialRef)
		if err != nil {
			return RotationReport{}, fmt.Errorf("decrypt connector %s: %w", conn.ID, err)
		}
		reencrypted, err := s.cipher.EncryptContext(ctx, plain)
		clear(plain)
		if err != nil {
			return RotationReport{}, fmt.Errorf("re-encrypt connector %s: %w", conn.ID, err)
		}
		rotatedConnectors = append(rotatedConnectors, rotatedSecret{
			id:        conn.ID,
			oldCipher: conn.CredentialRef,
			newCipher: reencrypted,
		})
	}

	rotatedProviders := make([]rotatedSecret, 0)
	for _, mp := range providers {
		if strings.TrimSpace(mp.APIKeyCipher) == "" {
			continue
		}
		if !s.cipher.NeedsRotation(mp.APIKeyCipher) {
			report.SkippedAlreadyFresh++
			continue
		}
		plain, err := s.cipher.DecryptContext(ctx, mp.APIKeyCipher)
		if err != nil {
			return RotationReport{}, fmt.Errorf("decrypt model provider %s: %w", mp.ID, err)
		}
		reencrypted, err := s.cipher.EncryptContext(ctx, plain)
		clear(plain)
		if err != nil {
			return RotationReport{}, fmt.Errorf("re-encrypt model provider %s: %w", mp.ID, err)
		}
		rotatedProviders = append(rotatedProviders, rotatedSecret{
			id:        mp.ID,
			oldCipher: mp.APIKeyCipher,
			newCipher: reencrypted,
		})
	}

	rotatedMFASecrets := make([]rotatedSecret, 0)
	rotatedMFAPending := make([]rotatedSecret, 0)
	for _, user := range mfaUsers {
		if strings.TrimSpace(user.MFATOTPSecretCipher) != "" {
			if !s.cipher.NeedsRotation(user.MFATOTPSecretCipher) {
				report.SkippedAlreadyFresh++
			} else {
				plain, err := s.decryptMFASecretForRotation(ctx, user.MFATOTPSecretCipher)
				if err != nil {
					return RotationReport{}, fmt.Errorf("decrypt user mfa secret %s: %w", user.ID, err)
				}
				reencrypted, err := s.cipher.EncryptContext(ctx, plain)
				clear(plain)
				if err != nil {
					return RotationReport{}, fmt.Errorf("re-encrypt user mfa secret %s: %w", user.ID, err)
				}
				rotatedMFASecrets = append(rotatedMFASecrets, rotatedSecret{
					id:        user.ID,
					oldCipher: user.MFATOTPSecretCipher,
					newCipher: reencrypted,
				})
			}
		}
		if strings.TrimSpace(user.MFATOTPPendingCipher) != "" {
			if !s.cipher.NeedsRotation(user.MFATOTPPendingCipher) {
				report.SkippedAlreadyFresh++
			} else {
				plain, err := s.decryptMFASecretForRotation(ctx, user.MFATOTPPendingCipher)
				if err != nil {
					return RotationReport{}, fmt.Errorf("decrypt user pending mfa secret %s: %w", user.ID, err)
				}
				reencrypted, err := s.cipher.EncryptContext(ctx, plain)
				clear(plain)
				if err != nil {
					return RotationReport{}, fmt.Errorf("re-encrypt user pending mfa secret %s: %w", user.ID, err)
				}
				rotatedMFAPending = append(rotatedMFAPending, rotatedSecret{
					id:        user.ID,
					oldCipher: user.MFATOTPPendingCipher,
					newCipher: reencrypted,
				})
			}
		}
	}

	// Phase 3: apply rotated ciphertexts in a short write transaction using
	// optimistic compare-and-swap on the previous ciphertext.
	report.CompletedAt = time.Now().UTC()
	err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		for _, item := range rotatedConnectors {
			res := tenantdb.MustScoped(tx, principal.TenantID).
				Model(&models.Connector{}).
				Where("id = ? AND credential_ref = ?", item.id, item.oldCipher).
				Updates(map[string]any{"credential_ref": item.newCipher, "updated_at": report.CompletedAt})
			if res.Error != nil {
				return fmt.Errorf("save rotated connector %s: %w", item.id, res.Error)
			}
			if res.RowsAffected > 0 {
				report.RotatedConnectors++
			}
		}

		for _, item := range rotatedProviders {
			res := tenantdb.MustScoped(tx, principal.TenantID).
				Model(&models.ModelProvider{}).
				Where("id = ? AND api_key_cipher = ?", item.id, item.oldCipher).
				Updates(map[string]any{"api_key_cipher": item.newCipher, "updated_at": report.CompletedAt})
			if res.Error != nil {
				return fmt.Errorf("save rotated model provider %s: %w", item.id, res.Error)
			}
			if res.RowsAffected > 0 {
				report.RotatedProviders++
			}
		}

		for _, item := range rotatedMFASecrets {
			res := tx.Model(&models.User{}).
				Where("id = ? AND mfa_totp_secret_cipher = ?", item.id, item.oldCipher).
				Updates(map[string]any{"mfa_totp_secret_cipher": item.newCipher, "updated_at": report.CompletedAt})
			if res.Error != nil {
				return fmt.Errorf("save rotated user mfa secret %s: %w", item.id, res.Error)
			}
			if res.RowsAffected > 0 {
				report.RotatedMFASecrets++
			}
		}

		for _, item := range rotatedMFAPending {
			res := tx.Model(&models.User{}).
				Where("id = ? AND mfa_totp_pending_cipher = ?", item.id, item.oldCipher).
				Updates(map[string]any{"mfa_totp_pending_cipher": item.newCipher, "updated_at": report.CompletedAt})
			if res.Error != nil {
				return fmt.Errorf("save rotated user pending mfa secret %s: %w", item.id, res.Error)
			}
			if res.RowsAffected > 0 {
				report.RotatedMFASecrets++
			}
		}

		return tx.Create(&models.AuditLog{
			TenantID:     principal.TenantID,
			ActorID:      principal.SubjectID,
			Action:       "kms_rotate",
			ResourceType: "kms",
			ResourceID:   provider + ":" + keyID,
			Allowed:      true,
			Reason:       fmt.Sprintf("connectors=%d;providers=%d;mfa_secrets=%d;skipped=%d", report.RotatedConnectors, report.RotatedProviders, report.RotatedMFASecrets, report.SkippedAlreadyFresh),
			RequestID:    principal.RequestID,
			IPAddress:    principal.IPAddress,
			UserAgent:    principal.UserAgent,
		}).Error
	})
	if err != nil {
		return RotationReport{}, err
	}
	return report, nil
}

// GetEgressPolicy returns the deployment baseline and the tenant override.
func (s *Service) GetEgressPolicy(ctx context.Context, principal authz.Principal) (EgressPolicyView, error) {
	if err := s.requireRole(ctx, principal, false); err != nil {
		return EgressPolicyView{}, err
	}
	return s.loadEgressView(ctx, principal.TenantID)
}

// UpsertEgressPolicy validates and saves the tenant's narrowing egress policy.
func (s *Service) UpsertEgressPolicy(ctx context.Context, principal authz.Principal, input EgressPolicyInput) (EgressPolicyView, error) {
	if err := s.requireRole(ctx, principal, false); err != nil {
		return EgressPolicyView{}, err
	}
	hosts, err := egress.ValidateEntries(input.AllowedHosts)
	if err != nil {
		return EgressPolicyView{}, err
	}
	hostsJSON, _ := json.Marshal(nonNilSlice(hosts))
	now := time.Now().UTC()

	err = tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		var existing models.TenantEgressPolicy
		findErr := tenantdb.MustScoped(tx, principal.TenantID).First(&existing).Error
		if errors.Is(findErr, gorm.ErrRecordNotFound) {
			row := models.TenantEgressPolicy{
				TenantID:       principal.TenantID,
				Enabled:        input.Enabled,
				AllowedHosts:   string(hostsJSON),
				DenyPrivateIPs: input.DenyPrivateIPs,
				RequireHTTPS:   input.RequireHTTPS,
				UpdatedBy:      principal.SubjectID,
				CreatedAt:      now,
				UpdatedAt:      now,
			}
			if err := tx.Create(&row).Error; err != nil {
				return fmt.Errorf("create tenant egress policy: %w", err)
			}
		} else if findErr != nil {
			return fmt.Errorf("load tenant egress policy: %w", findErr)
		} else {
			if err := tenantdb.MustScoped(tx, principal.TenantID).
				Model(&models.TenantEgressPolicy{}).
				Updates(map[string]any{
					"enabled":          input.Enabled,
					"allowed_hosts":    string(hostsJSON),
					"deny_private_ips": input.DenyPrivateIPs,
					"require_https":    input.RequireHTTPS,
					"updated_by":       principal.SubjectID,
					"updated_at":       now,
				}).Error; err != nil {
				return fmt.Errorf("update tenant egress policy: %w", err)
			}
		}
		return tx.Create(&models.AuditLog{
			TenantID:     principal.TenantID,
			ActorID:      principal.SubjectID,
			Action:       "egress_policy_updated",
			ResourceType: "egress_policy",
			ResourceID:   principal.TenantID,
			Allowed:      true,
			Reason:       fmt.Sprintf("enabled=%t;hosts=%d;deny_private=%t;require_https=%t", input.Enabled, len(hosts), input.DenyPrivateIPs, input.RequireHTTPS),
			RequestID:    principal.RequestID,
			IPAddress:    principal.IPAddress,
			UserAgent:    principal.UserAgent,
		}).Error
	})
	if err != nil {
		return EgressPolicyView{}, err
	}
	s.invalidateEgress(principal.TenantID)
	s.publishInvalidation(ctx, principal.TenantID)
	return s.loadEgressView(ctx, principal.TenantID)
}

// CheckEgress evaluates a candidate URL against the tenant's effective
// intersected egress policy without making any outbound network call.
func (s *Service) CheckEgress(ctx context.Context, principal authz.Principal, targetURL string) (egress.Decision, error) {
	if err := s.requireRole(ctx, principal, false); err != nil {
		return egress.Decision{}, err
	}
	if strings.TrimSpace(targetURL) == "" {
		return egress.Decision{}, apperror.Invalidf("url is required")
	}
	policy, err := s.Resolve(tenantdb.WithTenant(ctx, principal.TenantID))
	if err != nil {
		return egress.Decision{}, err
	}
	if policy == nil {
		return egress.Decision{Allowed: true, Mode: egress.ModeOff, Reason: "egress policy disabled"}, nil
	}
	return policy.ValidateURL(targetURL), nil
}

// Resolve implements egress.PolicyResolver, intersecting the deployment
// baseline with the tenant's narrowing policy (cached per tenant for 30s).
func (s *Service) Resolve(ctx context.Context) (*egress.Policy, error) {
	if s == nil {
		return nil, nil
	}
	tenantID, ok := tenantdb.TenantFrom(ctx)
	if !ok || strings.TrimSpace(tenantID) == "" || s.db == nil {
		return s.baseEgress, nil
	}
	now := time.Now()
	s.mu.RLock()
	cached, hit := s.egressCache[tenantID]
	s.mu.RUnlock()
	if hit && now.Before(cached.expiresAt) {
		return cached.policy, nil
	}
	var row models.TenantEgressPolicy
	err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).First(&row).Error
	effective := s.baseEgress
	if err == nil && row.Enabled {
		var hosts []string
		_ = json.Unmarshal([]byte(row.AllowedHosts), &hosts)
		narrowed, intersectErr := s.baseEgress.Intersect(egress.TenantOverride{
			Enabled:        true,
			AllowedHosts:   hosts,
			DenyPrivateIPs: row.DenyPrivateIPs,
			RequireHTTPS:   row.RequireHTTPS,
		})
		if intersectErr != nil {
			return nil, intersectErr
		}
		effective = narrowed
	} else if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, fmt.Errorf("load tenant egress policy: %w", err)
	}
	s.mu.Lock()
	if len(s.egressCache) > 256 {
		s.egressCache = make(map[string]cachedEgress, 16)
	}
	s.egressCache[tenantID] = cachedEgress{policy: effective, expiresAt: now.Add(egressCacheTTL)}
	s.mu.Unlock()
	return effective, nil
}

// RecordEgressDecision records metrics and (on denial/audit) an audit log row.
func (s *Service) RecordEgressDecision(ctx context.Context, targetURL string, d egress.Decision) {
	decisionLabel := "allowed"
	if !d.Allowed {
		decisionLabel = "blocked"
	} else if d.Audited {
		decisionLabel = "audited"
	}
	s.metrics.Inc("model_egress_decisions_total", metrics.Labels("decision", decisionLabel, "mode", d.Mode))
	if d.Allowed && !d.Audited {
		return
	}
	tenantID, ok := tenantdb.TenantFrom(ctx)
	if !ok || strings.TrimSpace(tenantID) == "" || s.db == nil {
		return
	}
	action := "model_egress_blocked"
	if d.Audited {
		action = "model_egress_audited"
	}
	_ = s.db.WithContext(ctx).Create(&models.AuditLog{
		TenantID:     tenantID,
		ActorID:      "system",
		Action:       action,
		ResourceType: "egress_policy",
		ResourceID:   d.Host,
		Allowed:      d.Allowed,
		Reason:       fmt.Sprintf("mode=%s;reason=%s", d.Mode, d.Reason),
	}).Error
}

func (s *Service) invalidateEgress(tenantID string) {
	s.mu.Lock()
	delete(s.egressCache, tenantID)
	s.mu.Unlock()
}

func (s *Service) loadEgressView(ctx context.Context, tenantID string) (EgressPolicyView, error) {
	view := EgressPolicyView{
		DeploymentMode:        s.baseEgress.Mode(),
		DeploymentAllowlist:   nonNilSlice(s.baseEgress.Allowlist()),
		DeploymentDenyPrivate: s.baseEgress.DenyPrivateIPs(),
		DeploymentRequireTLS:  s.baseEgress.RequireHTTPS(),
		TenantAllowedHosts:    []string{},
	}
	if s.db == nil || strings.TrimSpace(tenantID) == "" {
		return view, nil
	}
	var row models.TenantEgressPolicy
	err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return view, nil
	}
	if err != nil {
		return EgressPolicyView{}, fmt.Errorf("load tenant egress policy: %w", err)
	}
	var hosts []string
	_ = json.Unmarshal([]byte(row.AllowedHosts), &hosts)
	view.TenantEnabled = row.Enabled
	view.TenantAllowedHosts = nonNilSlice(hosts)
	view.TenantDenyPrivate = row.DenyPrivateIPs
	view.TenantRequireTLS = row.RequireHTTPS
	view.UpdatedBy = row.UpdatedBy
	t := row.UpdatedAt
	view.UpdatedAt = &t
	return view, nil
}

func nonNilSlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}
