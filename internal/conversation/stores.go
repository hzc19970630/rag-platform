package conversation

import "gorm.io/gorm"

// Stores bundles the persistence ports the conversation service needs. Tests
// and alternate storage backends can fill any field; the service never sees a
// *gorm.DB.
type Stores struct {
	Sessions SessionStore
	Events   EventStore
	Messages MessageStore
	Jobs     AnswerJobStore
}

// NewPostgresStores wires the Postgres adapters behind every port.
func NewPostgresStores(db *gorm.DB) Stores {
	return NewPostgresStoresWithMaintenance(db, nil)
}

// NewPostgresStoresWithMaintenance wires the Postgres adapters and attaches a
// BYPASSRLS maintenance handle for cross-tenant stream retention and stale-job sweeps.
func NewPostgresStoresWithMaintenance(db, maintenanceDB *gorm.DB) Stores {
	events := NewPostgresEventStore(db)
	jobs := NewPostgresAnswerJobStore(db)
	if maintenanceDB != nil {
		events.SetMaintenanceDB(maintenanceDB)
		jobs.SetMaintenanceDB(maintenanceDB)
	}
	return Stores{
		Sessions: NewPostgresSessionStore(db),
		Events:   events,
		Messages: NewPostgresMessageStore(db),
		Jobs:     jobs,
	}
}
