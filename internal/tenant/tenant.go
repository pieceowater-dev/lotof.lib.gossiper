package tenant

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/pieceowater-dev/lotof.lib.gossiper/v2/internal/generic"
	"gorm.io/gorm"
)

// ITenantManager defines the interface for tenant management
type ITenantManager interface {
	EncryptTenant(tenant tenant) (string, error)
	SyncTenants(encryptedTenants *[]EncryptedTenant) error
}

// Manager implements ITenantManager for managing tenants
type Manager struct {
	db     *gorm.DB
	secret []byte // 32-byte KEY for AES-256 encryption
}

// EncryptedTenant is a namespace as Hub hands it out.
type EncryptedTenant struct {
	Namespace string // Database schema name
	// Credentials is the AES-256 encrypted "username:password" of a
	// per-tenant database role.
	//
	// Deprecated: ignored since v2.1.0. The library creates the tenant's
	// schema only, and every service reaches it through its own connection
	// (search_path), so per-tenant roles are no longer created and these
	// credentials are never decrypted. The field stays so existing code
	// compiles; leave it empty in new code.
	Credentials string
}

// Data TenantData type to hold the data in [username:password] format
type data string

// ToTenantData converts a tenant to TenantData
func (t tenant) toTenantData() data {
	return data(fmt.Sprintf("%s:%s", t.username, t.password))
}

// tenant represents a tenant with plain text credentials
type tenant struct {
	database string // Schema name / namespace name
	username string
	password string
}

// NewTenantManager creates a new TenantManager. The secret is still checked
// to be 32 bytes, so a misconfigured caller keeps getting the same error,
// but SyncTenants no longer uses it.
func NewTenantManager(db *gorm.DB, secret string) (*Manager, error) {
	if len(secret) != 32 {
		return nil, errors.New("secret must be 32 bytes")
	}
	return &Manager{
		db:     db,
		secret: []byte(secret),
	}, nil
}

// EnsureSchema creates the tenant's schema when it does not exist yet and
// does nothing when it does. It needs no tenant credentials and no
// CREATEROLE: the existence check reads pg_namespace, and CREATE SCHEMA (for
// which the connection needs CREATE on the database) runs only for a schema
// that is really missing. No login role is created and nothing is granted.
// Roles created by earlier versions are left as they are.
func EnsureSchema(ctx context.Context, db *gorm.DB, namespace string) error {
	ident, err := generic.QuotePGIdentifier(namespace)
	if err != nil {
		return fmt.Errorf("invalid tenant schema name %q: %w", namespace, err)
	}
	if db == nil {
		return errors.New("tenant schema: no database handle")
	}
	var exists bool
	if err := db.WithContext(ctx).Raw("SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = ?)", namespace).Scan(&exists).Error; err != nil {
		return fmt.Errorf("check schema %s: %w", namespace, err)
	}
	if exists {
		return nil
	}
	if err := db.WithContext(ctx).Exec("CREATE SCHEMA IF NOT EXISTS " + ident).Error; err != nil {
		return fmt.Errorf("create schema %s: %w", namespace, err)
	}
	slog.Info("tenant schema created", slog.String("namespace", namespace))
	return nil
}

// EncryptTenant encrypts tenant credentials using AES-256 encryption
func (tm *Manager) EncryptTenant(t tenant) (string, error) {
	// Convert tenant to TenantData string
	data := string(t.toTenantData())

	// Use generic.EncryptAES256 to encrypt the data
	encryptedData, err := generic.EncryptAES256(string(tm.secret), data)
	if err != nil {
		return "", fmt.Errorf("failed to encrypt tenant data: %w", err)
	}

	return encryptedData, nil
}

// SyncTenants makes sure the schema of every given tenant exists (see
// EnsureSchema). Since v2.1.0 it no longer decrypts Credentials, creates a
// per-tenant role or grants anything. Every tenant is tried; the failures
// come back joined, so a schema that could not be created is reported
// instead of surfacing later as a failed migration.
func (tm *Manager) SyncTenants(encryptedTenants *[]EncryptedTenant) error {
	if encryptedTenants == nil {
		return nil
	}
	var errs []error
	for _, et := range *encryptedTenants {
		if err := EnsureSchema(context.Background(), tm.db, et.Namespace); err != nil {
			slog.Warn("tenant schema could not be ensured",
				slog.String("namespace", et.Namespace), slog.Any("error", err))
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
