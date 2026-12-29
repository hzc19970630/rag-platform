package config

import (
	"fmt"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/platform/egress"
	"github.com/hzc19970630/rag-platform/internal/platform/secrets"
	"github.com/hzc19970630/rag-platform/internal/platform/storage"
)

// ComplianceConfig groups B8 financial minimum compliance controls: external
// KMS envelope wrapping, S3 server-side encryption, progressive HMAC audit
// chain signing, and deployment-level model egress allowlisting.
type ComplianceConfig struct {
	KMSProvider     string
	KMSVaultAddr    string
	KMSVaultToken   string
	KMSVaultMount   string
	KMSVaultKey     string
	KMSHTTPEndpoint string
	KMSHTTPToken    string
	KMSKeyID        string
	KMSTimeoutSec   int
	KMSDEKCacheSec  int

	S3SSEMode     string
	S3SSEKMSKeyID string

	AuditHMACKey string
	AuditHMACKID string

	ModelEgressMode           string
	ModelEgressAllowlist      []string
	ModelEgressDenyPrivateIPs bool
	ModelEgressRequireHTTPS   bool
}

func (c ComplianceConfig) Validate(appEnv string, chat ChatConfig, embedding EmbeddingConfig, rerank RerankConfig) error {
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
	case secrets.KMSProviderHTTP:
		if strings.TrimSpace(c.KMSHTTPEndpoint) == "" {
			return fmt.Errorf("KMS_PROVIDER=http requires KMS_HTTP_ENDPOINT")
		}
	default:
		return fmt.Errorf("KMS_PROVIDER must be local, vault, or http, got %q", c.KMSProvider)
	}
	if c.KMSTimeoutSec <= 0 {
		return fmt.Errorf("KMS_TIMEOUT_SECONDS must be positive")
	}
	if c.KMSDEKCacheSec < 0 {
		return fmt.Errorf("KMS_DEK_CACHE_TTL_SECONDS must not be negative")
	}

	sseMode := strings.ToLower(strings.TrimSpace(c.S3SSEMode))
	if sseMode == "" {
		sseMode = storage.SSEModeNone
	}
	switch sseMode {
	case storage.SSEModeNone, storage.SSEModeS3:
	case storage.SSEModeKMS:
		if strings.TrimSpace(c.S3SSEKMSKeyID) == "" {
			return fmt.Errorf("S3_SSE_KMS_KEY_ID is required when S3_SSE_MODE=kms")
		}
	default:
		return fmt.Errorf("S3_SSE_MODE must be none, s3, or kms, got %q", c.S3SSEMode)
	}

	if appEnv == "production" && strings.TrimSpace(c.AuditHMACKey) != "" && isRepositoryDefaultSecret(c.AuditHMACKey) {
		return fmt.Errorf("AUDIT_HMAC_KEY must not use a repository default value in production")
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
		if embedding.Source == "remote" && strings.TrimSpace(embedding.BaseURL) != "" {
			targets = append(targets, struct{ name, url string }{"EMBEDDING_BASE_URL", embedding.BaseURL})
		}
		if rerank.Source == "remote" && strings.TrimSpace(rerank.BaseURL) != "" {
			targets = append(targets, struct{ name, url string }{"RERANK_BASE_URL", rerank.BaseURL})
		}
		for _, target := range targets {
			if d := policy.ValidateURL(target.url); !d.Allowed {
				return fmt.Errorf("%s (%s) violates MODEL_EGRESS_MODE=enforce: %s", target.name, target.url, d.Reason)
			}
		}
	}
	return nil
}
