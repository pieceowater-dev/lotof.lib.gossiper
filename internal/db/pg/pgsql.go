package pg

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/pieceowater-dev/lotof.lib.gossiper/v2/internal/dbtx"
	"github.com/pieceowater-dev/lotof.lib.gossiper/v2/internal/generic"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type Postgres struct {
	db *gorm.DB
}

// NewPostgres opens the database like OpenPostgres, but stops the process
// (exit status 1, after logging the reason) when it cannot. Kept with this
// behavior for existing callers, which carry on with a nil handle when the
// constructor returns an error: dying here is what keeps them from a nil
// panic later. New code uses OpenPostgres and exits from main.
func NewPostgres(dsn string, enableLogs bool, autoMigrateEntities []any) *Postgres {
	p, err := OpenPostgres(dsn, enableLogs, autoMigrateEntities)
	if err != nil {
		slog.Error("postgres: cannot start, stopping the process", slog.Any("error", err))
		os.Exit(1)
	}
	return p
}

// OpenPostgres connects, pings and AutoMigrates autoMigrateEntities, and
// returns an error instead of stopping the process. With enableLogs every
// SQL statement is logged through slog (so the PII masking of the
// platform's log handler applies to the values in it).
func OpenPostgres(dsn string, enableLogs bool, autoMigrateEntities []any) (*Postgres, error) {
	var newLogger logger.Interface
	if enableLogs {
		newLogger = logger.New(
			slogWriter{},
			logger.Config{
				SlowThreshold:             200 * time.Millisecond,
				LogLevel:                  logger.Info,
				IgnoreRecordNotFoundError: true,
				Colorful:                  false,
			},
		)
	} else {
		newLogger = logger.Default.LogMode(logger.Silent)
	}

	// PreferSimpleProtocol disables server-side prepared statement caching.
	// This connection pool is shared across every tenant, and WithSchema
	// below repoints search_path per request on whatever connection gets
	// checked out — a cached prepared plan from one tenant's schema is
	// therefore not safe to reuse against another tenant's identically
	// named table, since Postgres binds a prepared plan's result type to
	// the specific relation OIDs seen at PREPARE time. Reusing it after
	// search_path changes underneath it raises "cached plan must not
	// change result type" (SQLSTATE 0A000). Simple protocol re-sends
	// literal SQL every time, so there's no stale plan to go stale.
	db, err := gorm.Open(postgres.New(postgres.Config{
		DSN:                  dsn,
		PreferSimpleProtocol: true,
	}), &gorm.Config{
		Logger: newLogger,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to connect to PostgreSQL: %w", err)
	}

	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("failed to get db instance: %w", err)
	}
	if err := sqlDB.Ping(); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("failed to ping PostgreSQL: %w", err)
	}
	sqlDB.SetMaxOpenConns(25)
	sqlDB.SetMaxIdleConns(10)
	sqlDB.SetConnMaxLifetime(5 * time.Minute)

	for _, entity := range autoMigrateEntities {
		if err := db.AutoMigrate(entity); err != nil {
			_ = sqlDB.Close()
			return nil, fmt.Errorf("failed to auto-migrate entity %T: %w", entity, err)
		}
	}

	return &Postgres{db: db}, nil
}

// slogWriter is GORM's log writer on top of the default slog logger.
type slogWriter struct{}

func (slogWriter) Printf(format string, args ...any) {
	slog.Info(strings.TrimSpace(fmt.Sprintf(format, args...)), slog.String("component", "gorm"))
}

// GetDB returns the GORM database instance
func (p *Postgres) GetDB() *gorm.DB {
	return p.db
}

// WithTransaction executes a function within a transaction
func (p *Postgres) WithTransaction(fn func(tx *gorm.DB) error) error {
	tx := p.db.Begin()
	if tx.Error != nil {
		return tx.Error
	}

	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}

	return tx.Commit().Error
}

// SeedData populates the database with dynamic initial data
func (p *Postgres) SeedData(data []any) error {
	value := reflect.ValueOf(data)

	for i := 0; i < value.Len(); i++ {
		item := value.Index(i).Interface()

		elemType := reflect.TypeOf(item)
		if elemType.Kind() != reflect.Ptr || elemType.Elem().Kind() != reflect.Struct {
			return fmt.Errorf("invalid data type, expected a pointer to a struct, got %T", item)
		}

		if err := p.db.FirstOrCreate(item).Error; err != nil {
			return fmt.Errorf("failed to seed data: %w", err)
		}
	}
	return nil
}

// WithSchema runs fn against a connection pinned to the given tenant
// schema's search_path for the lifetime of the call, then releases it. A
// transaction is the standard Go database/sql idiom for pinning exactly
// one physical connection across multiple statements (SET search_path,
// then fn's own queries), so no other request can repoint it half-way.
// Postgres DDL is transactional, so this is equally safe to use for
// AutoMigrate as for ordinary CRUD.
func (p *Postgres) WithSchema(ctx context.Context, schema string, fn func(tx *gorm.DB) error) error {
	quoted, err := generic.QuotePGIdentifier(schema)
	if err != nil {
		return fmt.Errorf("failed to switch schema: %w", err)
	}
	// A caller may already have opened a transaction (gossiper.InTxSchema,
	// so several repositories share one unit of work). Joining it keeps the
	// work atomic; opening a second one here would block on the first one's
	// uncommitted rows. search_path is re-applied because that connection
	// may have been pinned to a different schema, or to none.
	//
	// SET LOCAL, not SET: a plain SET is a session setting and stayed on the
	// connection after COMMIT, so the next query of any code path that did
	// not go through WithSchema ran in the previous tenant's schema. SET
	// LOCAL ends with the transaction.
	if tx, ok := dbtx.From(ctx); ok {
		if err := tx.Exec(fmt.Sprintf("SET LOCAL search_path TO %s", quoted)).Error; err != nil {
			return fmt.Errorf("failed to set search_path: %w", err)
		}
		return fn(tx)
	}

	return p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(fmt.Sprintf("SET LOCAL search_path TO %s", quoted)).Error; err != nil {
			return fmt.Errorf("failed to set search_path: %w", err)
		}
		return fn(tx)
	})
}

// WithSchemaReadOnly is WithSchema without the enclosing transaction — see
// the Database interface doc comment for when this is (and isn't) safe to
// use. Connection() pins the same one physical connection Transaction()
// would have, just without BEGIN/COMMIT.
func (p *Postgres) WithSchemaReadOnly(ctx context.Context, schema string, fn func(tx *gorm.DB) error) error {
	quoted, err := generic.QuotePGIdentifier(schema)
	if err != nil {
		return fmt.Errorf("failed to switch schema: %w", err)
	}
	// Reads inside a caller's transaction have to run on that same
	// connection, or they will not see its uncommitted writes.
	if tx, ok := dbtx.From(ctx); ok {
		if err := tx.Exec(fmt.Sprintf("SET LOCAL search_path TO %s", quoted)).Error; err != nil {
			return fmt.Errorf("failed to set search_path: %w", err)
		}
		return fn(tx)
	}

	return p.db.WithContext(ctx).Connection(func(tx *gorm.DB) (err error) {
		// No transaction here, so SET LOCAL would do nothing: set it for the
		// session and put it back before the connection returns to the pool,
		// or the next borrower runs in this tenant's schema. The reset runs on
		// its own context: a cancelled request must not skip it.
		if err := tx.Exec(fmt.Sprintf("SET search_path TO %s", quoted)).Error; err != nil {
			return fmt.Errorf("failed to set search_path: %w", err)
		}
		defer func() {
			resetCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if rerr := tx.WithContext(resetCtx).Exec("RESET search_path").Error; rerr != nil && err == nil {
				err = fmt.Errorf("failed to reset search_path: %w", rerr)
			}
		}()
		// Connection hands over a handle whose statement is shared by every chain built on it, so the table and
		// conditions of one query leaked into the next (a Count on clients followed by a Find on rules ran
		// SELECT * FROM clients WHERE id = ? AND trigger = ?). A new session gives each chain a fresh statement
		// on the same pinned connection, the way Transaction does.
		return fn(tx.Session(&gorm.Session{NewDB: true}))
	})
}

func (p *Postgres) MigrateTenants(schemas []string, autoMigrateEntities []any) error {
	ctx := context.Background()
	for _, schema := range schemas {
		err := p.WithSchema(ctx, schema, func(tx *gorm.DB) error {
			for _, entity := range autoMigrateEntities {
				if err := tx.AutoMigrate(entity); err != nil {
					return fmt.Errorf("failed to auto-migrate entity for schema %s: %w", schema, err)
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		slog.Info("tenant migrated", slog.String("schema", schema))
	}

	return nil
}
