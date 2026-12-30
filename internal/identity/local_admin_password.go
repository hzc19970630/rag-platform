package identity

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"golang.org/x/crypto/argon2"
)

const (
	// OWASP Password Storage Cheat Sheet parameters for Argon2id.
	argon2MemoryKiB uint32 = 64 * 1024
	argon2Time      uint32 = 3
	argon2Threads   uint8  = 4
	argon2SaltLen          = 16
	argon2KeyLen    uint32 = 32

	defaultLocalPasswordMinLength = 12
	maxLocalPasswordBytes         = 128
	defaultGeneratedPasswordLen   = 20

	// Cap simultaneous 64 MiB Argon2id derivations (peak ~256 MiB) to prevent
	// memory-exhaustion OOM DoS under concurrent local-admin login floods.
	maxArgon2Concurrency = 4

	// Pre-encoded valid Argon2id PHC string (m=65536, t=3, p=4, 16-byte salt,
	// 32-byte zero digest) used to equalize response timing on unknown emails
	// without cold-start double-derivation.
	dummyLocalAdminHash = "$argon2id$v=19$m=65536,t=3,p=4$MDEyMzQ1Njc4OWFiY2RlZg$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
)

var argon2Sem = make(chan struct{}, maxArgon2Concurrency)

func acquireArgon2Slot(ctx context.Context) (func(), error) {
	if ctx == nil {
		argon2Sem <- struct{}{}
		return func() { <-argon2Sem }, nil
	}
	select {
	case argon2Sem <- struct{}{}:
		return func() { <-argon2Sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func getDummyLocalAdminHash() string {
	return dummyLocalAdminHash
}

// HashLocalPassword encodes password as a PHC Argon2id string using a fresh
// 16-byte random salt.
func HashLocalPassword(password string) (string, error) {
	return hashLocalPasswordContext(context.Background(), password)
}

func hashLocalPasswordContext(ctx context.Context, password string) (string, error) {
	if len(password) == 0 || len(password) > maxLocalPasswordBytes {
		return "", apperror.Invalidf("password length is out of bounds")
	}
	salt := make([]byte, argon2SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate password salt: %w", err)
	}
	release, err := acquireArgon2Slot(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	key := argon2.IDKey([]byte(password), salt, argon2Time, argon2MemoryKiB, argon2Threads, argon2KeyLen)
	return formatArgon2idPHC(argon2MemoryKiB, argon2Time, argon2Threads, salt, key), nil
}

func formatArgon2idPHC(memoryKiB, timeCost uint32, threads uint8, salt, key []byte) string {
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version,
		memoryKiB,
		timeCost,
		threads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key),
	)
}

// VerifyPasswordHash checks password against a PHC Argon2id hash in constant
// time while bounding parsed cost parameters against corrupted inputs.
func VerifyPasswordHash(encoded, password string) bool {
	ok, _ := verifyPasswordHashContext(context.Background(), encoded, password)
	return ok
}

func verifyPasswordHashContext(ctx context.Context, encoded, password string) (bool, error) {
	if encoded == "" || password == "" || len(password) > maxLocalPasswordBytes {
		return false, nil
	}
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return false, nil
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return false, nil
	}
	var mem, timeCost, threads uint64
	for _, field := range strings.Split(parts[3], ",") {
		k, v, ok := strings.Cut(field, "=")
		if !ok {
			return false, nil
		}
		parsed, err := strconv.ParseUint(v, 10, 32)
		if err != nil {
			return false, nil
		}
		switch k {
		case "m":
			mem = parsed
		case "t":
			timeCost = parsed
		case "p":
			threads = parsed
		default:
			return false, nil
		}
	}
	if mem < 8*1024 || mem > 256*1024 || timeCost < 1 || timeCost > 10 || threads < 1 || threads > 16 {
		return false, nil
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) < 8 || len(salt) > 64 {
		return false, nil
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(expected) < 16 || len(expected) > 64 {
		return false, nil
	}
	release, err := acquireArgon2Slot(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	derived := argon2.IDKey([]byte(password), salt, uint32(timeCost), uint32(mem), uint8(threads), uint32(len(expected)))
	return subtle.ConstantTimeCompare(derived, expected) == 1, nil
}

// ValidateLocalPassword enforces B25 password strength rules in a single O(n)
// scan: minimum length (at least 12), maximum 128 bytes, no control chars, and
// at least 3 of 4 character classes (upper, lower, digit, symbol).
func ValidateLocalPassword(password string, minLength int) error {
	if minLength < defaultLocalPasswordMinLength {
		minLength = defaultLocalPasswordMinLength
	}
	if len(password) > maxLocalPasswordBytes {
		return apperror.Invalidf("password must be at most %d bytes", maxLocalPasswordBytes)
	}
	if utf8.RuneCountInString(password) < minLength {
		return apperror.Invalidf("password must be at least %d characters", minLength)
	}
	var hasUpper, hasLower, hasDigit, hasSymbol bool
	for _, r := range password {
		if unicode.IsControl(r) {
			return apperror.Invalidf("password must not contain control characters")
		}
		switch {
		case unicode.IsUpper(r):
			hasUpper = true
		case unicode.IsLower(r):
			hasLower = true
		case unicode.IsDigit(r):
			hasDigit = true
		case unicode.IsPunct(r) || unicode.IsSymbol(r):
			hasSymbol = true
		}
	}
	classes := 0
	for _, ok := range []bool{hasUpper, hasLower, hasDigit, hasSymbol} {
		if ok {
			classes++
		}
	}
	if classes < 3 {
		return apperror.Invalidf("password must include at least three of uppercase, lowercase, digits, and symbols")
	}
	return nil
}

// GenerateLocalPassword produces an unbiased random password guaranteed to
// satisfy all four character classes.
func GenerateLocalPassword(length int) (string, error) {
	if length < defaultGeneratedPasswordLen {
		length = defaultGeneratedPasswordLen
	}
	if length > maxLocalPasswordBytes {
		length = maxLocalPasswordBytes
	}
	const (
		upper  = "ABCDEFGHJKLMNPQRSTUVWXYZ"
		lower  = "abcdefghijkmnopqrstuvwxyz"
		digits = "23456789"
		symbol = "!@#$%^&*-_=+"
	)
	all := upper + lower + digits + symbol
	buf := make([]byte, length)
	required := []string{upper, lower, digits, symbol}
	for i, charset := range required {
		ch, err := randomByteFrom(charset)
		if err != nil {
			return "", err
		}
		buf[i] = ch
	}
	for i := len(required); i < length; i++ {
		ch, err := randomByteFrom(all)
		if err != nil {
			return "", err
		}
		buf[i] = ch
	}
	// Fisher-Yates shuffle using crypto/rand.
	for i := length - 1; i > 0; i-- {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(i+1)))
		if err != nil {
			return "", fmt.Errorf("shuffle generated password: %w", err)
		}
		j := int(n.Int64())
		buf[i], buf[j] = buf[j], buf[i]
	}
	return string(buf), nil
}

func randomByteFrom(charset string) (byte, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(int64(len(charset))))
	if err != nil {
		return 0, fmt.Errorf("generate random character: %w", err)
	}
	return charset[n.Int64()], nil
}
