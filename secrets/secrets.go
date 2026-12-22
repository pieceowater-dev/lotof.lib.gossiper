// Package secrets hashes the short secrets the platform asks people to
// remember: a cashier's manager PIN, a bonus PIN, an employee's check-in
// phrase.
//
// Three services had grown their own copy of this, all three hashing with
// unsalted MD5. A 4-digit PIN has 10 000 candidates, so an MD5 column is
// readable in the time it takes to run the loop -- and the same PIN always
// produced the same digest, so one table covered every tenant at once.
// bcrypt fixes both: a per-secret salt, and a cost that makes each guess
// expensive rather than free.
//
// Hashes written before this still verify (IsLegacyHash), so callers can
// re-hash a secret the first time its owner proves they know it instead of
// forcing everyone to pick a new one.
//
// That MD5 branch is meant to end. Every accepted MD5 hash is counted
// (LegacyMD5Stats) and logged, so the services can tell when the last of
// them has been re-hashed, and a cutoff (SECRETS_MD5_CUTOFF, or
// SetLegacyMD5Cutoff) switches the branch off from a chosen day: after it an
// MD5 hash never verifies and its owner has to have the secret reset. With
// no cutoff set the old hashes keep working, so nobody is locked out by a
// library upgrade alone.
package secrets

import (
	"crypto/md5" // #nosec G501 -- only to verify hashes written before bcrypt
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math/big"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const hashCost = bcrypt.DefaultCost

// legacyHash matches the old unsalted MD5 digest: 32 hex characters. A
// bcrypt hash starts with "$2" and is 60 characters, so the two never
// collide.
var legacyHash = regexp.MustCompile(`^[0-9a-f]{32}$`)

var pinFormat = regexp.MustCompile(`^\d{4}$`)

// ValidatePINFormat ensures a PIN is exactly four digits.
func ValidatePINFormat(pin string) error {
	if !pinFormat.MatchString(pin) {
		return fmt.Errorf("PIN must be exactly 4 digits")
	}
	return nil
}

// HashPIN hashes a 4-digit PIN for storage.
func HashPIN(pin string) (string, error) {
	if err := ValidatePINFormat(pin); err != nil {
		return "", err
	}
	return Hash(pin)
}

// VerifyPIN reports whether pin matches hash, accepting both bcrypt and,
// until the cutoff, the legacy MD5 hashes.
func VerifyPIN(pin string, hash string) bool {
	if err := ValidatePINFormat(pin); err != nil {
		return false
	}
	return Verify(pin, hash)
}

// GeneratePIN returns a random 4-digit PIN.
//
// crypto/rand, not math/rand: a PIN drawn from a predictable stream is
// guessable without touching its hash at all.
func GeneratePIN() string {
	n, err := rand.Int(rand.Reader, big.NewInt(10000))
	if err != nil {
		// crypto/rand does not fail in practice; if the platform's entropy
		// source is broken, refusing loudly beats handing out a predictable
		// PIN that looks fine.
		panic(fmt.Sprintf("crypto/rand unavailable: %v", err))
	}
	return fmt.Sprintf("%04d", n.Int64())
}

// Hash hashes any short secret (a phrase, a code) for storage.
func Hash(secret string) (string, error) {
	if secret == "" {
		return "", fmt.Errorf("secret must not be empty")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(secret), hashCost)
	if err != nil {
		return "", fmt.Errorf("hash secret: %w", err)
	}
	return string(hash), nil
}

// Verify reports whether secret matches hash, accepting both bcrypt and,
// until the cutoff (see LegacyMD5Cutoff), the legacy MD5 hashes.
func Verify(secret string, hash string) bool {
	if secret == "" || hash == "" {
		return false
	}
	if IsLegacyHash(hash) {
		return verifyLegacy(secret, hash)
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(secret)) == nil
}

// LegacyMD5CutoffEnv names the environment variable holding the cutoff: a day
// ("2027-03-01", midnight UTC) or an RFC 3339 time. From that moment an MD5
// hash no longer verifies. Empty means no cutoff.
const LegacyMD5CutoffEnv = "SECRETS_MD5_CUTOFF"

var (
	legacyAccepted atomic.Uint64
	legacyRefused  atomic.Uint64
	cutoffOverride atomic.Pointer[time.Time]
	now            = time.Now
)

// LegacyStats counts MD5 hashes met by Verify since the process started.
type LegacyStats struct {
	// Accepted is how many matched (each one should have been re-hashed by
	// the caller right after).
	Accepted uint64
	// Refused is how many were refused because the cutoff had passed,
	// whether or not the secret was right.
	Refused uint64
}

// LegacyMD5Stats returns the counters behind the MD5 branch, for a service's
// metrics or a periodic log line.
func LegacyMD5Stats() LegacyStats {
	return LegacyStats{Accepted: legacyAccepted.Load(), Refused: legacyRefused.Load()}
}

// SetLegacyMD5Cutoff sets the cutoff in code, taking precedence over
// SECRETS_MD5_CUTOFF. The zero time clears it (the variable applies again).
func SetLegacyMD5Cutoff(t time.Time) {
	if t.IsZero() {
		cutoffOverride.Store(nil)
		return
	}
	cutoffOverride.Store(&t)
}

// LegacyMD5Cutoff is the moment MD5 hashes stop verifying, and whether one is
// set. An unreadable SECRETS_MD5_CUTOFF is logged and treated as unset: a
// typo must not lock everybody with an old PIN out at once.
func LegacyMD5Cutoff() (time.Time, bool) {
	if t := cutoffOverride.Load(); t != nil {
		return *t, true
	}
	raw := strings.TrimSpace(os.Getenv(LegacyMD5CutoffEnv))
	if raw == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.DateOnly, raw); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, true
	}
	slog.Error("secrets: "+LegacyMD5CutoffEnv+" is not a date (2027-03-01) or an RFC 3339 time; MD5 hashes are still accepted",
		slog.String("value", raw))
	return time.Time{}, false
}

func verifyLegacy(secret, hash string) bool {
	if cutoff, ok := LegacyMD5Cutoff(); ok && !now().Before(cutoff) {
		refused := legacyRefused.Add(1)
		slog.Warn("secrets: an MD5 hash was refused, the cutoff has passed; the secret has to be reset",
			slog.Time("cutoff", cutoff), slog.Uint64("refused_total", refused))
		return false
	}
	// #nosec G401 -- verifying a hash written before bcrypt; a
	// successful verification lets the caller re-hash it.
	sum := md5.Sum([]byte(secret))
	if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(hash)) != 1 {
		return false
	}
	accepted := legacyAccepted.Add(1)
	slog.Warn("secrets: a secret still stored as unsalted MD5 was accepted; the caller should re-hash it now",
		slog.Uint64("accepted_total", accepted))
	return true
}

// IsLegacyHash reports whether this hash still uses the old MD5 scheme, so
// the caller can re-hash it after a successful verification.
func IsLegacyHash(hash string) bool {
	return legacyHash.MatchString(hash)
}
