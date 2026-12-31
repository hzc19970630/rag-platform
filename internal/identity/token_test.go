package identity

import (
	"strings"
	"testing"
	"time"
)

func testSigner(t *testing.T) *tokenSigner {
	t.Helper()
	signer, err := newTokenSigner(AuthOptions{
		SigningKeys:       []string{"old:old-secret-at-least-16", "new:new-secret-at-least-16"},
		ActiveKeyID:       "new",
		SessionTTLSeconds: 3600,
		JWTIssuer:         "rag-platform",
		JWTAudience:       "rag-api",
	})
	if err != nil {
		t.Fatalf("newTokenSigner: %v", err)
	}
	return signer
}

func validClaims(expires time.Time) sessionClaims {
	return sessionClaims{
		Subject: "user-1", TenantID: "tenant-1", SessionID: "session-1", TokenID: "token-1",
		ExpiresAt: expires, IssuedAt: time.Now().Add(-time.Minute),
	}
}

func TestTokenSignerIssuesWithActiveKeyAndVerifies(t *testing.T) {
	signer := testSigner(t)
	raw, err := signer.issue(validClaims(time.Now().Add(time.Hour)))
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if !strings.HasPrefix(raw, encodeSegment([]byte(`{"alg":"HS256","typ":"JWT","kid":"new"}`))) {
		t.Fatal("token must be signed with the active key id")
	}
	claims, err := signer.verify(raw)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if claims.Subject != "user-1" || claims.TenantID != "tenant-1" || claims.SessionID != "session-1" || claims.TokenID != "token-1" {
		t.Fatalf("claims round trip failed: %+v", claims)
	}
}

func TestTokenSignerKeepsOldKeyForRotation(t *testing.T) {
	oldSigner, err := newTokenSigner(AuthOptions{
		SigningKeys: []string{"old:old-secret-at-least-16", "new:new-secret-at-least-16"},
		ActiveKeyID: "old", SessionTTLSeconds: 3600, JWTIssuer: "rag-platform", JWTAudience: "rag-api",
	})
	if err != nil {
		t.Fatalf("newTokenSigner: %v", err)
	}
	raw, err := oldSigner.issue(validClaims(time.Now().Add(time.Hour)))
	if err != nil {
		t.Fatalf("issue with old key: %v", err)
	}

	rotated := testSigner(t)
	if _, err := rotated.verify(raw); err != nil {
		t.Fatalf("a token signed by the retired key must verify during rotation: %v", err)
	}

	withoutOld, err := newTokenSigner(AuthOptions{
		SigningKeys: []string{"new:new-secret-at-least-16"},
		ActiveKeyID: "new", SessionTTLSeconds: 3600, JWTIssuer: "rag-platform", JWTAudience: "rag-api",
	})
	if err != nil {
		t.Fatalf("newTokenSigner: %v", err)
	}
	if _, err := withoutOld.verify(raw); err == nil {
		t.Fatal("a token whose key was removed must be rejected")
	}
}

func TestTokenSignerRejectsInvalidTokens(t *testing.T) {
	signer := testSigner(t)
	raw, err := signer.issue(validClaims(time.Now().Add(time.Hour)))
	if err != nil {
		t.Fatalf("issue: %v", err)
	}

	parts := strings.Split(raw, ".")
	tamperedPayload := encodeSegment([]byte(`{"sub":"attacker","tenant":"tenant-1","sid":"session-1","jti":"token-1","iss":"rag-platform","aud":"rag-api","exp":4102444800,"iat":1}`))
	cases := map[string]string{
		"malformed":       "not-a-token",
		"tampered":        parts[0] + "." + tamperedPayload + "." + parts[2],
		"bad signature":   parts[0] + "." + parts[1] + "." + encodeSegment([]byte("bogus")),
		"unknown key id":  encodeSegment([]byte(`{"alg":"HS256","typ":"JWT","kid":"missing"}`)) + "." + parts[1] + "." + parts[2],
		"wrong algorithm": encodeSegment([]byte(`{"alg":"none","typ":"JWT","kid":"new"}`)) + "." + parts[1] + "." + parts[2],
	}
	for name, token := range cases {
		if _, err := signer.verify(token); err == nil {
			t.Fatalf("%s token must be rejected", name)
		}
	}

	expired, err := signer.issue(validClaims(time.Now().Add(-time.Second)))
	if err != nil {
		t.Fatalf("issue expired: %v", err)
	}
	if _, err := signer.verify(expired); err == nil {
		t.Fatal("an expired token must be rejected")
	}

	claims := validClaims(time.Now().Add(time.Hour))
	claims.IssuedAt = time.Now().Add(5 * time.Minute)
	future, err := signer.issue(claims)
	if err != nil {
		t.Fatalf("issue future: %v", err)
	}
	if _, err := signer.verify(future); err == nil {
		t.Fatal("a token issued in the future must be rejected")
	}
}

func TestTokenSignerRequiresConfiguredActiveKey(t *testing.T) {
	if _, err := newTokenSigner(AuthOptions{
		SigningKeys: []string{"old:old-secret-at-least-16"}, ActiveKeyID: "missing",
		SessionTTLSeconds: 3600, JWTIssuer: "rag-platform", JWTAudience: "rag-api",
	}); err == nil {
		t.Fatal("an active key id that is not configured must be rejected")
	}
	if _, err := newTokenSigner(AuthOptions{
		SigningKeys: []string{":secret"}, ActiveKeyID: "",
		SessionTTLSeconds: 3600, JWTIssuer: "rag-platform", JWTAudience: "rag-api",
	}); err == nil {
		t.Fatal("an entry without kid:secret form must be rejected")
	}
}

func TestTokenSignerSeparatesSessionAndMFAChallengeTypes(t *testing.T) {
	signer := testSigner(t)
	now := time.Now()
	sessionToken, err := signer.issue(validClaims(now.Add(time.Hour)))
	if err != nil {
		t.Fatalf("issue session token: %v", err)
	}
	challengeToken, err := signer.issueMFAChallenge(mfaChallengeClaims{
		Subject:     "user-1",
		TenantID:    "tenant-1",
		TokenID:     "mfa-1",
		AuthSource:  "local",
		AuditAction: "local_admin_login",
		AuditReason: "auth_source=local",
		ExpiresAt:   now.Add(5 * time.Minute),
		IssuedAt:    now.Add(-time.Second),
	})
	if err != nil {
		t.Fatalf("issue mfa challenge: %v", err)
	}

	// Challenge token verifies with verifyMFAChallenge and NEVER with session verify.
	claims, err := signer.verifyMFAChallenge(challengeToken)
	if err != nil || claims.Subject != "user-1" || claims.TenantID != "tenant-1" || claims.TokenID != "mfa-1" {
		t.Fatalf("verifyMFAChallenge = (%+v, %v)", claims, err)
	}
	if _, err := signer.verify(challengeToken); err == nil {
		t.Fatal("MFA_CHALLENGE token must never verify as a session JWT")
	}

	// Regular session token must never verify as an MFA_CHALLENGE token.
	if _, err := signer.verifyMFAChallenge(sessionToken); err == nil {
		t.Fatal("session JWT must never verify as an MFA_CHALLENGE token")
	}

	// Expired MFA challenge token must be rejected.
	expiredChallenge, err := signer.issueMFAChallenge(mfaChallengeClaims{
		Subject:   "user-1",
		TenantID:  "tenant-1",
		TokenID:   "mfa-expired",
		ExpiresAt: now.Add(-time.Second),
		IssuedAt:  now.Add(-time.Minute),
	})
	if err != nil {
		t.Fatalf("issue expired challenge: %v", err)
	}
	if _, err := signer.verifyMFAChallenge(expiredChallenge); err == nil {
		t.Fatal("expired MFA challenge must be rejected")
	}
}

func TestMFAChallengePreservesNanosecondIssuedAtAndRejectsTamperedIatNano(t *testing.T) {
	signer := testSigner(t)
	now := time.Date(2026, 8, 15, 14, 22, 33, 456789123, time.UTC)
	signer.now = func() time.Time { return now }

	token, err := signer.issueMFAChallenge(mfaChallengeClaims{
		Subject:   "user-1",
		TenantID:  "tenant-1",
		TokenID:   "mfa-nano-1",
		ExpiresAt: now.Add(5 * time.Minute),
		IssuedAt:  now,
	})
	if err != nil {
		t.Fatalf("issueMFAChallenge: %v", err)
	}
	claims, err := signer.verifyMFAChallenge(token)
	if err != nil {
		t.Fatalf("verifyMFAChallenge: %v", err)
	}
	if !claims.IssuedAt.Equal(now) {
		t.Fatalf("IssuedAt = %v (ns=%d), want exact %v (ns=%d)", claims.IssuedAt, claims.IssuedAt.UnixNano(), now, now.UnixNano())
	}

	// Legacy token without iat_ns still verifies using whole-second iat.
	header := encodeSegment([]byte(`{"alg":"HS256","typ":"MFA_CHALLENGE","kid":"new"}`))
	legacyPayload := encodeSegment([]byte(`{"sub":"user-1","tenant":"tenant-1","jti":"mfa-legacy","iss":"rag-platform","aud":"rag-api","exp":` +
		formatInt64(now.Add(5*time.Minute).Unix()) + `,"iat":` + formatInt64(now.Unix()) + `}`))
	legacyInput := header + "." + legacyPayload
	legacyToken := legacyInput + "." + encodeSegment(signer.sign("new", legacyInput))
	legacyClaims, err := signer.verifyMFAChallenge(legacyToken)
	if err != nil {
		t.Fatalf("legacy verifyMFAChallenge: %v", err)
	}
	if !legacyClaims.IssuedAt.Equal(time.Unix(now.Unix(), 0).UTC()) {
		t.Fatalf("legacy IssuedAt = %v, want %v", legacyClaims.IssuedAt, time.Unix(now.Unix(), 0).UTC())
	}

	// Mismatched iat_ns (different second than iat) must be rejected.
	badPayload := encodeSegment([]byte(`{"sub":"user-1","tenant":"tenant-1","jti":"mfa-bad","iss":"rag-platform","aud":"rag-api","exp":` +
		formatInt64(now.Add(5*time.Minute).Unix()) + `,"iat":` + formatInt64(now.Unix()) + `,"iat_ns":` + formatInt64(now.Add(2*time.Second).UnixNano()) + `}`))
	badInput := header + "." + badPayload
	badToken := badInput + "." + encodeSegment(signer.sign("new", badInput))
	if _, err := signer.verifyMFAChallenge(badToken); err == nil {
		t.Fatal("mismatched iat_ns must be rejected")
	}
}

func formatInt64(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
