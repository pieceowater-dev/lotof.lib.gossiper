package tenant

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/pieceowater-dev/lotof.lib.gossiper/v2/internal/generic"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const testSecret = "01234567890123456789012345678901" // 32 bytes

func TestNewTenantManager(t *testing.T) {
	t.Run("valid 32-byte secret succeeds", func(t *testing.T) {
		mgr, err := NewTenantManager(nil, testSecret)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if mgr == nil {
			t.Fatal("expected non-nil manager")
		}
	})

	t.Run("short secret rejected", func(t *testing.T) {
		_, err := NewTenantManager(nil, "short")
		if err == nil {
			t.Error("expected error for short secret, got nil")
		}
	})

	t.Run("long secret rejected", func(t *testing.T) {
		_, err := NewTenantManager(nil, strings.Repeat("x", 33))
		if err == nil {
			t.Error("expected error for long secret, got nil")
		}
	})

	t.Run("empty secret rejected", func(t *testing.T) {
		_, err := NewTenantManager(nil, "")
		if err == nil {
			t.Error("expected error for empty secret, got nil")
		}
	})
}

func TestManager_EncryptTenant(t *testing.T) {
	mgr, err := NewTenantManager(nil, testSecret)
	if err != nil {
		t.Fatalf("unexpected error creating manager: %v", err)
	}
	encrypted, err := mgr.EncryptTenant(tenant{database: "acme", username: "acme_user", password: "s3cr3t"})
	if err != nil {
		t.Fatalf("EncryptTenant unexpected error: %v", err)
	}
	plain, err := generic.DecryptAES256(testSecret, encrypted)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if plain != "acme_user:s3cr3t" {
		t.Fatalf("EncryptTenant must encrypt username:password, got %q", plain)
	}
}

func TestEnsureSchema_InvalidNamespaceFailsBeforeTheDatabase(t *testing.T) {
	// A nil handle would panic if reached: the name is checked first.
	for _, ns := range []string{"", "bad; DROP TABLE users; --", "1abc", "a-b", "a b", `a"b`} {
		if err := EnsureSchema(context.Background(), nil, ns); err == nil || !strings.Contains(err.Error(), "invalid tenant schema name") {
			t.Errorf("namespace %q must be refused as a name, got %v", ns, err)
		}
	}
}

func TestEnsureSchema_NilDatabase(t *testing.T) {
	if err := EnsureSchema(context.Background(), nil, "acme"); err == nil {
		t.Fatal("a valid name without a database must be an error, not a panic")
	}
}

func TestManager_SyncTenants_ReportsEveryFailure(t *testing.T) {
	mgr, _ := NewTenantManager(nil, testSecret)
	list := []EncryptedTenant{{Namespace: "bad name"}, {Namespace: "also-bad"}}
	err := mgr.SyncTenants(&list)
	if err == nil || !strings.Contains(err.Error(), "bad name") || !strings.Contains(err.Error(), "also-bad") {
		t.Fatalf("every failed tenant must be reported, got %v", err)
	}
	if err := mgr.SyncTenants(nil); err != nil {
		t.Fatalf("nil list is a no-op, got %v", err)
	}
}

// The tests below need a real Postgres; they run only when
// GOSSIPER_TEST_PG_DSN points at one (a throwaway database is enough), as a
// URL: postgres://user:password@127.0.0.1:55432/dbname?sslmode=disable

func openTestDB(t *testing.T, dsn string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

func randomSuffix(t *testing.T) string {
	t.Helper()
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func schemaExists(t *testing.T, db *gorm.DB, name string) bool {
	t.Helper()
	var exists bool
	if err := db.Raw("SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = ?)", name).Scan(&exists).Error; err != nil {
		t.Fatal(err)
	}
	return exists
}

func roleCount(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var n int64
	if err := db.Raw("SELECT count(*) FROM pg_roles").Scan(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSyncTenants_CreatesTheSchemaOnlyPG(t *testing.T) {
	dsn := os.Getenv("GOSSIPER_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("GOSSIPER_TEST_PG_DSN is not set")
	}
	db := openTestDB(t, dsn)
	schema := "gossiper_tenant_" + randomSuffix(t)
	t.Cleanup(func() { db.Exec(`DROP SCHEMA IF EXISTS "` + schema + `" CASCADE`) })

	mgr, err := NewTenantManager(db, testSecret)
	if err != nil {
		t.Fatal(err)
	}
	rolesBefore := roleCount(t, db)
	// Credentials that do not even decrypt: they are not read any more.
	list := []EncryptedTenant{{Namespace: schema, Credentials: "not-valid-base64!!!"}}
	if err := mgr.SyncTenants(&list); err != nil {
		t.Fatalf("SyncTenants: %v", err)
	}
	if !schemaExists(t, db, schema) {
		t.Fatal("the schema must be created")
	}
	if got := roleCount(t, db); got != rolesBefore {
		t.Fatalf("no role may be created, roles went from %d to %d", rolesBefore, got)
	}
	// Running it again is a no-op.
	if err := mgr.SyncTenants(&list); err != nil {
		t.Fatalf("second SyncTenants: %v", err)
	}
}

func TestEnsureSchema_ExistingSchemaNeedsNoPrivilegesPG(t *testing.T) {
	dsn := os.Getenv("GOSSIPER_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("GOSSIPER_TEST_PG_DSN is not set")
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Skip("GOSSIPER_TEST_PG_DSN is not a URL; this test builds a second DSN from it")
	}
	admin := openTestDB(t, dsn)

	suffix := randomSuffix(t)
	schema := "gossiper_tenant_" + suffix
	role := "gossiper_norole_" + suffix
	password := "pw_" + randomSuffix(t)
	if err := admin.Exec(`CREATE SCHEMA "` + schema + `"`).Error; err != nil {
		t.Fatal(err)
	}
	if err := admin.Exec(`CREATE ROLE "` + role + `" LOGIN PASSWORD '` + password + `' NOCREATEROLE NOCREATEDB`).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		admin.Exec(`DROP SCHEMA IF EXISTS "` + schema + `" CASCADE`)
		admin.Exec(`DROP ROLE IF EXISTS "` + role + `"`)
	})
	u.User = url.UserPassword(role, password)
	limited := openTestDB(t, u.String())

	if err := EnsureSchema(context.Background(), limited, schema); err != nil {
		t.Fatalf("an existing schema must need no privileges, got %v", err)
	}

	// A new role has no CREATE on the database unless someone granted it to
	// PUBLIC; only then is the second half meaningful.
	var canCreate bool
	if err := admin.Raw("SELECT has_database_privilege(?, current_database(), 'CREATE')", role).Scan(&canCreate).Error; err != nil {
		t.Fatal(err)
	}
	if canCreate {
		t.Skip("PUBLIC may create schemas in this database; the refusal half cannot be checked")
	}
	missing := "gossiper_tenant_missing_" + suffix
	if err := EnsureSchema(context.Background(), limited, missing); err == nil {
		admin.Exec(`DROP SCHEMA IF EXISTS "` + missing + `" CASCADE`)
		t.Fatal("creating a missing schema without CREATE on the database must fail")
	}
}
