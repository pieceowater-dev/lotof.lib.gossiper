package secrets

import (
	"crypto/md5"
	"encoding/hex"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestHashPIN_IsSaltedAndVerifies(t *testing.T) {
	hash, err := HashPIN("1234")
	if err != nil {
		t.Fatalf("HashPIN: %v", err)
	}
	if !strings.HasPrefix(hash, "$2") {
		t.Fatalf("expected a bcrypt hash, got %q", hash)
	}
	if strings.Contains(hash, "1234") {
		t.Fatal("the PIN itself must not appear in its hash")
	}
	if !VerifyPIN("1234", hash) {
		t.Fatal("the PIN must verify against its own hash")
	}
	if VerifyPIN("4321", hash) {
		t.Fatal("a different PIN must not verify")
	}

	// Salted: the same PIN hashed twice gives two different hashes, so one
	// precomputed table cannot unlock every PIN in the database.
	second, err := HashPIN("1234")
	if err != nil {
		t.Fatalf("HashPIN: %v", err)
	}
	if hash == second {
		t.Fatal("two hashes of the same PIN are identical -- no salt")
	}
	if !VerifyPIN("1234", second) {
		t.Fatal("the second hash must verify too")
	}
}

// PINs hashed before the bcrypt change are unsalted MD5. They keep working;
// the caller re-hashes them once their owner proves they know the PIN.
func TestVerifyPIN_AcceptsLegacyMD5AndFlagsIt(t *testing.T) {
	sum := md5.Sum([]byte("4321"))
	legacy := hex.EncodeToString(sum[:])

	if !IsLegacyHash(legacy) {
		t.Fatal("an MD5 digest must be recognised as legacy")
	}
	if !VerifyPIN("4321", legacy) {
		t.Fatal("a legacy PIN must still verify")
	}
	if VerifyPIN("1234", legacy) {
		t.Fatal("a wrong PIN must not verify against a legacy hash")
	}

	fresh, err := HashPIN("4321")
	if err != nil {
		t.Fatalf("HashPIN: %v", err)
	}
	if IsLegacyHash(fresh) {
		t.Fatal("a bcrypt hash must not be mistaken for a legacy one")
	}
}

func TestVerifyPIN_RejectsJunk(t *testing.T) {
	hash, err := HashPIN("1234")
	if err != nil {
		t.Fatalf("HashPIN: %v", err)
	}
	for name, pin := range map[string]string{
		"empty":       "",
		"too short":   "123",
		"too long":    "12345",
		"letters":     "12a4",
		"with spaces": " 123",
	} {
		t.Run(name, func(t *testing.T) {
			if VerifyPIN(pin, hash) {
				t.Fatalf("%q must not verify", pin)
			}
			if _, err := HashPIN(pin); err == nil {
				t.Fatalf("%q must not be hashable", pin)
			}
		})
	}
	if VerifyPIN("1234", "") {
		t.Fatal("an empty stored hash must never verify")
	}
	if VerifyPIN("1234", "not-a-hash") {
		t.Fatal("a malformed stored hash must never verify")
	}
}

func TestGeneratePIN(t *testing.T) {
	format := regexp.MustCompile(`^\d{4}$`)
	seen := map[string]int{}

	for i := 0; i < 200; i++ {
		pin := GeneratePIN()
		if !format.MatchString(pin) {
			t.Fatalf("generated %q, which is not four digits", pin)
		}
		if err := ValidatePINFormat(pin); err != nil {
			t.Fatalf("generated %q, which its own validator rejects: %v", pin, err)
		}
		seen[pin]++
	}

	// Not a randomness test -- just a guard against a constant or a counter.
	if len(seen) < 100 {
		t.Fatalf("200 generated PINs produced only %d distinct values", len(seen))
	}
}

// A check-in phrase is longer than a PIN but was hashed the same weak way.
func TestHashAndVerifyPhrase(t *testing.T) {
	hash, err := Hash("сегодня понедельник")
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	if !Verify("сегодня понедельник", hash) {
		t.Fatal("the phrase must verify against its own hash")
	}
	if Verify("сегодня вторник", hash) {
		t.Fatal("a different phrase must not verify")
	}
	if _, err := Hash(""); err == nil {
		t.Fatal("an empty secret must not be hashable")
	}
	if Verify("", hash) || Verify("сегодня понедельник", "") {
		t.Fatal("empty input must never verify")
	}

	sum := md5.Sum([]byte("сегодня понедельник"))
	legacy := hex.EncodeToString(sum[:])
	if !IsLegacyHash(legacy) || !Verify("сегодня понедельник", legacy) {
		t.Fatal("a legacy phrase hash must still verify")
	}
}

func legacyOf(secret string) string {
	sum := md5.Sum([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func resetCutoff(t *testing.T) {
	t.Helper()
	t.Setenv(LegacyMD5CutoffEnv, "")
	SetLegacyMD5Cutoff(time.Time{})
	t.Cleanup(func() { SetLegacyMD5Cutoff(time.Time{}) })
}

// Without a cutoff an MD5 hash keeps verifying (nobody is locked out by an upgrade) and every match is counted, so a
// service can see when the last one has been re-hashed.
func TestLegacyMD5_CountedUntilCutoff(t *testing.T) {
	resetCutoff(t)
	before := LegacyMD5Stats()
	if !VerifyPIN("4321", legacyOf("4321")) {
		t.Fatal("without a cutoff a legacy PIN must verify")
	}
	if VerifyPIN("1234", legacyOf("4321")) {
		t.Fatal("a wrong PIN must not verify")
	}
	after := LegacyMD5Stats()
	if after.Accepted != before.Accepted+1 || after.Refused != before.Refused {
		t.Fatalf("one accepted legacy hash expected, got %+v -> %+v", before, after)
	}
}

func TestLegacyMD5_CutoffRefuses(t *testing.T) {
	resetCutoff(t)
	SetLegacyMD5Cutoff(time.Now().Add(time.Hour))
	if !Verify("phrase", legacyOf("phrase")) {
		t.Fatal("before the cutoff a legacy hash must still verify")
	}

	SetLegacyMD5Cutoff(time.Now().Add(-time.Minute))
	before := LegacyMD5Stats()
	if Verify("phrase", legacyOf("phrase")) {
		t.Fatal("after the cutoff a legacy hash must never verify, even with the right secret")
	}
	if got := LegacyMD5Stats(); got.Refused != before.Refused+1 || got.Accepted != before.Accepted {
		t.Fatalf("one refused legacy hash expected, got %+v -> %+v", before, got)
	}

	// bcrypt hashes are not affected by the cutoff
	fresh, err := Hash("phrase")
	if err != nil {
		t.Fatal(err)
	}
	if !Verify("phrase", fresh) {
		t.Fatal("the cutoff must not touch bcrypt hashes")
	}

	SetLegacyMD5Cutoff(time.Time{})
	if !Verify("phrase", legacyOf("phrase")) {
		t.Fatal("clearing the cutoff must accept legacy hashes again")
	}
}

func TestLegacyMD5_CutoffFromEnvironment(t *testing.T) {
	resetCutoff(t)
	t.Setenv(LegacyMD5CutoffEnv, "2020-01-01")
	if c, ok := LegacyMD5Cutoff(); !ok || !c.Equal(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("a day must be read as midnight UTC, got %v %v", c, ok)
	}
	if VerifyPIN("4321", legacyOf("4321")) {
		t.Fatal("a past cutoff from the environment must refuse legacy hashes")
	}

	t.Setenv(LegacyMD5CutoffEnv, "2999-01-01T00:00:00Z")
	if !VerifyPIN("4321", legacyOf("4321")) {
		t.Fatal("a future cutoff must still accept legacy hashes")
	}

	// a typo must not lock everybody out
	t.Setenv(LegacyMD5CutoffEnv, "01.03.2027")
	if _, ok := LegacyMD5Cutoff(); ok {
		t.Fatal("an unreadable cutoff must count as unset")
	}
	if !VerifyPIN("4321", legacyOf("4321")) {
		t.Fatal("an unreadable cutoff must keep accepting legacy hashes")
	}

	// the code setting wins over the environment
	SetLegacyMD5Cutoff(time.Now().Add(-time.Hour))
	t.Setenv(LegacyMD5CutoffEnv, "2999-01-01")
	if VerifyPIN("4321", legacyOf("4321")) {
		t.Fatal("SetLegacyMD5Cutoff must take precedence over the environment")
	}
}
