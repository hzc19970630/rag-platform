package config

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
	"github.com/hzc19970630/rag-platform/internal/platform/search"
	"github.com/hzc19970630/rag-platform/internal/platform/secrets"
	"github.com/hzc19970630/rag-platform/internal/platform/storage"
)

func validateHTTPURL(name, raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("%s must be a valid http(s) URL", name)
	}
	return nil
}

// ComplianceConfig groups B8 financial minimum compliance controls and B31
// cryptographic agility / Chinese GM/T (SM2/SM3/SM4) settings.
type ComplianceConfig struct {
	CryptoProfile         string
	CryptoSM2PrivateKey   string
	CryptoSM2PublicKey    string
	CryptoSM2KeyID        string
	CryptoSM2VerifyKeys   string
	CryptoSM2PreviousKeys string

	KMSProvider         string
	KMSVaultAddr        string
	KMSVaultToken       string
	KMSVaultMount       string
	KMSVaultKey         string
	KMSVaultDerived     bool
	KMSVaultAllowedKeys []string
	KMSHTTPEndpoint     string
	KMSHTTPToken        string
	KMSHTTPAllowedKeys  []string
	KMSKeyID            string
	KMSTimeoutSec       int
	KMSDEKCacheSec      int

	S3SSEMode     string
	S3SSEKMSKeyID string

	AuditHMACKey                 string
	AuditHMACKID                 string
	AuditHMACVerifyKeys          string
	AuditChainAllowUnkeyedLegacy bool

	ModelEgressMode           string
	ModelEgressAllowlist      []string
	ModelEgressDenyPrivateIPs bool
	ModelEgressRequireHTTPS   bool
}

func (c ComplianceConfig) Validate(appEnv string, chat ChatConfig, embedding EmbeddingConfig, rerank RerankConfig) error {
	profile, err := cryptoagile.NormalizeProfile(c.CryptoProfile)
	if err != nil {
		return err
	}
	sm2Signer, err := cryptoagile.NewSM2Signer(cryptoagile.SM2Config{
		KeyID:      c.CryptoSM2KeyID,
		PrivateKey: c.CryptoSM2PrivateKey,
		PublicKey:  c.CryptoSM2PublicKey,
		VerifyKeys: c.CryptoSM2VerifyKeys,
	})
	if err != nil {
		return err
	}
	sm2PreviousSigners, err := ParseSM2PreviousSigners(c.CryptoSM2PreviousKeys)
	if err != nil {
		return err
	}

	provider := strings.ToLower(strings.TrimSpace(c.KMSProvider))
	if provider == "" {
		provider = secrets.KMSProviderLocal
	}
	switch provider {
	case secrets.KMSProviderLocal:
	case secrets.KMSProviderVault:
		if strings.TrimSpace(c.KMSVaultAddr) == "" || strings.TrimSpace(c.KMSVaultToken) == "" || (strings.TrimSpace(c.KMSVaultKey) == "" && strings.TrimSpace(c.KMSKeyID) == "") {
			return fmt.Errorf("KMS_PROVIDER=vault requires KMS_VAULT_ADDR, KMS_VAULT_TOKEN, and KMS_VAULT_KEY")
		}
		if err := validateHTTPURL("KMS_VAULT_ADDR", c.KMSVaultAddr); err != nil {
			return err
		}
		if _, err := secrets.NewKeyManager(secrets.KMSOptions{
			Provider:         provider,
			VaultAddr:        c.KMSVaultAddr,
			VaultToken:       c.KMSVaultToken,
			VaultMount:       c.KMSVaultMount,
			VaultKey:         c.KMSVaultKey,
			VaultDerived:     c.KMSVaultDerived,
			VaultAllowedKeys: c.KMSVaultAllowedKeys,
			KeyID:            c.KMSKeyID,
		}); err != nil {
			return err
		}
	case secrets.KMSProviderHTTP:
		if strings.TrimSpace(c.KMSHTTPEndpoint) == "" {
			return fmt.Errorf("KMS_PROVIDER=http requires KMS_HTTP_ENDPOINT")
		}
		if err := validateHTTPURL("KMS_HTTP_ENDPOINT", c.KMSHTTPEndpoint); err != nil {
			return err
		}
		if _, err := secrets.NewKeyManager(secrets.KMSOptions{
			Provider:        provider,
			HTTPEndpoint:    c.KMSHTTPEndpoint,
			HTTPToken:       c.KMSHTTPToken,
			HTTPAllowedKeys: c.KMSHTTPAllowedKeys,
			KeyID:           c.KMSKeyID,
		}); err != nil {
			return err
		}
	case secrets.KMSProviderSM2:
		if !profile.IsSM() {
			return fmt.Errorf("KMS_PROVIDER=sm2 requires CRYPTO_PROFILE=sm")
		}
		if sm2Signer == nil || !sm2Signer.CanSign() {
			return fmt.Errorf("KMS_PROVIDER=sm2 requires CRYPTO_SM2_PRIVATE_KEY")
		}
		if _, err := secrets.NewKeyManager(secrets.KMSOptions{
			Provider:           provider,
			SM2Signer:          sm2Signer,
			SM2PreviousSigners: sm2PreviousSigners,
		}); err != nil {
			return err
		}
	default:
		return fmt.Errorf("KMS_PROVIDER must be local, vault, http, or sm2, got %q", c.KMSProvider)
	}
	if c.KMSTimeoutSec <= 0 {
		return fmt.Errorf("KMS_TIMEOUT_SECONDS must be positive")
	}
	if c.KMSDEKCacheSec < 0 {
		return fmt.Errorf("KMS_DEK_CACHE_TTL_SECONDS must not be negative")
	}

	sseMode := strings.ToLower(strings.TrimSpace(c.S3SSEMode))
	if sseMode == "" {
		if profile.IsSM() {
			sseMode = storage.SSEModeSM4
		} else {
			sseMode = storage.SSEModeNone
		}
	}
	switch sseMode {
	case storage.SSEModeNone:
		if profile.IsSM() && appEnv == "production" {
			return fmt.Errorf("S3_SSE_MODE=none is not permitted in production under CRYPTO_PROFILE=sm (use sm4 or kms)")
		}
	case storage.SSEModeS3:
		if profile.IsSM() {
			return fmt.Errorf("S3_SSE_MODE=s3 (AES-256) cannot be used with CRYPTO_PROFILE=sm; use S3_SSE_MODE=sm4 or kms")
		}
	case storage.SSEModeSM4:
	case storage.SSEModeKMS:
		if strings.TrimSpace(c.S3SSEKMSKeyID) == "" {
			return fmt.Errorf("S3_SSE_KMS_KEY_ID is required when S3_SSE_MODE=kms")
		}
	default:
		return fmt.Errorf("S3_SSE_MODE must be none, s3, kms, or sm4, got %q", c.S3SSEMode)
	}

	if appEnv == "production" && strings.TrimSpace(c.AuditHMACKey) != "" && isRepositoryDefaultSecret(c.AuditHMACKey) {
		return fmt.Errorf("AUDIT_HMAC_KEY must not use a repository default value in production")
	}
	verifyKeys, err := ParseAuditHMACVerifyKeys(c.AuditHMACVerifyKeys)
	if err != nil {
		return err
	}
	if appEnv == "production" {
		for kid, secret := range verifyKeys {
			if isRepositoryDefaultSecret(string(secret)) {
				return fmt.Errorf("AUDIT_HMAC_VERIFY_KEYS entry %q must not use a repository default value in production", kid)
			}
		}
	}

	policy, err := egress.NewPolicy(egress.Config{
		Mode:           c.ModelEgressMode,
		Allowlist:      c.ModelEgressAllowlist,
		DenyPrivateIPs: c.ModelEgressDenyPrivateIPs,
		RequireHTTPS:   c.ModelEgressRequireHTTPS,
	})
	if err != nil {
		return err
	}
	if policy.Mode() == egress.ModeEnforce {
		targets := []struct {
			name string
			url  string
		}{}
		if chat.Source == "remote" && strings.TrimSpace(chat.BaseURL) != "" {
			targets = append(targets, struct{ name, url string }{"CHAT_BASE_URL", chat.BaseURL})
		}
		if strings.TrimSpace(chat.HealthURL) != "" {
			targets = append(targets, struct{ name, url string }{"CHAT_HEALTH_URL", chat.HealthURL})
		}
		if embedding.Source == "remote" && strings.TrimSpace(embedding.BaseURL) != "" {
			targets = append(targets, struct{ name, url string }{"EMBEDDING_BASE_URL", embedding.BaseURL})
		}
		if strings.TrimSpace(embedding.HealthURL) != "" {
			targets = append(targets, struct{ name, url string }{"EMBEDDING_HEALTH_URL", embedding.HealthURL})
		}
		if rerank.Source == "remote" && strings.TrimSpace(rerank.BaseURL) != "" {
			targets = append(targets, struct{ name, url string }{"RERANK_BASE_URL", rerank.BaseURL})
		}
		if strings.TrimSpace(rerank.HealthURL) != "" {
			targets = append(targets, struct{ name, url string }{"RERANK_HEALTH_URL", rerank.HealthURL})
		}
		if strings.TrimSpace(c.KMSVaultAddr) != "" {
			targets = append(targets, struct{ name, url string }{"KMS_VAULT_ADDR", c.KMSVaultAddr})
		}
		if strings.TrimSpace(c.KMSHTTPEndpoint) != "" {
			targets = append(targets, struct{ name, url string }{"KMS_HTTP_ENDPOINT", c.KMSHTTPEndpoint})
		}
		for _, target := range targets {
			if err := validateHTTPURL(target.name, target.url); err != nil {
				return err
			}
			if d := policy.ValidateURL(target.url); !d.Allowed {
				return fmt.Errorf("%s (%s) violates MODEL_EGRESS_MODE=enforce: %s", target.name, target.url, d.Reason)
			}
		}
	}
	return nil
}

// ValidateExternalEgress validates external search (OpenSearch) and external
// layout parser endpoints against MODEL_EGRESS_MODE=enforce when those
// optional subsystems are enabled.
func (c ComplianceConfig) ValidateExternalEgress(searchCfg SearchConfig, parserCfg ExternalParserConfig) error {
	policy, err := egress.NewPolicy(egress.Config{
		Mode:           c.ModelEgressMode,
		Allowlist:      c.ModelEgressAllowlist,
		DenyPrivateIPs: c.ModelEgressDenyPrivateIPs,
		RequireHTTPS:   c.ModelEgressRequireHTTPS,
	})
	if err != nil {
		return err
	}
	if policy.Mode() != egress.ModeEnforce {
		return nil
	}
	if searchCfg.NormalizedBackend() == search.BackendOpenSearch {
		for _, raw := range searchCfg.OpenSearchEndpoints {
			endpoint := strings.TrimSpace(raw)
			if endpoint == "" {
				continue
			}
			if err := validateStrictHTTPURL("OPENSEARCH_ENDPOINTS", endpoint); err != nil {
				return err
			}
			if d := policy.ValidateURL(endpoint); !d.Allowed {
				return fmt.Errorf("OPENSEARCH_ENDPOINTS (%s) violates MODEL_EGRESS_MODE=enforce: %s", endpoint, d.Reason)
			}
		}
	}
	if parserCfg.Enabled() && strings.TrimSpace(parserCfg.Endpoint) != "" {
		endpoint := strings.TrimSpace(parserCfg.Endpoint)
		if err := validateStrictHTTPURL("EXTERNAL_PARSER_ENDPOINT", endpoint); err != nil {
			return err
		}
		if d := policy.ValidateURL(endpoint); !d.Allowed {
			return fmt.Errorf("EXTERNAL_PARSER_ENDPOINT (%s) violates MODEL_EGRESS_MODE=enforce: %s", endpoint, d.Reason)
		}
	}
	return nil
}

// ValidateOIDCEgress validates OIDC_ISSUER against MODEL_EGRESS_MODE=enforce
// when OIDC authentication is enabled so misconfigured egress policies fail
// fast at startup instead of failing runtime logins with ErrEgressDenied.
func (c ComplianceConfig) ValidateOIDCEgress(oidcCfg OIDCConfig) error {
	if !oidcCfg.Enabled {
		return nil
	}
	policy, err := egress.NewPolicy(egress.Config{
		Mode:           c.ModelEgressMode,
		Allowlist:      c.ModelEgressAllowlist,
		DenyPrivateIPs: c.ModelEgressDenyPrivateIPs,
		RequireHTTPS:   c.ModelEgressRequireHTTPS,
	})
	if err != nil {
		return err
	}
	if policy.Mode() != egress.ModeEnforce {
		return nil
	}
	issuer := strings.TrimSpace(oidcCfg.Issuer)
	if err := validateHTTPURL("OIDC_ISSUER", issuer); err != nil {
		return err
	}
	if d := policy.ValidateURL(issuer); !d.Allowed {
		return fmt.Errorf("OIDC_ISSUER (%s) violates MODEL_EGRESS_MODE=enforce: %s", issuer, d.Reason)
	}
	return nil
}

// ParseAuditHMACVerifyKeys parses a comma- or semicolon-separated list of
// "kid=secret" entries for verifying pre-rotation HMAC audit chain rows.
// Error messages never echo secret material.
func ParseAuditHMACVerifyKeys(raw string) (map[string][]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	entries := strings.FieldsFunc(trimmed, func(r rune) bool {
		return r == ',' || r == ';'
	})
	out := make(map[string][]byte, len(entries))
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		kid, secret, ok := strings.Cut(entry, "=")
		kid = strings.TrimSpace(kid)
		secret = strings.TrimSpace(secret)
		if !ok || kid == "" || secret == "" {
			return nil, fmt.Errorf("AUDIT_HMAC_VERIFY_KEYS entries must use kid=secret format")
		}
		if _, dup := out[kid]; dup {
			return nil, fmt.Errorf("duplicate AUDIT_HMAC_VERIFY_KEYS key id %q", kid)
		}
		out[kid] = []byte(secret)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// ParseSM2PreviousSigners parses a comma- or semicolon-separated list of
// historical SM2 private keys for zero-downtime SM2 KMS decryption rotation.
// Each entry may be "kid=<pem|hex|base64>" or a bare "<pem|hex|base64>" key.
// Error messages never echo raw private key material.
func ParseSM2PreviousSigners(raw string) ([]*cryptoagile.SM2Signer, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	entries := strings.FieldsFunc(trimmed, func(r rune) bool {
		return r == ',' || r == ';'
	})
	signers := make([]*cryptoagile.SM2Signer, 0, len(entries))
	seenKIDs := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		kid := ""
		keyRaw := entry
		if !strings.HasPrefix(entry, "-----BEGIN") {
			if left, right, ok := strings.Cut(entry, "="); ok {
				leftTrim := strings.TrimSpace(left)
				rightTrim := strings.TrimSpace(right)
				// Distinguish "kid=<key>" from a bare base64 key with trailing "=" padding.
				if leftTrim != "" && rightTrim != "" && strings.Trim(rightTrim, "=") != "" {
					kid = leftTrim
					keyRaw = rightTrim
				}
			}
		}
		if kid == "" {
			kid = fmt.Sprintf("sm2-prev-%d", len(signers)+1)
		}
		if _, dup := seenKIDs[kid]; dup {
			return nil, fmt.Errorf("duplicate CRYPTO_SM2_PREVIOUS_KEYS key id %q", kid)
		}
		signer, err := cryptoagile.NewSM2Signer(cryptoagile.SM2Config{
			KeyID:      kid,
			PrivateKey: keyRaw,
		})
		if err != nil {
			return nil, fmt.Errorf("parse CRYPTO_SM2_PREVIOUS_KEYS entry %q: %w", kid, err)
		}
		seenKIDs[kid] = struct{}{}
		signers = append(signers, signer)
	}
	if len(signers) == 0 {
		return nil, nil
	}
	return signers, nil
}
