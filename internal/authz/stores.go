package authz

import (
	"sync"

	"gorm.io/gorm"
)

// tablePresenceCache memoizes positive Migrator().HasTable checks per store
// instance so hot authorization paths avoid repeated information_schema probes.
// Negative results are never cached so tables auto-migrated later in tests are
// immediately discovered.
type tablePresenceCache struct {
	present sync.Map // map[string]struct{}
}

func (c *tablePresenceCache) hasTable(db *gorm.DB, tableName string, model any) bool {
	if db == nil {
		return false
	}
	if _, ok := c.present.Load(tableName); ok {
		return true
	}
	if db.Migrator().HasTable(model) {
		c.present.Store(tableName, struct{}{})
		return true
	}
	return false
}

// NewPostgresStores wires the Postgres adapters behind every authz port.
func NewPostgresStores(db *gorm.DB) Stores {
	return Stores{
		Policy:     NewPostgresPolicyStore(db),
		Scope:      NewPostgresScopeStore(db),
		Audit:      NewPostgresAuditStore(db),
		Membership: NewPostgresMembershipStore(db),
	}
}
