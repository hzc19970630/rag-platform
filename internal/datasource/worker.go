package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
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

var (
	errSyncCancelled = errors.New("sync run cancelled")
	errSyncLeaseLost = errors.New("sync run lease lost")
)

type cursorState struct {
	ManifestHash         string            `json:"manifestHash,omitempty"`
	Position             int               `json:"position"`
	Phase                string            `json:"phase,omitempty"`
	UnmappedKeys         []string          `json:"unmappedKeys,omitempty"`
	StartCursor          string            `json:"startCursor,omitempty"`
	NextCursor           string            `json:"nextCursor,omitempty"`
	LegalHeldExternalIDs []string          `json:"legalHeldExternalIds,omitempty"`
	PolicyBlockedItems   map[string]string `json:"policyBlockedItems,omitempty"`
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
	authz     *authz.Service
	cipher    *secrets.Cipher
	fetcher   *Fetcher
	ingestion *ingestion.Service
	formats   formats.Registry
}

func NewWorker(db *gorm.DB, cipher *secrets.Cipher, fetcher *Fetcher, ingestionService *ingestion.Service) *Worker {
	return &Worker{db: db, cipher: cipher, fetcher: fetcher, ingestion: ingestionService, formats: formats.Default()}
}

// SetAuthorizer attaches the authorization service so connector ACL sync runs
// bump the tenant authorization revision immediately on grant changes.
func (w *Worker) SetAuthorizer(authorizer *authz.Service) {
	w.authz = authorizer
}

// SetFormatRegistry replaces the accepted-format set.
func (w *Worker) SetFormatRegistry(registry formats.Registry) {
	if registry != nil {
		w.formats = registry
	}
}

type syncExecution struct {
	connector          models.Connector
	run                models.SyncRun
	state              cursorState
	counters           syncCounters
	summary            string
	config             ConnectorConfig
	credential         *Credentials
	resolver           *tenantPrincipalResolver
	rulesByKey         map[string][]ExternalACLRule
	wildcardRule       []ExternalACLRule
	aclChanged         bool
	unmappedSeen       map[string]struct{}
	knownPolicyBlocked map[string]string
}

func (e *syncExecution) recordUnmapped(keys []string) {
	if len(keys) == 0 {
		return
	}
	if e.unmappedSeen == nil {
		e.unmappedSeen = make(map[string]struct{}, len(e.state.UnmappedKeys))
		for _, k := range e.state.UnmappedKeys {
			e.unmappedSeen[strings.ToLower(k)] = struct{}{}
		}
	}
	for _, k := range keys {
		trimmed := strings.TrimSpace(k)
		if trimmed == "" || len(e.state.UnmappedKeys) >= maxUnmappedKeysReported {
			return
		}
		lk := strings.ToLower(trimmed)
		if _, dup := e.unmappedSeen[lk]; dup {
			continue
		}
		e.unmappedSeen[lk] = struct{}{}
		e.state.UnmappedKeys = append(e.state.UnmappedKeys, trimmed)
	}
}

func (w *Worker) Process(ctx context.Context, task SyncTask) (retErr error) {
	exec, port, ready, err := w.prepareExecution(ctx, task)
	if err != nil || !ready {
		return err
	}
	ctx = tenantdb.WithTenant(ctx, exec.connector.TenantID)
	defer func() {
		if retErr != nil && !errors.Is(retErr, errSyncLeaseLost) {
			// Release our active lease to NULL so Asynq retries can reclaim the
			// run immediately on any backoff schedule without ExpireStaleRuns
			// killing the run after the 5-minute crashed-worker grace window.
			// ExpireStaleRuns still reaps abandoned released runs after 1 hour.
			releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer releaseCancel()
			now := time.Now().UTC()
			if relErr := tenantdb.InTx(releaseCtx, w.db, exec.connector.TenantID, func(tx *gorm.DB) error {
				return tenantdb.MustScoped(tx, exec.connector.TenantID).
					Model(&models.SyncRun{}).
					Where("id = ? AND status = ? AND attempts = ?", exec.run.ID, StatusRunning, exec.run.Attempts).
					Updates(map[string]any{"lease_until": nil, "updated_at": now}).Error
			}); relErr != nil {
				slog.Warn("datasource worker failed to release sync lease on retryable error",
					"tenant_id", exec.connector.TenantID,
					"run_id", exec.run.ID,
					"error", relErr)
			}
		}
		if !exec.aclChanged {
			return
		}
		bumpCtx, bumpCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer bumpCancel()
		if hasTableCached(w.db, &models.KnowledgeBase{}, "knowledge_bases") {
			if aclErr := tenantdb.InTx(bumpCtx, w.db, exec.connector.TenantID, func(tx *gorm.DB) error {
				return tenantdb.MustScoped(tx, exec.connector.TenantID).
					Model(&models.KnowledgeBase{}).
					Where("id = ?", exec.connector.KnowledgeBaseID).
					UpdateColumn("acl_version", gorm.Expr("acl_version + 1")).Error
			}); aclErr != nil {
				slog.Warn("datasource worker failed to bump knowledge base acl_version after ACL changes",
					"tenant_id", exec.connector.TenantID,
					"knowledge_base_id", exec.connector.KnowledgeBaseID,
					"connector_id", exec.connector.ID,
					"run_id", exec.run.ID,
					"error", aclErr)
			}
		}
		if w.authz != nil {
			if bumpErr := w.authz.BumpRevision(bumpCtx, exec.connector.TenantID); bumpErr != nil {
				slog.Warn("datasource worker failed to bump authz revision after ACL changes",
					"tenant_id", exec.connector.TenantID,
					"connector_id", exec.connector.ID,
					"run_id", exec.run.ID,
					"error", bumpErr)
			}
		}
		if auditErr := w.recordACLSyncAudit(bumpCtx, exec); auditErr != nil {
			slog.Warn("datasource worker failed to record ACL sync audit",
				"tenant_id", exec.connector.TenantID,
				"connector_id", exec.connector.ID,
				"run_id", exec.run.ID,
				"error", auditErr)
		}
	}()
	startCursor, err := w.resolveStartCursor(ctx, exec)
	if err != nil {
		return err
	}
	exec.state.StartCursor = startCursor
	fetchConfig := configWithCursor(exec.config, startCursor)
	manifest, hash, err := port.FetchManifest(ctx, w.fetcher, exec.connector.ID, fetchConfig, exec.credential)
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
	if exec.state.ManifestHash != hash || exec.state.Phase == cursorPhaseDone || exec.state.Position < 0 || exec.state.Position > len(manifest.Items) {
		exec.state = cursorState{
			ManifestHash:         hash,
			Phase:                cursorPhaseItems,
			StartCursor:          startCursor,
			LegalHeldExternalIDs: exec.state.LegalHeldExternalIDs,
			PolicyBlockedItems:   cloneStringMap(exec.state.PolicyBlockedItems),
		}
	}
	if exec.state.Phase == "" {
		exec.state.Phase = cursorPhaseItems
	}
	exec.counters.total = len(manifest.Items)
	exec.knownPolicyBlocked = w.loadKnownPolicyBlocked(ctx, exec)

	if exec.config.ACLMode != "" && exec.config.ACLMode != ACLModeKnowledgeBase {
		resolver, err := loadTenantPrincipalResolver(ctx, w.db, exec.connector.TenantID)
		if err != nil {
			return err
		}
		exec.resolver = resolver
		exec.rulesByKey, exec.wildcardRule = indexRulesByKey(exec.config.ACLMapping)
		if exec.config.ACLMode == ACLModeExternalGroupMapping && exec.config.TargetFolderID != "" {
			grants, unmapped := resolver.resolveFolderMappingGrants(exec.config.ACLMapping, manifest.DefaultACL)
			exec.recordUnmapped(unmapped)
			changed, err := reconcileConnectorFolderACLs(ctx, w.db, exec.connector.TenantID, exec.connector.KnowledgeBaseID, exec.connector.ID, exec.config.TargetFolderID, grants)
			if err != nil {
				return err
			}
			if changed {
				exec.aclChanged = true
			}
		}
	}

	mappings, err := w.loadMappings(ctx, exec.connector.TenantID, exec.connector.ID)
	if err != nil {
		return err
	}
	if err := w.syncManifestItems(ctx, exec, port, manifest, mappings); err != nil {
		if errors.Is(err, errSyncCancelled) || errors.Is(err, errSyncLeaseLost) {
			return nil
		}
		return err
	}
	if err := w.reconcileTombstones(ctx, exec, manifest, mappings); err != nil {
		if errors.Is(err, errSyncCancelled) || errors.Is(err, errSyncLeaseLost) {
			return nil
		}
		return err
	}
	exec.state.Phase = cursorPhaseDone
	finalStatus := finalSyncStatus(exec.counters)
	if finalStatus == StatusSucceeded {
		exec.state.NextCursor = strings.TrimSpace(manifest.NextCursor)
	}
	if err := w.saveProgress(ctx, exec.connector.TenantID, exec.run.ID, exec.run.Attempts, exec.state, exec.counters, exec.summary); err != nil {
		if errors.Is(err, errSyncLeaseLost) {
			return nil
		}
		return err
	}
	return w.finishRun(ctx, exec.connector, exec.run, finalStatus, exec.state, exec.counters, exec.summary, true)
}

func (w *Worker) resolveStartCursor(ctx context.Context, exec *syncExecution) (string, error) {
	if trimmed := strings.TrimSpace(exec.state.StartCursor); trimmed != "" {
		return trimmed, nil
	}
	// If this run already fetched a manifest on an earlier attempt with an
	// empty start cursor, keep it stable so mid-run retries resume cleanly.
	if strings.TrimSpace(exec.state.ManifestHash) != "" {
		return "", nil
	}
	if w.db != nil {
		var prev models.SyncRun
		err := tenantdb.MustScoped(w.db.WithContext(ctx), exec.connector.TenantID).
			Select("id, cursor, finished_at").
			Where("connector_id = ? AND id <> ? AND status = ?",
				exec.connector.ID, exec.run.ID, StatusSucceeded).
			Order("finished_at DESC, created_at DESC, id DESC").
			First(&prev).Error
		if err == nil {
			prevState := decodeCursor(prev.Cursor)
			if next := strings.TrimSpace(prevState.NextCursor); next != "" {
				return next, nil
			}
			return stringFromConfigMap(exec.config.PluginConfig, "cursor"), nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return "", fmt.Errorf("load previous sync cursor: %w", err)
		}
	}
	return stringFromConfigMap(exec.config.PluginConfig, "cursor"), nil
}

func configWithCursor(cfg ConnectorConfig, cursor string) ConnectorConfig {
	if cursor == "" {
		return cfg
	}
	cloned := make(map[string]any, len(cfg.PluginConfig)+1)
	for k, v := range cfg.PluginConfig {
		cloned[k] = v
	}
	cloned["cursor"] = cursor
	cfg.PluginConfig = cloned
	return cfg
}

func (w *Worker) prepareExecution(ctx context.Context, task SyncTask) (*syncExecution, Connector, bool, error) {
	if strings.TrimSpace(task.SyncRunID) == "" || strings.TrimSpace(task.TenantID) == "" || strings.TrimSpace(task.ConnectorID) == "" {
		return nil, nil, false, fmt.Errorf("sync task is missing its run identity")
	}
	var run models.SyncRun
	if err := tenantdb.MustScoped(w.db.WithContext(ctx), task.TenantID).Where("id = ? AND connector_id = ?", task.SyncRunID, task.ConnectorID).First(&run).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, false, nil
		}
		return nil, nil, false, fmt.Errorf("load sync run: %w", err)
	}
	if !runActive(run.Status) {
		return nil, nil, false, nil
	}
	var connector models.Connector
	if err := tenantdb.MustScoped(w.db.WithContext(ctx), task.TenantID).Where("id = ?", task.ConnectorID).First(&connector).Error; err != nil {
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
	// Refresh mutable run fields from the freshly claimed row so retries never
	// proceed with stale cursor/counter state from before the claim.
	exec.state = decodeCursor(exec.run.Cursor)
	exec.counters = countersFrom(exec.run)
	exec.summary = exec.run.ErrorSummary
	if cancelled, err := w.cancelRequested(ctx, connector.TenantID, exec.run.ID); err != nil {
		return nil, nil, false, err
	} else if cancelled {
		return nil, nil, false, w.finishRun(ctx, connector, exec.run, StatusCancelled, exec.state, exec.counters, appendSummary(exec.summary, "", "cancelled by operator"), false)
	}
	return exec, port, true, nil
}

func (w *Worker) claimSyncRun(ctx context.Context, run *models.SyncRun) (bool, error) {
	now := time.Now().UTC()
	lease := now.Add(syncLease)
	claimed := false
	err := tenantdb.InTx(ctx, w.db, run.TenantID, func(tx *gorm.DB) error {
		claim := tenantdb.MustScoped(tx, run.TenantID).Model(&models.SyncRun{}).
			Where("id = ? AND (status = ? OR (status = ? AND (lease_until IS NULL OR lease_until <= ?)))",
				run.ID, StatusPending, StatusRunning, now).
			Updates(map[string]any{
				"status": StatusRunning, "lease_until": &lease, "attempts": gorm.Expr("attempts + 1"), "updated_at": now,
			})
		if claim.Error != nil {
			return fmt.Errorf("claim sync run: %w", claim.Error)
		}
		if claim.RowsAffected == 0 {
			return nil
		}
		if run.StartedAt == nil {
			if err := tenantdb.MustScoped(tx, run.TenantID).Model(&models.SyncRun{}).
				Where("id = ? AND started_at IS NULL", run.ID).
				Update("started_at", &now).Error; err != nil {
				return fmt.Errorf("record sync start: %w", err)
			}
		}
		// Re-read the committed row inside the claim transaction so run.Attempts
		// matches the exact post-increment DB value and never causes spurious
		// errSyncLeaseLost on saveProgressTx after a concurrent reclaim.
		var updated models.SyncRun
		if err := tenantdb.MustScoped(tx, run.TenantID).Where("id = ?", run.ID).Take(&updated).Error; err != nil {
			return fmt.Errorf("reload claimed sync run: %w", err)
		}
		*run = updated
		claimed = true
		return nil
	})
	return claimed, err
}

func (w *Worker) syncManifestItems(ctx context.Context, exec *syncExecution, port Connector, manifest Manifest, mappings map[string]*models.ConnectorItem) error {
	for index := exec.state.Position; index < len(manifest.Items); index++ {
		if err := ctx.Err(); err != nil {
			_ = w.saveProgress(context.Background(), exec.connector.TenantID, exec.run.ID, exec.run.Attempts, exec.state, exec.counters, exec.summary)
			return err
		}
		if cancelled, err := w.cancelRequested(ctx, exec.connector.TenantID, exec.run.ID); err != nil {
			return err
		} else if cancelled {
			if err := w.finishRun(ctx, exec.connector, exec.run, StatusCancelled, exec.state, exec.counters, appendSummary(exec.summary, "", "cancelled by operator"), false); err != nil {
				return err
			}
			return errSyncCancelled
		}
		if err := w.syncSingleItem(ctx, exec, port, manifest, manifest.Items[index], index, mappings); err != nil {
			return err
		}
	}
	return nil
}

func (w *Worker) syncSingleItem(ctx context.Context, exec *syncExecution, port Connector, manifest Manifest, item ManifestItem, index int, mappings map[string]*models.ConnectorItem) error {
	exec.state.Phase = cursorPhaseItems
	if item.Deleted {
		// Explicit tombstones are reconciled in reconcileTombstones so the
		// soft-delete + mapping transition remains atomic and idempotent.
		return w.advanceCursor(ctx, exec, index)
	}
	var (
		itemGrants []resolvedGrant
		aclHash    string
	)
	if exec.config.ACLMode == ACLModeSourceItemACL && exec.resolver != nil {
		var unmapped []string
		itemGrants, aclHash, unmapped = exec.resolver.resolveItemGrants(exec.config.ACLMapping, item, manifest.DefaultACL, exec.rulesByKey, exec.wildcardRule)
		exec.recordUnmapped(unmapped)
	}

	mapping := mappings[item.ExternalID]
	if mapping != nil && mapping.Status == ItemActive && mapping.DocumentID != nil && unchangedByMetadata(*mapping, item) {
		delete(exec.state.PolicyBlockedItems, item.ExternalID)
		if exec.config.ACLMode == ACLModeSourceItemACL && mapping.ACLHash != aclHash {
			return w.syncItemACLOnly(ctx, exec, mapping, item.Version, itemGrants, aclHash, index)
		}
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
			_ = w.saveProgress(context.Background(), exec.connector.TenantID, exec.run.ID, exec.run.Attempts, exec.state, exec.counters, exec.summary)
			return err
		}
		if IsRetryable(err) {
			if saveErr := w.saveProgress(ctx, exec.connector.TenantID, exec.run.ID, exec.run.Attempts, exec.state, exec.counters, exec.summary); saveErr != nil {
				return saveErr
			}
			return err
		}
		return w.recordItemFailure(ctx, exec, index, item.ExternalID, err)
	}
	if mapping != nil && mapping.Status == ItemActive && mapping.DocumentID != nil && mapping.ContentHash == file.ContentHash {
		delete(exec.state.PolicyBlockedItems, item.ExternalID)
		if exec.config.ACLMode == ACLModeSourceItemACL && mapping.ACLHash != aclHash {
			return w.syncItemACLOnly(ctx, exec, mapping, item.Version, itemGrants, aclHash, index)
		}
		if item.Version != "" && mapping.RemoteVersion != item.Version {
			return w.refreshItemRemoteVersion(ctx, exec, mapping, item.Version, index)
		}
		exec.counters.skipped++
		return w.advanceCursor(ctx, exec, index)
	}
	result, err := w.ingestion.IngestExternal(ctx, ingestion.ExternalUploadInput{
		TenantID: exec.connector.TenantID, KnowledgeBaseID: exec.connector.KnowledgeBaseID,
		DocumentID: stableDocumentID(exec.connector.ID, item.ExternalID), FolderID: strings.TrimSpace(exec.config.TargetFolderID),
		TagNames: exec.config.TargetTagNames,
		Filename: filename, Content: file.Content,
		SourceACLEnforced: exec.config.ACLMode == ACLModeSourceItemACL,
		IdempotencyKey:    stableSyncKey(exec.connector.ID, item.ExternalID, file.ContentHash),
		RequestID:         exec.run.ID, TraceID: exec.run.ID, ActorID: exec.connector.CreatedBy,
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			_ = w.saveProgress(context.Background(), exec.connector.TenantID, exec.run.ID, exec.run.Attempts, exec.state, exec.counters, exec.summary)
			return err
		}
		if !terminalIngestError(err) {
			if saveErr := w.saveProgress(ctx, exec.connector.TenantID, exec.run.ID, exec.run.Attempts, exec.state, exec.counters, exec.summary); saveErr != nil {
				return saveErr
			}
			return fmt.Errorf("ingest manifest item %q: %w", item.ExternalID, err)
		}
		if errors.Is(err, apperror.ErrLegalHoldActive) || errors.Is(err, apperror.ErrDLPBlocked) {
			return w.recordPolicyBlockedItem(ctx, exec, mapping, item, file.ContentHash, itemGrants, aclHash, index, err)
		}
		return w.recordItemFailure(ctx, exec, index, item.ExternalID, err)
	}
	return w.persistSyncedMapping(ctx, exec, item, filename, file.ContentHash, aclHash, itemGrants, result, index, mapping, mappings)
}

func (w *Worker) recordPolicyBlockedItem(
	ctx context.Context,
	exec *syncExecution,
	mapping *models.ConnectorItem,
	item ManifestItem,
	contentHash string,
	itemGrants []resolvedGrant,
	aclHash string,
	index int,
	ingestErr error,
) error {
	fp := policyBlockFingerprint(item.Version, contentHash)
	if exec.state.PolicyBlockedItems == nil {
		exec.state.PolicyBlockedItems = map[string]string{}
	}
	if fp != "" {
		exec.state.PolicyBlockedItems[item.ExternalID] = fp
	}
	alreadyKnown := fp != "" && exec.knownPolicyBlocked[item.ExternalID] == fp
	if alreadyKnown {
		exec.counters.skipped++
		slog.Info("datasource worker skipping already-known policy-blocked item update",
			"tenant_id", exec.connector.TenantID,
			"connector_id", exec.connector.ID,
			"run_id", exec.run.ID,
			"external_id", item.ExternalID)
	} else {
		exec.counters.failed++
		exec.summary = appendSummary(exec.summary, item.ExternalID, ingestErr)
	}
	exec.state.Position = index + 1

	reconcileACL := mapping != nil &&
		mapping.Status == ItemActive &&
		mapping.DocumentID != nil &&
		*mapping.DocumentID != "" &&
		exec.config.ACLMode == ACLModeSourceItemACL &&
		mapping.ACLHash != aclHash
	if !reconcileACL {
		return w.saveProgress(ctx, exec.connector.TenantID, exec.run.ID, exec.run.Attempts, exec.state, exec.counters, exec.summary)
	}

	now := time.Now().UTC()
	var changed bool
	err := tenantdb.InTx(ctx, w.db, exec.connector.TenantID, func(tx *gorm.DB) error {
		var aclErr error
		changed, aclErr = reconcileDocumentSourceACLsTx(tx, exec.connector.TenantID, exec.connector.KnowledgeBaseID, exec.connector.ID, *mapping.DocumentID, itemGrants, now)
		if aclErr != nil {
			return aclErr
		}
		if err := tenantdb.MustScoped(tx, exec.connector.TenantID).
			Model(&models.ConnectorItem{}).
			Where("id = ?", mapping.ID).
			Updates(map[string]any{"acl_hash": aclHash, "updated_at": now}).Error; err != nil {
			return err
		}
		return w.saveProgressTx(tx, exec.connector.TenantID, exec.run.ID, exec.run.Attempts, exec.state, exec.counters, exec.summary)
	})
	if err != nil {
		if errors.Is(err, errSyncLeaseLost) {
			return err
		}
		return fmt.Errorf("reconcile acl on policy-blocked item %q: %w", item.ExternalID, err)
	}
	if changed {
		exec.aclChanged = true
		if w.ingestion != nil && *mapping.DocumentID != "" {
			w.ingestion.SyncDocumentIndex(ctx, exec.connector.TenantID, *mapping.DocumentID)
		}
	}
	mapping.ACLHash = aclHash
	return nil
}

func (w *Worker) syncItemACLOnly(ctx context.Context, exec *syncExecution, mapping *models.ConnectorItem, remoteVersion string, grants []resolvedGrant, aclHash string, index int) error {
	now := time.Now().UTC()
	exec.counters.updated++
	exec.state.Position = index + 1
	updates := map[string]any{"acl_hash": aclHash, "last_synced_at": &now, "updated_at": now}
	if remoteVersion != "" && mapping.RemoteVersion != remoteVersion {
		updates["remote_version"] = remoteVersion
	}
	var changed bool
	err := tenantdb.InTx(ctx, w.db, exec.connector.TenantID, func(tx *gorm.DB) error {
		var err error
		changed, err = reconcileDocumentSourceACLsTx(tx, exec.connector.TenantID, exec.connector.KnowledgeBaseID, exec.connector.ID, *mapping.DocumentID, grants, now)
		if err != nil {
			return err
		}
		if err := tenantdb.MustScoped(tx, exec.connector.TenantID).
			Model(&models.ConnectorItem{}).
			Where("id = ?", mapping.ID).
			Updates(updates).Error; err != nil {
			return err
		}
		return w.saveProgressTx(tx, exec.connector.TenantID, exec.run.ID, exec.run.Attempts, exec.state, exec.counters, exec.summary)
	})
	if err != nil {
		if errors.Is(err, errSyncLeaseLost) {
			return err
		}
		return fmt.Errorf("reconcile acl-only change for %q: %w", mapping.ExternalID, err)
	}
	if changed {
		exec.aclChanged = true
		// NEW-P0-6: Refresh external search indexes (OpenSearch) so
		// source_acl_enforced and allowed_principals stay strictly consistent
		// with PostgreSQL after ACL-only sync updates.
		if w.ingestion != nil && mapping.DocumentID != nil && *mapping.DocumentID != "" {
			w.ingestion.SyncDocumentIndex(ctx, exec.connector.TenantID, *mapping.DocumentID)
		}
	}
	mapping.ACLHash = aclHash
	if remoteVersion != "" {
		mapping.RemoteVersion = remoteVersion
	}
	return nil
}

func (w *Worker) refreshItemRemoteVersion(ctx context.Context, exec *syncExecution, mapping *models.ConnectorItem, remoteVersion string, index int) error {
	now := time.Now().UTC()
	exec.counters.skipped++
	exec.state.Position = index + 1
	err := tenantdb.InTx(ctx, w.db, exec.connector.TenantID, func(tx *gorm.DB) error {
		if err := tenantdb.MustScoped(tx, exec.connector.TenantID).
			Model(&models.ConnectorItem{}).
			Where("id = ?", mapping.ID).
			Updates(map[string]any{"remote_version": remoteVersion, "last_synced_at": &now, "updated_at": now}).Error; err != nil {
			return err
		}
		return w.saveProgressTx(tx, exec.connector.TenantID, exec.run.ID, exec.run.Attempts, exec.state, exec.counters, exec.summary)
	})
	if err != nil {
		if errors.Is(err, errSyncLeaseLost) {
			return err
		}
		return fmt.Errorf("refresh remote version for %q: %w", mapping.ExternalID, err)
	}
	mapping.RemoteVersion = remoteVersion
	return nil
}

func (w *Worker) recordACLSyncAudit(ctx context.Context, exec *syncExecution) error {
	if !hasTableCached(w.db, &models.AuditLog{}, "audit_logs") {
		return nil
	}
	return tenantdb.InTx(ctx, w.db, exec.connector.TenantID, func(tx *gorm.DB) error {
		return tx.Create(&models.AuditLog{
			TenantID:     exec.connector.TenantID,
			ActorID:      exec.connector.CreatedBy,
			Action:       "connector_acl_synced",
			ResourceType: "connector",
			ResourceID:   exec.connector.ID,
			Allowed:      true,
			Reason:       fmt.Sprintf("mode=%s;run=%s;unmapped=%d", exec.config.ACLMode, exec.run.ID, len(exec.state.UnmappedKeys)),
			RequestID:    exec.run.ID,
		}).Error
	})
}

func (w *Worker) advanceCursor(ctx context.Context, exec *syncExecution, index int) error {
	exec.state.Position = index + 1
	return w.saveProgress(ctx, exec.connector.TenantID, exec.run.ID, exec.run.Attempts, exec.state, exec.counters, exec.summary)
}

func (w *Worker) recordItemFailure(ctx context.Context, exec *syncExecution, index int, externalID string, err error) error {
	exec.counters.failed++
	exec.summary = appendSummary(exec.summary, externalID, err)
	return w.advanceCursor(ctx, exec, index)
}

func (w *Worker) persistSyncedMapping(ctx context.Context, exec *syncExecution, item ManifestItem, filename, contentHash, aclHash string, itemGrants []resolvedGrant, result ingestion.UploadResult, index int, mapping *models.ConnectorItem, mappings map[string]*models.ConnectorItem) error {
	created := mapping == nil || mapping.DocumentID == nil
	itemNow := time.Now().UTC()
	documentID := result.Document.ID
	versionID := result.Version.ID
	row := models.ConnectorItem{
		TenantID: exec.connector.TenantID, ConnectorID: exec.connector.ID, ExternalID: item.ExternalID,
		RemotePath: filename, RemoteVersion: item.Version, ContentHash: contentHash, ACLHash: aclHash,
		DocumentID: &documentID, DocumentVersionID: &versionID, Status: ItemActive, LastSyncedAt: &itemNow,
	}
	if created {
		exec.counters.created++
	} else {
		exec.counters.updated++
	}
	delete(exec.state.PolicyBlockedItems, item.ExternalID)
	exec.state.Position = index + 1
	var aclChanged bool
	err := tenantdb.InTx(ctx, w.db, exec.connector.TenantID, func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "connector_id"}, {Name: "external_id"}},
			DoUpdates: clause.AssignmentColumns([]string{
				"remote_path", "remote_version", "content_hash", "acl_hash", "document_id", "document_version_id",
				"status", "last_synced_at", "tombstoned_at", "updated_at",
			}),
		}).Create(&row).Error; err != nil {
			return err
		}
		if exec.config.ACLMode == ACLModeSourceItemACL {
			var aclErr error
			aclChanged, aclErr = reconcileDocumentSourceACLsTx(tx, exec.connector.TenantID, exec.connector.KnowledgeBaseID, exec.connector.ID, documentID, itemGrants, itemNow)
			if aclErr != nil {
				return aclErr
			}
		}
		return w.saveProgressTx(tx, exec.connector.TenantID, exec.run.ID, exec.run.Attempts, exec.state, exec.counters, exec.summary)
	})
	if err != nil {
		if errors.Is(err, errSyncLeaseLost) {
			return err
		}
		return fmt.Errorf("record connector item %q: %w", item.ExternalID, err)
	}
	if aclChanged {
		exec.aclChanged = true
		// NEW-P0-6: Refresh external search indexes (OpenSearch) after
		// persistSyncedMapping commits source_acl_enforced / document_source_acls
		// changes so live EVIDENCE_READY documents never serve stale ACL flags.
		if w.ingestion != nil && documentID != "" {
			w.ingestion.SyncDocumentIndex(ctx, exec.connector.TenantID, documentID)
		}
	}
	stored := row
	mappings[item.ExternalID] = &stored
	return nil
}

func cloneStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func policyBlockFingerprint(version, contentHash string) string {
	v := strings.TrimSpace(version)
	h := strings.TrimSpace(contentHash)
	if v != "" && h != "" {
		return v + ":" + h
	}
	if h != "" {
		return h
	}
	return v
}

func (w *Worker) loadKnownPolicyBlocked(ctx context.Context, exec *syncExecution) map[string]string {
	known := map[string]string{}
	if w.db != nil {
		var prev models.SyncRun
		err := tenantdb.MustScoped(w.db.WithContext(ctx), exec.connector.TenantID).
			Select("cursor").
			Where("connector_id = ? AND id <> ? AND status IN ?",
				exec.connector.ID, exec.run.ID, []string{StatusSucceeded, StatusPartial, StatusFailed}).
			Order("finished_at DESC, created_at DESC, id DESC").
			First(&prev).Error
		if err == nil {
			prevState := decodeCursor(prev.Cursor)
			for id, fp := range prevState.PolicyBlockedItems {
				if trimmedID, trimmedFP := strings.TrimSpace(id), strings.TrimSpace(fp); trimmedID != "" && trimmedFP != "" {
					known[trimmedID] = trimmedFP
				}
			}
		}
	}
	for id, fp := range exec.state.PolicyBlockedItems {
		if trimmedID, trimmedFP := strings.TrimSpace(id), strings.TrimSpace(fp); trimmedID != "" && trimmedFP != "" {
			known[trimmedID] = trimmedFP
		}
	}
	return known
}

func (w *Worker) loadKnownLegalHeld(ctx context.Context, exec *syncExecution) map[string]struct{} {
	known := make(map[string]struct{}, len(exec.state.LegalHeldExternalIDs))
	for _, id := range exec.state.LegalHeldExternalIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			known[trimmed] = struct{}{}
		}
	}
	if w.db != nil {
		var prev models.SyncRun
		err := tenantdb.MustScoped(w.db.WithContext(ctx), exec.connector.TenantID).
			Select("cursor").
			Where("connector_id = ? AND id <> ? AND status IN ?",
				exec.connector.ID, exec.run.ID, []string{StatusSucceeded, StatusPartial, StatusFailed}).
			Order("finished_at DESC, created_at DESC, id DESC").
			First(&prev).Error
		if err == nil {
			prevState := decodeCursor(prev.Cursor)
			for _, id := range prevState.LegalHeldExternalIDs {
				if trimmed := strings.TrimSpace(id); trimmed != "" {
					known[trimmed] = struct{}{}
				}
			}
		}
	}
	return known
}

func sortedStringSet(set map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (w *Worker) reconcileTombstones(ctx context.Context, exec *syncExecution, manifest Manifest, mappings map[string]*models.ConnectorItem) error {
	explicitDeletes := make(map[string]struct{}, len(manifest.DeletedExternalIDs))
	for _, rawID := range manifest.DeletedExternalIDs {
		if id := strings.TrimSpace(rawID); id != "" {
			explicitDeletes[id] = struct{}{}
		}
	}
	present := make(map[string]struct{}, len(manifest.Items))
	for _, item := range manifest.Items {
		if item.Deleted {
			explicitDeletes[item.ExternalID] = struct{}{}
			continue
		}
		if _, explicitlyDeleted := explicitDeletes[item.ExternalID]; !explicitlyDeleted {
			present[item.ExternalID] = struct{}{}
		}
	}
	knownLegalHeld := w.loadKnownLegalHeld(ctx, exec)
	stillHeld := make(map[string]struct{}, len(knownLegalHeld))
	skipImplicitTombstones := manifest.Truncated || strings.EqualFold(strings.TrimSpace(manifest.SyncMode), SyncModeIncremental)
	if skipImplicitTombstones {
		// Retain known legal-held tombstones for items not explicitly re-added
		// in this incremental/truncated slice so a later full sync does not
		// re-escalate already-known legal-held items as failures.
		for id := range knownLegalHeld {
			if _, reappeared := present[id]; reappeared {
				continue
			}
			if m := mappings[id]; m != nil && m.Status == ItemActive {
				stillHeld[id] = struct{}{}
			}
		}
		exec.state.LegalHeldExternalIDs = sortedStringSet(stillHeld)
		// Carry forward known policy-blocked items not present or explicitly
		// deleted in this incremental/truncated slice so subsequent syncs do
		// not lose track of previously blocked items and re-escalate them.
		for id, fp := range exec.knownPolicyBlocked {
			if _, reappeared := present[id]; reappeared {
				continue
			}
			if _, deleted := explicitDeletes[id]; deleted {
				continue
			}
			if m := mappings[id]; m != nil && m.Status == ItemTombstoned {
				continue
			}
			if exec.state.PolicyBlockedItems == nil {
				exec.state.PolicyBlockedItems = map[string]string{}
			}
			if _, exists := exec.state.PolicyBlockedItems[id]; !exists {
				exec.state.PolicyBlockedItems[id] = fp
			}
		}
		slog.Warn("datasource worker skipping implicit tombstone reconciliation",
			"tenant_id", exec.connector.TenantID,
			"connector_id", exec.connector.ID,
			"run_id", exec.run.ID,
			"truncated", manifest.Truncated,
			"sync_mode", manifest.SyncMode,
			"items", len(manifest.Items),
			"explicit_deletes", len(explicitDeletes))
		if len(explicitDeletes) == 0 {
			return nil
		}
	}
	exec.state.Phase = cursorPhaseTombstones
	exec.state.Position = len(manifest.Items)
	if err := w.saveProgress(ctx, exec.connector.TenantID, exec.run.ID, exec.run.Attempts, exec.state, exec.counters, exec.summary); err != nil {
		return err
	}
	hasSourceACLTable := hasTableCached(w.db, &models.DocumentSourceACL{}, "document_source_acls")
	for _, mapping := range mappings {
		if mapping == nil || mapping.Status != ItemActive {
			continue
		}
		if skipImplicitTombstones {
			if _, explicitlyDeleted := explicitDeletes[mapping.ExternalID]; !explicitlyDeleted {
				continue
			}
		} else if _, exists := present[mapping.ExternalID]; exists {
			continue
		}
		if cancelled, err := w.cancelRequested(ctx, exec.connector.TenantID, exec.run.ID); err != nil {
			return err
		} else if cancelled {
			if err := w.finishRun(ctx, exec.connector, exec.run, StatusCancelled, exec.state, exec.counters, appendSummary(exec.summary, "", "cancelled by operator"), false); err != nil {
				return err
			}
			return errSyncCancelled
		}
		itemNow := time.Now().UTC()
		var (
			sourceACLDeleted bool
			tombstonedDoc    *models.Document
			blockedHold      *ingestion.LegalHoldMatch
		)
		// The document soft-delete, source ACL cleanup, and mapping transition
		// share one tenant-scoped transaction: a crash can leave neither or
		// both, never a tombstoned document with an ACTIVE mapping or stale
		// source ACL rows. External index deletion and blocked-deletion audit
		// logging run strictly AFTER InTx exits so rollback never split-brains
		// OpenSearch or deadlocks a saturated DB connection pool.
		err := tenantdb.InTx(ctx, w.db, exec.connector.TenantID, func(tx *gorm.DB) error {
			tombstonedDoc = nil
			blockedHold = nil
			sourceACLDeleted = false
			if mapping.DocumentID != nil && *mapping.DocumentID != "" {
				var tombErr error
				tombstonedDoc, blockedHold, tombErr = w.ingestion.TombstoneExternalTx(tx, ctx, exec.connector.TenantID, *mapping.DocumentID, exec.connector.CreatedBy)
				if tombErr != nil && !errors.Is(tombErr, apperror.ErrNotFound) {
					return fmt.Errorf("tombstone document for %q: %w", mapping.ExternalID, tombErr)
				}
				if hasSourceACLTable {
					del := tenantdb.MustScoped(tx, exec.connector.TenantID).
						Where("document_id = ? AND connector_id = ?", *mapping.DocumentID, exec.connector.ID).
						Delete(&models.DocumentSourceACL{})
					if del.Error != nil {
						return fmt.Errorf("delete tombstoned document source acls for %q: %w", mapping.ExternalID, del.Error)
					}
					if del.RowsAffected > 0 {
						sourceACLDeleted = true
					}
				}
			}
			if err := tenantdb.MustScoped(tx, exec.connector.TenantID).
				Model(&models.ConnectorItem{}).
				Where("id = ? AND status = ?", mapping.ID, ItemActive).
				Updates(map[string]any{"status": ItemTombstoned, "tombstoned_at": &itemNow, "updated_at": itemNow}).Error; err != nil {
				return err
			}
			nextCounters := exec.counters
			nextCounters.deleted++
			return w.saveProgressTx(tx, exec.connector.TenantID, exec.run.ID, exec.run.Attempts, exec.state, nextCounters, exec.summary)
		})
		if err != nil && blockedHold != nil && tombstonedDoc != nil {
			w.ingestion.RecordLegalHoldBlocked(ctx, *tombstonedDoc, blockedHold, exec.connector.CreatedBy, "delete", "", "", "", "connector")
		}
		if err == nil && tombstonedDoc != nil {
			if finErr := w.ingestion.FinalizeTombstone(ctx, tombstonedDoc); finErr != nil {
				slog.Warn("datasource finalize tombstone failed",
					"tenant_id", exec.connector.TenantID,
					"connector_id", exec.connector.ID,
					"document_id", tombstonedDoc.ID,
					"error", finErr)
			}
		}
		if err != nil {
			if errors.Is(err, errSyncLeaseLost) {
				return err
			}
			// B32 legal hold protects the document from external deletion.
			// Record an item-level failure on the first encounter so operators
			// are alerted; on subsequent runs while the hold stays active,
			// skip duplicate failure escalation so the connector does not fail
			// forever (or block cursor advancement) while still tombstoning
			// automatically once the hold is released.
			if errors.Is(err, apperror.ErrLegalHoldActive) {
				stillHeld[mapping.ExternalID] = struct{}{}
				exec.state.LegalHeldExternalIDs = sortedStringSet(stillHeld)
				if _, alreadyKnown := knownLegalHeld[mapping.ExternalID]; alreadyKnown {
					exec.counters.skipped++
					slog.Info("datasource worker skipping already-known legal-held tombstone",
						"tenant_id", exec.connector.TenantID,
						"connector_id", exec.connector.ID,
						"run_id", exec.run.ID,
						"external_id", mapping.ExternalID)
				} else {
					exec.counters.failed++
					exec.summary = appendSummary(exec.summary, mapping.ExternalID, apperror.CodeLegalHoldActive)
				}
				if saveErr := w.saveProgress(ctx, exec.connector.TenantID, exec.run.ID, exec.run.Attempts, exec.state, exec.counters, exec.summary); saveErr != nil {
					return saveErr
				}
				continue
			}
			return fmt.Errorf("tombstone connector item %q: %w", mapping.ExternalID, err)
		}
		delete(stillHeld, mapping.ExternalID)
		delete(exec.state.PolicyBlockedItems, mapping.ExternalID)
		exec.counters.deleted++
		mapping.Status = ItemTombstoned
		if sourceACLDeleted || exec.config.ACLMode == ACLModeSourceItemACL {
			exec.aclChanged = true
		}
	}
	exec.state.LegalHeldExternalIDs = sortedStringSet(stillHeld)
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
	err := tenantdb.InTx(ctx, w.db, connector.TenantID, func(tx *gorm.DB) error {
		query := tenantdb.MustScoped(tx, connector.TenantID).
			Model(&models.SyncRun{}).
			Where("id = ? AND status IN ?", run.ID, []string{StatusPending, StatusRunning})
		if run.Status == StatusRunning {
			query = query.Where("attempts = ?", run.Attempts)
		}
		res := query.Updates(updates)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return nil
		}
		return tenantdb.MustScoped(tx, connector.TenantID).
			Model(&models.Connector{}).
			Where("id = ?", connector.ID).
			Updates(connectorUpdates).Error
	})
	if err != nil {
		return fmt.Errorf("finish sync run: %w", err)
	}
	return nil
}

func (w *Worker) saveProgress(ctx context.Context, tenantID, runID string, attempts int, state cursorState, counters syncCounters, summary string) error {
	return tenantdb.InTx(ctx, w.db, tenantID, func(tx *gorm.DB) error {
		return w.saveProgressTx(tx, tenantID, runID, attempts, state, counters, summary)
	})
}

func (w *Worker) saveProgressTx(tx *gorm.DB, tenantID, runID string, attempts int, state cursorState, counters syncCounters, summary string) error {
	now := time.Now().UTC()
	lease := now.Add(syncLease)
	res := tenantdb.MustScoped(tx, tenantID).
		Model(&models.SyncRun{}).
		Where("id = ? AND status = ? AND attempts = ?", runID, StatusRunning, attempts).
		Updates(map[string]any{
			"items_total": counters.total, "items_created": counters.created, "items_updated": counters.updated,
			"items_deleted": counters.deleted, "items_skipped": counters.skipped, "items_failed": counters.failed,
			"error_summary": truncate(summary, 4000), "cursor": encodeCursor(state), "lease_until": &lease, "updated_at": now,
		})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return errSyncLeaseLost
	}
	return nil
}

func (w *Worker) cancelRequested(ctx context.Context, tenantID, runID string) (bool, error) {
	var requested bool
	if err := tenantdb.MustScoped(w.db.WithContext(ctx), tenantID).Model(&models.SyncRun{}).Select("cancel_requested").Where("id = ?", runID).Scan(&requested).Error; err != nil {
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

func (w *Worker) loadMappings(ctx context.Context, tenantID, connectorID string) (map[string]*models.ConnectorItem, error) {
	var rows []models.ConnectorItem
	if err := tenantdb.MustScoped(w.db.WithContext(ctx), tenantID).Where("connector_id = ?", connectorID).Find(&rows).Error; err != nil {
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
// failures. A quota, policy/legal-hold, or validation error will not resolve
// on retry, but a database or object-storage error should abort the attempt
// and preserve the cursor for a later retry.
func terminalIngestError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, apperror.ErrQuotaExceeded) ||
		errors.Is(err, apperror.ErrNotFound) ||
		errors.Is(err, apperror.ErrForbidden) ||
		errors.Is(err, apperror.ErrLegalHoldActive) ||
		errors.Is(err, apperror.ErrDLPBlocked) ||
		apperror.IsTerminal(err) {
		return true
	}
	message := err.Error()
	return strings.Contains(message, "unsupported mime type") || strings.Contains(message, "exceeds maximum size") ||
		strings.Contains(message, "is required") || strings.Contains(message, "must not be")
}
