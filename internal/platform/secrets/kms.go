package secrets

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/hzc19970630/rag-platform/internal/platform/cryptoagile"
)

const (
	KMSProviderLocal = "local"
	KMSProviderVault = "vault"
	KMSProviderHTTP  = "http"
	KMSProviderSM2   = "sm2"

	maxKMSErrorBodyLen = 256
)

// KeyManager wraps and unwraps 32-byte data encryption keys (DEKs) using an
// external Key Management Service (HashiCorp Vault Transit or a generic HTTP
// KMS proxy). Implementations must be safe for concurrent use.
type KeyManager interface {
	Provider() string
	KeyID() string
	WrapKey(ctx context.Context, dek []byte, aad []byte) (wrapped []byte, keyID string, err error)
	UnwrapKey(ctx context.Context, wrapped []byte, keyID string, aad []byte) (dek []byte, err error)
	Ready(ctx context.Context) error
}

// KMSOptions configures the optional external KeyManager for envelope
// encryption (v3 envelopes). When Provider is "" or "local", Cipher stays on
// the local keyring (v1/v2 envelopes).
type KMSOptions struct {
	Provider           string
	VaultAddr          string
	VaultToken         string
	VaultMount         string
	VaultKey           string
	VaultDerived       bool
	VaultAllowedKeys   []string
	HTTPEndpoint       string
	HTTPToken          string
	HTTPAllowedKeys    []string
	KeyID              string
	Timeout            time.Duration
	DEKCacheTTL        time.Duration
	HTTPClient         *http.Client
	RequireTLS         bool
	SM2Signer          *cryptoagile.SM2Signer
	SM2PreviousSigners []*cryptoagile.SM2Signer
}

// NewKeyManager constructs a remote KeyManager from options. Provider "local"
// or empty returns (nil, nil), signalling local keyring mode.
func NewKeyManager(opts KMSOptions) (KeyManager, error) {
	provider := strings.ToLower(strings.TrimSpace(opts.Provider))
	if provider == "" || provider == KMSProviderLocal {
		return nil, nil
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	client := cloneNoRedirectHTTPClient(opts.HTTPClient, timeout)
	switch provider {
	case KMSProviderVault:
		addr := strings.TrimRight(strings.TrimSpace(opts.VaultAddr), "/")
		token := strings.TrimSpace(opts.VaultToken)
		mount := strings.Trim(strings.TrimSpace(opts.VaultMount), "/")
		if mount == "" {
			mount = "transit"
		}
		key := strings.TrimSpace(opts.VaultKey)
		if key == "" {
			key = strings.TrimSpace(opts.KeyID)
		}
		if addr == "" || token == "" || key == "" {
			return nil, fmt.Errorf("vault kms requires KMS_VAULT_ADDR, KMS_VAULT_TOKEN and KMS_VAULT_KEY")
		}
		if err := validateKMSEndpointScheme(KMSProviderVault, addr, opts.RequireTLS); err != nil {
			return nil, err
		}
		escapedMount, err := sanitizeVaultMountPath(mount)
		if err != nil {
			return nil, err
		}
		if !isValidVaultTransitKeyName(key) {
			return nil, fmt.Errorf("invalid vault transit key name %q", key)
		}
		mgr := &VaultTransitManager{
			addr:        addr,
			token:       token,
			mount:       escapedMount,
			key:         key,
			allowedKeys: map[string]struct{}{key: {}},
			client:      client,
		}
		if opts.VaultDerived {
			mgr.derived.Store(true)
			mgr.derivedKnown.Store(true)
		}
		for _, allowed := range opts.VaultAllowedKeys {
			trimmed := strings.TrimSpace(allowed)
			if trimmed == "" {
				continue
			}
			if !isValidVaultTransitKeyName(trimmed) {
				return nil, fmt.Errorf("invalid vault transit allowed key name %q", trimmed)
			}
			mgr.allowedKeys[trimmed] = struct{}{}
		}
		return mgr, nil
	case KMSProviderHTTP:
		endpoint := strings.TrimRight(strings.TrimSpace(opts.HTTPEndpoint), "/")
		keyID := strings.TrimSpace(opts.KeyID)
		if keyID == "" {
			keyID = "default"
		}
		if endpoint == "" {
			return nil, fmt.Errorf("http kms requires KMS_HTTP_ENDPOINT")
		}
		if err := validateKMSEndpointScheme(KMSProviderHTTP, endpoint, opts.RequireTLS); err != nil {
			return nil, err
		}
		if !isValidHTTPKMSKeyID(keyID) {
			return nil, fmt.Errorf("invalid http kms key id %q", keyID)
		}
		mgr := &HTTPKMSManager{
			endpoint:    endpoint,
			token:       strings.TrimSpace(opts.HTTPToken),
			keyID:       keyID,
			allowedKeys: map[string]struct{}{keyID: {}},
			client:      client,
		}
		for _, allowed := range opts.HTTPAllowedKeys {
			trimmed := strings.TrimSpace(allowed)
			if trimmed == "" {
				continue
			}
			if !isValidHTTPKMSKeyID(trimmed) {
				return nil, fmt.Errorf("invalid http kms allowed key id %q", trimmed)
			}
			mgr.allowedKeys[trimmed] = struct{}{}
		}
		return mgr, nil
	case KMSProviderSM2:
		if opts.SM2Signer == nil || !opts.SM2Signer.CanSign() {
			return nil, fmt.Errorf("sm2 kms requires CRYPTO_SM2_PRIVATE_KEY")
		}
		mgr := &SM2KeyManager{
			signer:    opts.SM2Signer,
			fallbacks: map[string]*cryptoagile.SM2Signer{},
		}
		for _, prev := range opts.SM2PreviousSigners {
			if prev == nil {
				continue
			}
			if err := mgr.AddDecryptSigner(prev); err != nil {
				return nil, err
			}
		}
		return mgr, nil
	default:
		return nil, fmt.Errorf("unsupported KMS_PROVIDER %q (expected local, vault, http, or sm2)", opts.Provider)
	}
}

type kmsStatusError struct {
	provider   string
	method     string
	path       string
	statusCode int
	body       string
}

func (e *kmsStatusError) Error() string {
	return fmt.Sprintf("%s %s %s returned %d: %s", e.provider, e.method, e.path, e.statusCode, e.body)
}

func validateKMSEndpointScheme(provider, rawURL string, requireTLS bool) error {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed == nil || strings.TrimSpace(parsed.Host) == "" {
		return fmt.Errorf("%s kms endpoint %q is invalid", provider, rawURL)
	}
	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	switch scheme {
	case "https":
		return nil
	case "http":
		if requireTLS {
			return fmt.Errorf("%s kms endpoint must use https:// when RequireTLS is enabled", provider)
		}
		return nil
	default:
		return fmt.Errorf("%s kms endpoint has unsupported scheme %q (expected https or http)", provider, parsed.Scheme)
	}
}

func cloneNoRedirectHTTPClient(base *http.Client, timeout time.Duration) *http.Client {
	var c http.Client
	if base != nil {
		c = *base
	} else {
		c.Timeout = timeout
	}
	// Never follow HTTP redirects for KMS endpoints so X-Vault-Token and
	// Authorization bearer credentials cannot be forwarded cross-host.
	c.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &c
}

func sanitizeKMSErrorBody(raw []byte) string {
	var b strings.Builder
	b.Grow(min(len(raw), maxKMSErrorBodyLen+3))
	lastSpace := true
	truncated := false
	for _, r := range string(raw) {
		if r == utf8.RuneError || unicode.IsControl(r) {
			if !lastSpace {
				if b.Len()+1 > maxKMSErrorBodyLen {
					truncated = true
					break
				}
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		if unicode.IsSpace(r) {
			if lastSpace {
				continue
			}
			if b.Len()+1 > maxKMSErrorBodyLen {
				truncated = true
				break
			}
			b.WriteByte(' ')
			lastSpace = true
			continue
		}
		rLen := utf8.RuneLen(r)
		if rLen <= 0 {
			continue
		}
		if b.Len()+rLen > maxKMSErrorBodyLen {
			truncated = true
			break
		}
		b.WriteRune(r)
		lastSpace = false
	}
	out := strings.TrimSpace(b.String())
	if truncated {
		return out + "..."
	}
	return out
}
