package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/formats"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/secrets"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	cursorPhaseItems      = "items"
	cursorPhaseTombstones = "tombstones"
	cursorPhaseDone       = "done"

	syncLease = 10 * time.Minute
)

type cursorState struct {
	ManifestHash string `json:"manifestHash,omitempty"`
	Position     int    `json:"position"`
	Phase        string `json:"phase,omitempty"`
}

type syncCounters struct {
	total   int
	created int
	updated int
	deleted int
	skipped int
	failed  int
}

// Worker executes one durable sync run. It only converts remote objects into
// document versions through ingestion.Service: it never writes chunks,
// embeddings or search indexes itself.
type Worker struct {
	db        *gorm.DB
	cipher    *secrets.Cipher
	fetcher   *Fetcher
	ingestion *ingestion.Service
	formats   formats.Registry
}

func NewWorker(db *gorm.DB, cipher *secrets.Cipher, fetcher *Fetcher, ingestionService *ingestion.Service) *Worker {
	return &Worker{db: db, cipher: cipher, fetcher: fetcher, ingestion: ingestionService, formats: formats.Default()}
}

// SetFormatRegistry replaces the accepted-format set.
func (w *Worker) SetFormatRegistry(registry formats.Registry) {
	if registry != nil {
		w.formats = registry
	}
}

type syncExecution struct {
	connector  models.Connector
	run        models.SyncRun
	state      cursorState
	counters   syncCounters
	summary    string
	config     ConnectorConfig
	credential *Credentials
}

func (w *Worker) Process(ctx context.Context, task SyncTask) error {
	exec, port, ready, err := w.prepareExecution(ctx, task)
	if err != nil || !ready {
		return err
	}
	manifest, hash, err := port.FetchManifest(ctx, w.fetcher, exec.connector.ID, exec.config, exec.credential)
	if err != nil {
		if IsRetryable(err) {
			return err
		}
		return w.failTerminal(ctx, exec.connector, exec.run, exec.state, exec.counters, err.Error())
	}
	if len(manifest.Items) > exec.config.MaxItemsPerRun {
		return w.failTerminal(ctx, exec.connector, exec.run, exec.state, exec.counters,
			fmt.Sprintf("manifest contains %d items, above the configured limit of %d", len(manifest.Items), exec.config.MaxItemsPerRun))
	}
	if exec.state.ManifestHash != hash || exec.state.Position < 0 || exec.state.Position > len(manifest.Items) {
		exec.state = cursorState{ManifestHash: hash, Phase: cursorPhaseItems}
	}
	if exec.state.Phase == "" {
		exec.state.Phase = cursorPhaseItems
	}
	exec.counters.total = len(manifest.Items)

	mappings, err := w.loadMappings(ctx, exec.connector.ID)
	if err != nil {
		return err
	}
	if err := w.syncManifestItems(ctx, exec, port, manifest, mappings); err != nil {
		return err
	}
	if err := w.reconcileTombstones(ctx, exec, manifest, mappings); err != nil {
		return err
	}
	exec.state.Phase = cursorPhaseDone
	if err := w.saveProgress(ctx, exec.run.ID, exec.state, exec.counters, exec.summary); err != nil {
		return err
	}
	return w.finishRun(ctx, exec.connector, exec.run, finalSyncStatus(exec.counters), exec.state, exec.counters, exec.summary, true)
}

func (w *Worker) prepareExecution(ctx context.Context, task SyncTask) (*syncExecution, Connector, bool, error) {
	if strings.TrimSpace(task.SyncRunID) == "" || strings.TrimSpace(task.TenantID) == "" || strings.TrimSpace(task.ConnectorID) == "" {
		return nil, nil, false, fmt.Errorf("sync task is missing its run identity")
	}
	var run models.SyncRun
	if err := w.db.WithContext(ctx).Where("id = ? AND tenant_id = ? AND connector_id = ?", task.SyncRunID, task.TenantID, task.ConnectorID).First(&run).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, false, nil
		}
		return nil, nil, false, fmt.Errorf("load sync run: %w", err)
	}
	if !runActive(run.Status) {
		return nil, nil, false, nil
	}
	var connector models.Connector
	if err := w.db.WithContext(ctx).Where("tenant_id = ? AND id = ?", task.TenantID, task.ConnectorID).First(&connector).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// The connector and its runs are gone; nothing left to do.
			return nil, nil, false, nil
		}
		return nil, nil, false, fmt.Errorf("load connector: %w", err)
	}
	exec := &syncExecution{
		connector: connector,
		run:       run,
		state:     decodeCursor(run.Cursor),
		counters:  countersFrom(run),
		summary:   run.ErrorSummary,
		config:    decodeConfig(connector.Config),
	}
	if !connector.Enabled {
		return nil, nil, false, w.finishRun(ctx, connector, run, StatusCancelled, exec.state, exec.counters, appendSummary(run.ErrorSummary, "", "connector is disabled"), false)
	}
	port, ok := ConnectorFor(connector.Type)
	if !ok {
		return nil, nil, false, w.failTerminal(ctx, connector, run, exec.state, exec.counters, "unsupported connector type: "+connector.Type)
	}
	normalizedConfig, err := port.NormalizeConfig(exec.config, hardMaxItemsPerRun)
	if err != nil {
		return nil, nil, false, w.failTerminal(ctx, connector, run, exec.state, exec.counters, "invalid connector config: "+err.Error())
	}
	exec.config = normalizedConfig
	if exec.config.TargetFolderID != "" {
		var folderCount int64
		if err := tenantdb.MustScoped(w.db.WithContext(ctx), connector.TenantID).
			Model(&models.Folder{}).
			Where("knowledge_base_id = ? AND id = ?", connector.KnowledgeBaseID, exec.config.TargetFolderID).
			Count(&folderCount).Error; err != nil {
			return nil, nil, false, fmt.Errorf("verify connector target folder: %w", err)
		}
		if folderCount == 0 {
			return nil, nil, false, w.failTerminal(ctx, connector, run, exec.state, exec.counters, "target folder no longer exists: "+exec.config.TargetFolderID)
		}
	}
	credential, err := w.decryptCredential(connector.CredentialRef)
	if err != nil {
		return nil, nil, false, w.failTerminal(ctx, connector, run, exec.state, exec.counters, err.Error())
	}
	if err := port.ValidateCredential(credential); err != nil {
		return nil, nil, false, w.failTerminal(ctx, connector, run, exec.state, exec.counters, err.Error())
	}
	exec.credential = credential

	claimed, err := w.claimSyncRun(ctx, &exec.run)
	if err != nil || !claimed {
		return nil, nil, false, err
	}
	if cancelled, err := w.cancelRequested(ctx, exec.run.ID); err != nil {
		return nil, nil, false, err
	} else if cancelled {
		return nil, nil, false, w.finishRun(ctx, connector, exec.run, StatusCancelled, exec.state, exec.counters, appendSummary(exec.summary, "", "cancelled by operator"), false)
	}
	return exec, port, true, nil
}

func (w *Worker) claimSyncRun(ctx context.Context, run *models.SyncRun) (bool, error) {
	now := time.Now()
	lease := now.Add(syncLease)
	claim := w.db.WithContext(ctx).Model(&models.SyncRun{}).
		Where("id = ? AND status IN ?", run.ID, []string{StatusPending, StatusRunning}).
		Updates(map[string]any{
			"status": StatusRunning, "lease_until": &lease, "attempts": gorm.Expr("attempts + 1"), "updated_at": now,
		})
	if claim.Error != nil {
		return false, fmt.Errorf("claim sync run: %w", claim.Error)
	}
	if claim.RowsAffected == 0 {
		return false, nil
	}
	if run.StartedAt == nil {
		if err := w.db.WithContext(ctx).Model(&models.SyncRun{}).Where("id = ?", run.ID).Update("started_at", &now).Error; err != nil {
			return false, fmt.Errorf("record sync start: %w", err)
		}
	}
	run.Status = StatusRunning
	run.Attempts++
	return true, nil
}

func (w *Worker) syncManifestItems(ctx context.Context, exec *syncExecution, port Connector, manifest Manifest, mappings map[string]*models.ConnectorItem) error {
	for index := exec.state.Position; index < len(manifest.Items); index++ {
		if err := ctx.Err(); err != nil {
			_ = w.saveProgress(context.Background(), exec.run.ID, exec.state, exec.counters, exec.summary)
			return err
		}
		if cancelled, err := w.cancelRequested(ctx, exec.run.ID); err != nil {
			return err
		} else if cancelled {
			return w.finishRun(ctx, exec.connector, exec.run, StatusCancelled, exec.state, exec.counters, appendSummary(exec.summary, "", "cancelled by operator"), false)
		}
		if err := w.syncSingleItem(ctx, exec, port, manifest.Items[index], index, mappings); err != nil {
			return err
		}
	}
	return nil
}

func (w *Worker) syncSingleItem(ctx context.Context, exec *syncExecution, port Connector, item ManifestItem, index int, mappings map[string]*models.ConnectorItem) error {
	exec.state.Phase = cursorPhaseItems
	if item.Deleted {
		// Explicit tombstones are reconciled in reconcileTombstones so the
		// soft-delete + mapping transition remains atomic and idempotent.
		return w.advanceCursor(ctx, exec, index)
	}
	mapping := mappings[item.ExternalID]
	if mapping != nil && mapping.Status == ItemActive && mapping.DocumentID != nil && unchangedByMetadata(*mapping, item) {
		exec.counters.skipped++
		return w.advanceCursor(ctx, exec, index)
	}
	filename := ItemFilename(item)
	if !w.supportedFilename(filename) {
		return w.recordItemFailure(ctx, exec, index, item.ExternalID, fmt.Errorf("unsupported file type"))
	}
	file, err := port.FetchFile(ctx, w.fetcher, exec.connector.ID, exec.config, item, exec.credential)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			_ = w.saveProgress(context.Background(), exec.run.ID, exec.state, exec.counters, exec.summary)
			return err
		}
		if IsRetryable(err) {
			if saveErr := w.saveProgress(ctx, exec.run.ID, exec.state, exec.counters, exec.summary); saveErr != nil {
				return saveErr
			}
			return err
		}
		return w.recordItemFailure(ctx, exec, index, item.ExternalID, err)
	}
	if mapping != nil && mapping.Status == ItemActive && mapping.DocumentID != nil && mapping.ContentHash == file.ContentHash {
		exec.counters.skipped++
		return w.advanceCursor(ctx, exec, index)
	}
	result, err := w.ingestion.IngestExternal(ctx, ingestion.ExternalUploadInput{
		TenantID: exec.connector.TenantID, KnowledgeBaseID: exec.connector.KnowledgeBaseID,
		DocumentID: stableDocumentID(exec.connector.ID, item.ExternalID), FolderID: strings.TrimSpace(exec.config.TargetFolderID),
		TagNames: exec.config.TargetTagNames,
		Filename: filename, Content: file.Content,
		IdempotencyKey: stableSyncKey(exec.connector.ID, item.ExternalID, file.ContentHash),
		RequestID:      exec.run.ID, TraceID: exec.run.ID, ActorID: exec.connector.CreatedBy,
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			_ = w.saveProgress(context.Background(), exec.run.ID, exec.state, exec.counters, exec.summary)
			return err
		}
		if !terminalIngestError(err) {
			if saveErr := w.saveProgress(ctx, exec.run.ID, exec.state, exec.counters, exec.summary); saveErr != nil {
				return saveErr
			}
			return fmt.Errorf("ingest manifest item %q: %w", item.ExternalID, err)
		}
		return w.recordItemFailure(ctx, exec, index, item.ExternalID, err)
	}
	return w.persistSyncedMapping(ctx, exec, item, filename, file.ContentHash, result, index, mapping, mappings)
}

func (w *Worker) advanceCursor(ctx context.Context, exec *syncExecution, index int) error {
	exec.state.Position = index + 1
	return w.saveProgress(ctx, exec.run.ID, exec.state, exec.counters, exec.summary)
}

func (w *Worker) recordItemFailure(ctx context.Context, exec *syncExecution, index int, externalID string, err error) error {
	exec.counters.failed++
	exec.summary = appendSummary(exec.summary, externalID, err)
	return w.advanceCursor(ctx, exec, index)
}

func (w *Worker) persistSyncedMapping(ctx context.Context, exec *syncExecution, item ManifestItem, filename, contentHash string, result ingestion.UploadResult, index int, mapping *models.ConnectorItem, mappings map[string]*models.ConnectorItem) error {
	created := mapping == nil || mapping.DocumentID == nil
	itemNow := time.Now()
	documentID := result.Document.ID
	versionID := result.Version.ID
	row := models.ConnectorItem{
		TenantID: exec.connector.TenantID, ConnectorID: exec.connector.ID, ExternalID: item.ExternalID,
		RemotePath: filename, RemoteVersion: item.Version, ContentHash: contentHash,
		DocumentID: &documentID, DocumentVersionID: &versionID, Status: ItemActive, LastSyncedAt: &itemNow,
	}
	if created {
		exec.counters.created++
	} else {
		exec.counters.updated++
	}
	exec.state.Position = index + 1
	err := w.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "connector_id"}, {Name: "external_id"}},
			DoUpdates: clause.AssignmentColumns([]string{
				"remote_path", "remote_version", "content_hash", "document_id", "document_version_id",
				"status", "last_synced_at", "tombstoned_at", "updated_at",
			}),
		}).Create(&row).Error; err != nil {
			return err
		}
		return w.saveProgressTx(tx, exec.run.ID, exec.state, exec.counters, exec.summary)
	})
	if err != nil {
		return fmt.Errorf("record connector item %q: %w", item.ExternalID, err)
	}
	stored := row
	mappings[item.ExternalID] = &stored
	return nil
}

func (w *Worker) reconcileTombstones(ctx context.Context, exec *syncExecution, manifest Manifest, mappings map[string]*models.ConnectorItem) error {
	present := make(map[string]struct{}, len(manifest.Items))
	for _, item := range manifest.Items {
		if !item.Deleted {
			present[item.ExternalID] = struct{}{}
		}
	}
	exec.state.Phase = cursorPhaseTombstones
	exec.state.Position = len(manifest.Items)
	if err := w.saveProgress(ctx, exec.run.ID, exec.state, exec.counters, exec.summary); err != nil {
		return err
	}
	for _, mapping := range mappings {
		if mapping == nil || mapping.Status != ItemActive {
			continue
		}
		if _, exists := present[mapping.ExternalID]; exists {
			continue
		}
		if cancelled, err := w.cancelRequested(ctx, exec.run.ID); err != nil {
			return err
		} else if cancelled {
			return w.finishRun(ctx, exec.connector, exec.run, StatusCancelled, exec.state, exec.counters, appendSummary(exec.summary, "", "cancelled by operator"), false)
		}
		itemNow := time.Now()
		// The document soft-delete and the mapping transition share one
		// transaction: a crash can leave neither or both, never a tombstoned
		// document with an ACTIVE mapping (or the reverse). The cursor is already
		// in the tombstone phase, so a retry re-scans remaining ACTIVE mappings
		// without double-counting this one.
		err := w.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if mapping.DocumentID != nil && *mapping.DocumentID != "" {
				txCtx := tenantdb.WithTx(ctx, tx)
				if err := w.ingestion.TombstoneExternal(txCtx, exec.connector.TenantID, *mapping.DocumentID, exec.connector.CreatedBy); err != nil && !errors.Is(err, apperror.ErrNotFound) {
					return fmt.Errorf("tombstone document for %q: %w", mapping.ExternalID, err)
				}
			}
			if err := tx.Model(&models.ConnectorItem{}).Where("id = ? AND status = ?", mapping.ID, ItemActive).
				Updates(map[string]any{"status": ItemTombstoned, "tombstoned_at": &itemNow, "updated_at": itemNow}).Error; err != nil {
				return err
			}
			nextCounters := exec.counters
			nextCounters.deleted++
			return w.saveProgressTx(tx, exec.run.ID, exec.state, nextCounters, exec.summary)
		})
		if err != nil {
			// B32 legal hold protects the document from external deletion; record
			// an item-level failure and keep the mapping active without aborting
			// the rest of the sync run.
			if errors.Is(err, apperror.ErrLegalHoldActive) {
				exec.counters.failed++
				exec.summary = appendSummary(exec.summary, mapping.ExternalID, apperror.CodeLegalHoldActive)
				if saveErr := w.saveProgress(ctx, exec.run.ID, exec.state, exec.counters, exec.summary); saveErr != nil {
					return saveErr
				}
				continue
			}
			return fmt.Errorf("tombstone connector item %q: %w", mapping.ExternalID, err)
		}
		exec.counters.deleted++
		mapping.Status = ItemTombstoned
	}
	return nil
}

func finalSyncStatus(counters syncCounters) string {
	if counters.failed == 0 {
		return StatusSucceeded
	}
	if counters.created+counters.updated+counters.deleted+counters.skipped > 0 {
		return StatusPartial
	}
	return StatusFailed
}

func (w *Worker) failTerminal(ctx context.Context, connector models.Connector, run models.SyncRun, state cursorState, counters syncCounters, message string) error {
	return w.finishRun(ctx, connector, run, StatusFailed, state, counters, appendSummary(run.ErrorSummary, "", message), false)
}

func (w *Worker) finishRun(ctx context.Context, connector models.Connector, run models.SyncRun, status string, state cursorState, counters syncCounters, summary string, touchedSource bool) error {
	now := time.Now()
	updates := map[string]any{
		"status": status, "items_total": counters.total, "items_created": counters.created,
		"items_updated": counters.updated, "items_deleted": counters.deleted, "items_skipped": counters.skipped,
		"items_failed": counters.failed, "error_summary": truncate(summary, 4000), "cursor": encodeCursor(state),
		"finished_at": &now, "lease_until": nil, "updated_at": now,
	}
	if status == StatusCancelled {
		updates["cancel_requested"] = true
	}
	connectorUpdates := map[string]any{"updated_at": now, "next_sync_at": nil}
	if connector.Enabled && connector.SyncIntervalSeconds > 0 {
		next := now.Add(time.Duration(connector.SyncIntervalSeconds) * time.Second)
		connectorUpdates["next_sync_at"] = &next
	}
	if touchedSource {
		connectorUpdates["last_sync_at"] = &now
	}
	err := w.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&models.SyncRun{}).Where("id = ? AND status IN ?", run.ID, []string{StatusPending, StatusRunning}).Updates(updates).Error; err != nil {
			return err
		}
		return tx.Model(&models.Connector{}).Where("id = ?", connector.ID).Updates(connectorUpdates).Error
	})
	if err != nil {
		return fmt.Errorf("finish sync run: %w", err)
	}
	return nil
}

func (w *Worker) saveProgress(ctx context.Context, runID string, state cursorState, counters syncCounters, summary string) error {
	return w.saveProgressTx(w.db.WithContext(ctx), runID, state, counters, summary)
}

func (w *Worker) saveProgressTx(tx *gorm.DB, runID string, state cursorState, counters syncCounters, summary string) error {
	now := time.Now()
	lease := now.Add(syncLease)
	return tx.Model(&models.SyncRun{}).Where("id = ?", runID).Updates(map[string]any{
		"items_total": counters.total, "items_created": counters.created, "items_updated": counters.updated,
		"items_deleted": counters.deleted, "items_skipped": counters.skipped, "items_failed": counters.failed,
		"error_summary": truncate(summary, 4000), "cursor": encodeCursor(state), "lease_until": &lease, "updated_at": now,
	}).Error
}

func (w *Worker) cancelRequested(ctx context.Context, runID string) (bool, error) {
	var requested bool
	if err := w.db.WithContext(ctx).Model(&models.SyncRun{}).Select("cancel_requested").Where("id = ?", runID).Scan(&requested).Error; err != nil {
		return false, fmt.Errorf("check sync cancellation: %w", err)
	}
	return requested, nil
}

func (w *Worker) decryptCredential(envelope string) (*Credentials, error) {
	if strings.TrimSpace(envelope) == "" {
		return nil, nil
	}
	raw, err := w.cipher.Decrypt(envelope)
	if err != nil {
		return nil, fmt.Errorf("decrypt connector credential: %w", err)
	}
	var credential Credentials
	if err := json.Unmarshal(raw, &credential); err != nil {
		return nil, fmt.Errorf("decode connector credential: %w", err)
	}
	switch credential.Type {
	case CredBearer:
		if credential.Token == "" {
			return nil, fmt.Errorf("stored bearer credential is empty")
		}
	case CredBasic:
		if credential.Username == "" || credential.Password == "" {
			return nil, fmt.Errorf("stored basic credential is incomplete")
		}
	case CredHeader:
		if credential.HeaderName == "" || credential.Token == "" {
			return nil, fmt.Errorf("stored header credential is incomplete")
		}
	case CredS3Static:
		if credential.AccessKey == "" || credential.SecretKey == "" {
			return nil, fmt.Errorf("stored s3_static credential is incomplete")
		}
	default:
		return nil, fmt.Errorf("stored connector credential type is unsupported")
	}
	return &credential, nil
}

func (w *Worker) loadMappings(ctx context.Context, connectorID string) (map[string]*models.ConnectorItem, error) {
	var rows []models.ConnectorItem
	if err := w.db.WithContext(ctx).Where("connector_id = ?", connectorID).Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("load connector items: %w", err)
	}
	mappings := make(map[string]*models.ConnectorItem, len(rows))
	for index := range rows {
		mappings[rows[index].ExternalID] = &rows[index]
	}
	return mappings, nil
}

func unchangedByMetadata(mapping models.ConnectorItem, item ManifestItem) bool {
	if item.Version != "" && mapping.RemoteVersion == item.Version {
		return true
	}
	if item.SHA256 != "" && mapping.ContentHash == item.SHA256 {
		return true
	}
	return false
}

func countersFrom(run models.SyncRun) syncCounters {
	return syncCounters{
		total: run.ItemsTotal, created: run.ItemsCreated, updated: run.ItemsUpdated,
		deleted: run.ItemsDeleted, skipped: run.ItemsSkipped, failed: run.ItemsFailed,
	}
}

func runActive(status string) bool {
	return status == StatusPending || status == StatusRunning
}

func decodeCursor(raw string) cursorState {
	state := cursorState{Phase: cursorPhaseItems}
	if strings.TrimSpace(raw) == "" {
		return state
	}
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return cursorState{Phase: cursorPhaseItems}
	}
	if state.Phase == "" {
		state.Phase = cursorPhaseItems
	}
	return state
}

func encodeCursor(state cursorState) string {
	encoded, _ := json.Marshal(state)
	return string(encoded)
}

func appendSummary(summary, externalID string, line any) string {
	message := fmt.Sprint(line)
	if externalID != "" {
		message = externalID + ": " + message
	}
	if strings.TrimSpace(summary) == "" {
		return truncate(message, 4000)
	}
	return truncate(summary+"\n"+message, 4000)
}

func (w *Worker) supportedFilename(name string) bool {
	registry := w.formats
	if registry == nil {
		registry = formats.Default()
	}
	return registry.ExtensionSupported(name)
}

// terminalIngestError separates item-level rejections from infrastructure
// failures. A quota or validation error will not resolve on retry, but a
// database or object-storage error should abort the attempt and preserve the
// cursor for a later retry.
func terminalIngestError(err error) bool {
	if errors.Is(err, apperror.ErrQuotaExceeded) || errors.Is(err, apperror.ErrNotFound) || errors.Is(err, apperror.ErrForbidden) {
		return true
	}
	message := err.Error()
	return strings.Contains(message, "unsupported mime type") || strings.Contains(message, "exceeds maximum size") ||
		strings.Contains(message, "is required") || strings.Contains(message, "must not be")
}
