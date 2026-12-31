package authz

import (
	"gorm.io/gorm"
)

// NewPostgresStores wires the Postgres adapters behind every authz port.
func NewPostgresStores(db *gorm.DB) Stores {
	return NewPostgresStoresWithMaintenance(db, nil)
}

// NewPostgresStoresWithMaintenance wires the Postgres adapters and attaches a
// BYPASSRLS maintenance handle for cross-tenant audit retention sweeps.
func NewPostgresStoresWithMaintenance(db, maintenanceDB *gorm.DB) Stores {
	auditStore := NewPostgresAuditStore(db)
	if maintenanceDB != nil {
		auditStore.SetMaintenanceDB(maintenanceDB)
	}
	return Stores{
		Policy:     NewPostgresPolicyStore(db),
		Scope:      NewPostgresScopeStore(db),
		Audit:      auditStore,
		Membership: NewPostgresMembershipStore(db),
	}
}
