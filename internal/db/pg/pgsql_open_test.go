package pg

import (
	"os"
	"strings"
	"testing"
)

func TestOpenPostgres_ReturnsTheErrorInsteadOfExiting(t *testing.T) {
	p, err := OpenPostgres("host=127.0.0.1 port=1 user=nobody dbname=nothing sslmode=disable connect_timeout=2", false, nil)
	if err == nil || p != nil {
		t.Fatalf("an unreachable database must be an error, got %v, %v", p, err)
	}
	if !strings.Contains(err.Error(), "PostgreSQL") {
		t.Fatalf("the error must say what failed, got %v", err)
	}
}

func TestOpenPostgres_ConnectsPG(t *testing.T) {
	dsn := os.Getenv("GOSSIPER_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("GOSSIPER_TEST_PG_DSN is not set")
	}
	p, err := OpenPostgres(dsn, true, nil)
	if err != nil {
		t.Fatalf("OpenPostgres: %v", err)
	}
	sqlDB, err := p.GetDB().DB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sqlDB.Close() }()
	var one int
	if err := p.GetDB().Raw("SELECT 1").Scan(&one).Error; err != nil || one != 1 {
		t.Fatalf("query through the opened pool: %v %d", err, one)
	}
}
