package cryptoagile

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/emmansun/gmsm/sm2"
	"github.com/emmansun/gmsm/sm4"
	"github.com/emmansun/gmsm/smx509"
)

// TestGMT0004SM3StandardVectors verifies official GM/T 0004-2012 Appendix A
// SM3 cryptographic hash test vectors.
func TestGMT0004SM3StandardVectors(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want string
	}{
		{
			name: "GMT-0004-A.1-abc",
			in:   []byte("abc"),
			want: "66c7f0f462eeedd9d1f2d46bdc10e4e24167c4875cf2f7a2297da02b8f4ba8e0",
		},
		{
			name: "GMT-0004-A.2-64byte-abcd",
			in:   []byte(strings.Repeat("abcd", 16)),
			want: "debe9ff92275b8a138604889c18e5a4d6fdb70e5387e5765293dcba39c0c5732",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DigestHex(ProfileSM, tc.in); got != tc.want {
				t.Fatalf("SM3(%q) = %s, want %s", tc.name, got, tc.want)
			}
			// Streaming O(n) hash interface must match DigestHex byte-for-byte.
			h := NewHash(ProfileSM)
			for i := 0; i < len(tc.in); i++ {
				_, _ = h.Write(tc.in[i : i+1])
			}
			if got := hex.EncodeToString(h.Sum(nil)); got != tc.want {
				t.Fatalf("streaming SM3(%q) = %s, want %s", tc.name, got, tc.want)
			}
		})
	}
}

// TestGMT0002SM4StandardVectors verifies official GM/T 0002-2012 Appendix A
// SM4 block cipher vectors (single block + 1,000,000 iterative rounds) and
// SM4-GCM authenticated encryption tamper resistance.
func TestGMT0002SM4StandardVectors(t *testing.T) {
	key, _ := hex.DecodeString("0123456789abcdeffedcba9876543210")
	plain, _ := hex.DecodeString("0123456789abcdeffedcba9876543210")
	wantOnce, _ := hex.DecodeString("681edf34d206965e86b3e94f536e4246")
	wantMillion, _ := hex.DecodeString("595298c7c6fd271f0402f804c33d3f66")

	block, err := sm4.NewCipher(key)
	if err != nil {
		t.Fatalf("sm4.NewCipher: %v", err)
	}
	buf := append([]byte(nil), plain...)
	block.Encrypt(buf, buf)
	if !bytes.Equal(buf, wantOnce) {
		t.Fatalf("SM4 single round = %x, want %x", buf, wantOnce)
	}
	dec := make([]byte, len(buf))
	block.Decrypt(dec, buf)
	if !bytes.Equal(dec, plain) {
		t.Fatalf("SM4 decrypt = %x, want %x", dec, plain)
	}

	// GM/T 0002-2012 Example 2: 1,000,000 sequential encryptions.
	iter := append([]byte(nil), plain...)
	for i := 0; i < 1_000_000; i++ {
		block.Encrypt(iter, iter)
	}
	if !bytes.Equal(iter, wantMillion) {
		t.Fatalf("SM4 1M rounds = %x, want %x", iter, wantMillion)
	}

	// SM4-GCM AEAD round-trip + tamper rejection.
	aead, err := NewAEAD(ProfileSM, key)
	if err != nil {
		t.Fatalf("NewAEAD(sm): %v", err)
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		t.Fatalf("rand nonce: %v", err)
	}
	aad := []byte("tenant-a:doc-1")
	msg := []byte("GM/T 0002 SM4-GCM confidential payload")
	ct := aead.Seal(nil, nonce, msg, aad)
	got, err := aead.Open(nil, nonce, ct, aad)
	if err != nil || !bytes.Equal(got, msg) {
		t.Fatalf("SM4-GCM open failed: err=%v got=%q", err, got)
	}
	// Mutated AAD must fail authentication.
	if _, err := aead.Open(nil, nonce, ct, []byte("tenant-b:doc-1")); err == nil {
		t.Fatalf("expected SM4-GCM to reject mismatched AAD")
	}
	// Mutated ciphertext bit must fail authentication.
	bad := append([]byte(nil), ct...)
	bad[0] ^= 0x01
	if _, err := aead.Open(nil, nonce, bad, aad); err == nil {
		t.Fatalf("expected SM4-GCM to reject tampered ciphertext")
	}
}

// TestGMT0003SM2StandardVectors verifies GM/T 0003-2012 SM2 ZA computation,
// SM2-with-SM3 sign/verify, C1C3C2 encryption, key serialization, and zero
// private key leakage in parse errors.
func TestGMT0003SM2StandardVectors(t *testing.T) {
	if err := SelfTest(); err != nil {
		t.Fatalf("SelfTest failed: %v", err)
	}

	// GM/T 0009-2012 Appendix A (standard SM2 P-256 curve from GM/T 0003.5-2012):
	// Verify private->public derivation, ZA with default UID "1234567812345678",
	// e = SM3(ZA || "message digest"), and standard signature (r, s) verification.
	const (
		stdPrivHex = "3945208f7b2144b13f36e38ac6d39f95889393692860b51a42fb81ef4df7c5b8"
		stdPubHex  = "0409f9df311e5421a150dd7d161e4bc5c672179fad1833fc076bb08ff356f35020ccea490ce26775a52dc6ea718cc1aa600aed05fbf35e084a6632f6072da9ad13"
		wantZA     = "b2e14c5c79c6df5b85f4fe7ed8db7a262b9da7e07ccb0ea9f4747b8ccda8a4f3"
		wantE      = "f0b43e94ba45accaace692ed534382eb17e6ab5a19ce7b31f4486fdfc0d28640"
		stdSigHex  = "3046022100f5a03b0648d2c4630eeac513e1bb81a15944da3827d5b74143ac7eaceee720b3022100b1b6aa29df212fd8763182bc0d421ca1bb9038fd1f7f42d4840b69c485bbc1aa"
	)
	stdSigner, err := NewSM2Signer(SM2Config{KeyID: "gmt0009", PrivateKey: stdPrivHex, PublicKey: stdPubHex})
	if err != nil {
		t.Fatalf("NewSM2Signer GM/T 0009 vector: %v", err)
	}
	if stdSigner.PublicKeyHex() != stdPubHex {
		t.Fatalf("derived pubkey = %s, want %s", stdSigner.PublicKeyHex(), stdPubHex)
	}
	pub, err := ParseSM2PublicKey(stdPubHex)
	if err != nil {
		t.Fatalf("ParseSM2PublicKey standard vector: %v", err)
	}
	za, err := sm2.CalculateZA(pub, nil)
	if err != nil {
		t.Fatalf("CalculateZA: %v", err)
	}
	if got := hex.EncodeToString(za); got != wantZA {
		t.Fatalf("CalculateZA = %s, want %s", got, wantZA)
	}
	eHash, err := sm2.CalculateSM2Hash(pub, []byte("message digest"), nil)
	if err != nil {
		t.Fatalf("CalculateSM2Hash: %v", err)
	}
	if got := hex.EncodeToString(eHash); got != wantE {
		t.Fatalf("CalculateSM2Hash = %s, want %s", got, wantE)
	}
	if !stdSigner.VerifyHex([]byte("message digest"), stdSigHex, "gmt0009") {
		t.Fatalf("VerifyHex rejected official GM/T 0009 Appendix A signature vector")
	}

	// Full key generation, PEM/hex round-trip, signing, rotation verify, and encryption.
	priv, privHex, genPubHex, err := GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair: %v", err)
	}
	pkcs8, err := smx509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("MarshalPKCS8PrivateKey: %v", err)
	}
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}))
	pubPEM, err := FormatSM2PublicKeyPEM(&priv.PublicKey)
	if err != nil {
		t.Fatalf("FormatSM2PublicKeyPEM: %v", err)
	}

	// Secondary rotated key to verify O(1) multi-key verify lookup.
	_, oldPrivHex, oldPubHex, err := GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair old: %v", err)
	}
	oldSigner, err := NewSM2Signer(SM2Config{KeyID: "sm2-v1", PrivateKey: oldPrivHex})
	if err != nil {
		t.Fatalf("NewSM2Signer old: %v", err)
	}
	oldMsg := []byte("historical-audit-export-v1")
	oldSig, err := oldSigner.SignHex(oldMsg)
	if err != nil {
		t.Fatalf("old SignHex: %v", err)
	}

	signer, err := NewSM2Signer(SM2Config{
		KeyID:      "sm2-v2",
		PrivateKey: privPEM,
		PublicKey:  pubPEM,
		VerifyKeys: "sm2-v1=" + oldPubHex,
	})
	if err != nil {
		t.Fatalf("NewSM2Signer PEM: %v", err)
	}
	if signer.PublicKeyHex() != genPubHex {
		t.Fatalf("PublicKeyHex mismatch: got %s want %s", signer.PublicKeyHex(), genPubHex)
	}
	if !strings.HasPrefix(signer.PublicKeyFingerprint(), "sm3:") || len(signer.PublicKeyFingerprint()) != 36 {
		t.Fatalf("unexpected fingerprint: %q", signer.PublicKeyFingerprint())
	}

	payload := []byte("GM/T 0003 audit export non-repudiation payload")
	sigHex, err := signer.SignHex(payload)
	if err != nil {
		t.Fatalf("SignHex: %v", err)
	}
	if !signer.VerifyHex(payload, sigHex, "sm2-v2") {
		t.Fatalf("VerifyHex failed on valid signature")
	}
	if !signer.VerifyHex(payload, sigHex, "") {
		t.Fatalf("VerifyHex with empty kid should use active public key")
	}
	if signer.VerifyHex([]byte("tampered"), sigHex, "sm2-v2") {
		t.Fatalf("VerifyHex accepted tampered message")
	}
	if !signer.VerifyHex(oldMsg, oldSig, "sm2-v1") {
		t.Fatalf("VerifyHex failed to verify rotated historical key sm2-v1")
	}
	if signer.VerifyHex(oldMsg, oldSig, "sm2-unknown") {
		t.Fatalf("VerifyHex accepted unknown key id")
	}

	// SM2 C1C3C2 asymmetric DEK encapsulation round-trip.
	dek := make([]byte, 16)
	_, _ = rand.Read(dek)
	wrapped, err := signer.Encrypt(dek)
	if err != nil {
		t.Fatalf("SM2 Encrypt: %v", err)
	}
	unwrapped, err := signer.Decrypt(wrapped)
	if err != nil || !bytes.Equal(unwrapped, dek) {
		t.Fatalf("SM2 Decrypt failed: err=%v", err)
	}

	// Hex private key parsing must also succeed and match.
	hexSigner, err := NewSM2Signer(SM2Config{KeyID: "sm2-hex", PrivateKey: privHex})
	if err != nil || hexSigner.PublicKeyHex() != genPubHex {
		t.Fatalf("hex signer failed: err=%v", err)
	}

	// Zero secret leakage in error messages.
	sentinel := "SUPER_SECRET_SM2_PRIVATE_KEY_DO_NOT_ECHO_999"
	_, err = ParseSM2PrivateKey(sentinel)
	if err == nil {
		t.Fatalf("expected parse error for invalid private key")
	}
	if strings.Contains(err.Error(), sentinel) {
		t.Fatalf("ParseSM2PrivateKey error leaked secret material: %s", err.Error())
	}
}

func TestProfileHelpersAndKeyDerivation(t *testing.T) {
	if p, err := NormalizeProfile(""); err != nil || p != ProfileStandard {
		t.Fatalf("empty profile = (%q, %v), want standard", p, err)
	}
	if p, err := NormalizeProfile("SM"); err != nil || p != ProfileSM {
		t.Fatalf("SM profile = (%q, %v), want sm", p, err)
	}
	if _, err := NormalizeProfile("unknown"); err == nil {
		t.Fatalf("expected error for unknown profile")
	}
	if DigestAlgorithm(ProfileStandard) != DigestAlgSHA256 || DigestAlgorithm(ProfileSM) != DigestAlgSM3 {
		t.Fatalf("unexpected digest algorithm names")
	}
	if HMACAlgorithm(ProfileStandard) != HMACAlgSHA256 || HMACAlgorithm(ProfileSM) != HMACAlgSM3 {
		t.Fatalf("unexpected hmac algorithm names")
	}
	if AEADAlgorithm(ProfileStandard) != AEADAlgAES256GCM || AEADAlgorithm(ProfileSM) != AEADAlgSM4GCM {
		t.Fatalf("unexpected aead algorithm names")
	}
	if AEADKeySize(ProfileStandard) != 32 || AEADKeySize(ProfileSM) != 16 {
		t.Fatalf("unexpected aead key sizes")
	}

	raw32 := bytes.Repeat([]byte{0x42}, 32)
	k1, err := DeriveSM4Key(raw32)
	if err != nil || len(k1) != 16 {
		t.Fatalf("DeriveSM4Key(32B) failed: len=%d err=%v", len(k1), err)
	}
	k2, _ := DeriveSM4Key(raw32)
	if !bytes.Equal(k1, k2) {
		t.Fatalf("DeriveSM4Key must be deterministic")
	}
	if _, err := DeriveSM4Key([]byte("too-short")); err == nil {
		t.Fatalf("expected error for short sm4 key")
	}
	macStd := MACHex(ProfileStandard, []byte("k"), []byte("msg"))
	macSM := MACHex(ProfileSM, []byte("k"), []byte("msg"))
	if len(macStd) != 64 || len(macSM) != 64 || macStd == macSM {
		t.Fatalf("unexpected MAC digests: std=%s sm=%s", macStd, macSM)
	}

	// DefaultProfile lock-free getter/setter.
	SetDefaultProfile(ProfileSM)
	if DefaultProfile() != ProfileSM {
		t.Fatalf("DefaultProfile() = %q, want sm", DefaultProfile())
	}
	SetDefaultProfile(ProfileStandard)
	if DefaultProfile() != ProfileStandard {
		t.Fatalf("DefaultProfile() = %q, want standard", DefaultProfile())
	}

	// Standard AES-256-GCM AEAD + invalid key size guards.
	if _, err := NewAEAD(ProfileStandard, bytes.Repeat([]byte{0x01}, 32)); err != nil {
		t.Fatalf("NewAEAD(standard, 32B): %v", err)
	}
	if _, err := NewAEAD(ProfileStandard, bytes.Repeat([]byte{0x01}, 16)); err == nil {
		t.Fatalf("expected error for 16B key under standard AES-256-GCM")
	}
	if _, err := NewAEAD(ProfileSM, bytes.Repeat([]byte{0x01}, 32)); err == nil {
		t.Fatalf("expected error for 32B key under SM4-GCM")
	}
	if k16, err := DeriveSM4Key(bytes.Repeat([]byte{0x09}, 16)); err != nil || len(k16) != 16 {
		t.Fatalf("DeriveSM4Key(16B) failed: len=%d err=%v", len(k16), err)
	}
	if DigestHex(ProfileStandard, []byte("abc")) != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("unexpected standard SHA-256 digest")
	}
}

func TestSM2EdgeCasesAndNilSafety(t *testing.T) {
	// Empty config yields nil signer without error.
	if s, err := NewSM2Signer(SM2Config{}); err != nil || s != nil {
		t.Fatalf("empty SM2Config = (%v, %v), want (nil, nil)", s, err)
	}

	// Nil receiver methods stay safe.
	var nilSigner *SM2Signer
	if nilSigner.KeyID() != "" || nilSigner.CanSign() || nilSigner.CanEncrypt() ||
		nilSigner.PublicKeyHex() != "" || nilSigner.PublicKeyFingerprint() != "" ||
		nilSigner.VerifyHex([]byte("x"), "00", "") {
		t.Fatalf("nil SM2Signer returned unexpected non-zero values")
	}
	if _, err := nilSigner.SignHex([]byte("x")); err == nil {
		t.Fatalf("expected error signing with nil SM2Signer")
	}
	if _, err := nilSigner.Encrypt([]byte("x")); err == nil {
		t.Fatalf("expected error encrypting with nil SM2Signer")
	}
	if _, err := nilSigner.Decrypt([]byte("x")); err == nil {
		t.Fatalf("expected error decrypting with nil SM2Signer")
	}
	if FormatSM2PrivateKeyHex(nil) != "" || FormatSM2PublicKeyHex(nil) != "" || PublicKeyFingerprint(nil) != "" {
		t.Fatalf("nil formatters should return empty strings")
	}
	if _, err := FormatSM2PublicKeyPEM(nil); err == nil {
		t.Fatalf("expected error formatting nil pubkey PEM")
	}

	// Mismatched public/private keys must fail fast.
	_, priv1, pub1, err := GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair 1: %v", err)
	}
	_, _, pub2, err := GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair 2: %v", err)
	}
	if _, err := NewSM2Signer(SM2Config{PrivateKey: priv1, PublicKey: pub2}); err == nil {
		t.Fatalf("expected error for mismatched SM2 private/public key pair")
	}

	// Verify-only signer (public key without private key, 64-byte raw X||Y hex without 04 prefix).
	verifyOnly, err := NewSM2Signer(SM2Config{KeyID: "pub-only", PublicKey: pub1[2:]})
	if err != nil || verifyOnly.CanSign() || !verifyOnly.CanEncrypt() {
		t.Fatalf("verify-only signer unexpected state: err=%v", err)
	}
	if _, err := verifyOnly.SignHex([]byte("m")); err == nil {
		t.Fatalf("expected error signing with verify-only signer")
	}

	// Invalid VerifyKeys formats and duplicates must fail.
	if _, err := ParseSM2VerifyKeys("badentry"); err == nil {
		t.Fatalf("expected error for malformed verify key entry")
	}
	if _, err := ParseSM2VerifyKeys("k1=" + pub1 + ",k1=" + pub2); err == nil {
		t.Fatalf("expected error for duplicate verify key id")
	}
	if _, err := ParseSM2PublicKey(""); err == nil {
		t.Fatalf("expected error for empty public key")
	}
	if _, err := ParseSM2PrivateKey(""); err == nil {
		t.Fatalf("expected error for empty private key")
	}
	if _, err := ParseSM2PublicKey("-----BEGIN PUBLIC KEY-----\ninvalid\n-----END PUBLIC KEY-----"); err == nil {
		t.Fatalf("expected error for invalid PEM public key")
	}
	if _, err := ParseSM2PrivateKey("-----BEGIN PRIVATE KEY-----\ninvalid\n-----END PRIVATE KEY-----"); err == nil {
		t.Fatalf("expected error for invalid PEM private key")
	}
}

func TestSM2ConcurrentSignVerifyAndEncrypt(t *testing.T) {
	_, privHex, _, err := GenerateSM2KeyPair()
	if err != nil {
		t.Fatalf("GenerateSM2KeyPair: %v", err)
	}
	signer, err := NewSM2Signer(SM2Config{KeyID: "sm2-conc", PrivateKey: privHex})
	if err != nil {
		t.Fatalf("NewSM2Signer: %v", err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			msg := []byte("concurrent-gm-payload-" + string(rune('a'+id)))
			sig, err := signer.SignHex(msg)
			if err != nil {
				errs <- err
				return
			}
			if !signer.VerifyHex(msg, sig, "sm2-conc") {
				errs <- fmt.Errorf("verify failed for worker %d", id)
				return
			}
			ct, err := signer.Encrypt(msg)
			if err != nil {
				errs <- err
				return
			}
			pt, err := signer.Decrypt(ct)
			if err != nil {
				errs <- err
				return
			}
			if !bytes.Equal(pt, msg) {
				errs <- fmt.Errorf("plaintext mismatch for worker %d", id)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent SM2 operation failed: %v", err)
	}
}
