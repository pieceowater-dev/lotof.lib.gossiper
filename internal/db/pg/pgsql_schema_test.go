package pg

import (
	"context"
	"errors"
	"os"
	"testing"

	"gorm.io/gorm"
)

// These tests need a real Postgres; they run only when
// GOSSIPER_TEST_PG_DSN points at one (a throwaway container is enough):
//
//	docker run -d -e POSTGRES_PASSWORD=test -p 55432:5432 postgres:17-alpine
//	GOSSIPER_TEST_PG_DSN="host=127.0.0.1 port=55432 user=postgres password=test dbname=postgres sslmode=disable" go test ./internal/db/pg/
func newSingleConnPostgres(t *testing.T) *Postgres {
	t.Helper()
	dsn := os.Getenv("GOSSIPER_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("GOSSIPER_TEST_PG_DSN is not set")
	}
	p := NewPostgres(dsn, false, []any{})
	sqlDB, err := p.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	// One connection, so every call below gets the same physical connection
	// back from the pool and a leaked search_path would show.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })

	if err := p.db.Exec(`CREATE SCHEMA IF NOT EXISTS "tenant_leak_test"`).Error; err != nil {
		t.Fatal(err)
	}
	return p
}

func currentSearchPath(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var path string
	if err := db.Raw("SHOW search_path").Scan(&path).Error; err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWithSchemaDoesNotLeakSearchPath(t *testing.T) {
	p := newSingleConnPostgres(t)
	ctx := context.Background()
	before := currentSearchPath(t, p.db)

	var inside string
	if err := p.WithSchema(ctx, "tenant_leak_test", func(tx *gorm.DB) error {
		inside = currentSearchPath(t, tx)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if inside != `"tenant_leak_test"` && inside != "tenant_leak_test" {
		t.Fatalf("inside WithSchema search_path = %q", inside)
	}
	if after := currentSearchPath(t, p.db); after != before {
		t.Fatalf("search_path after WithSchema = %q, want %q", after, before)
	}

	// A rolled-back transaction must not leave it either.
	_ = p.WithSchema(ctx, "tenant_leak_test", func(tx *gorm.DB) error {
		return errors.New("roll back")
	})
	if after := currentSearchPath(t, p.db); after != before {
		t.Fatalf("search_path after a rolled-back WithSchema = %q, want %q", after, before)
	}
}

func TestWithSchemaReadOnlyDoesNotLeakSearchPath(t *testing.T) {
	p := newSingleConnPostgres(t)
	before := currentSearchPath(t, p.db)

	var inside string
	if err := p.WithSchemaReadOnly(context.Background(), "tenant_leak_test", func(tx *gorm.DB) error {
		inside = currentSearchPath(t, tx)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if inside != `"tenant_leak_test"` && inside != "tenant_leak_test" {
		t.Fatalf("inside WithSchemaReadOnly search_path = %q", inside)
	}
	if after := currentSearchPath(t, p.db); after != before {
		t.Fatalf("search_path after WithSchemaReadOnly = %q, want %q", after, before)
	}

	// Neither a failing fn nor a request cancelled half-way may skip the reset.
	ctx, cancel := context.WithCancel(context.Background())
	_ = p.WithSchemaReadOnly(ctx, "tenant_leak_test", func(tx *gorm.DB) error {
		cancel()
		return errors.New("failed")
	})
	if after := currentSearchPath(t, p.db); after != before {
		t.Fatalf("search_path after a failed WithSchemaReadOnly = %q, want %q", after, before)
	}
}
