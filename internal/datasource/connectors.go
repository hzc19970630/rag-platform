package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

// ConnectorManager owns one slice of the datasource use cases and shares the
// service dependencies through the embedded service.
type ConnectorManager struct{ *Service }

func (s *ConnectorManager) Create(ctx context.Context, principal authz.Principal, knowledgeBaseID string, input CreateConnectorInput) (ConnectorView, error) {
	if err := s.authz.RequireTenantOperator(ctx, principal); err != nil {
		return ConnectorView{}, err
	}
	if _, err := s.authorizedKnowledgeBase(ctx, principal, knowledgeBaseID, "write"); err != nil {
		return ConnectorView{}, err
	}
	name := strings.TrimSpace(input.Name)
	if name == "" {
		return ConnectorView{}, apperror.Invalidf("connector name is required")
	}
	if len(name) > 255 {
		return ConnectorView{}, apperror.Invalidf("connector name must be at most 255 characters")
	}
	connectorType := strings.TrimSpace(input.Type)
	if connectorType == "" {
		connectorType = TypeHTTPManifest
	}
	port, ok := ConnectorFor(connectorType)
	if !ok {
		return ConnectorView{}, apperror.Invalidf("unsupported connector type")
	}
	config, err := port.NormalizeConfig(input.Config, s.maxItemsLimit)
	if err != nil {
		return ConnectorView{}, err
	}
	if config.ACLMode == ACLModeSourceItemACL {
		if desc, ok := connectorDescriptorFor(connectorType); ok && !desc.SupportsSourceACL {
			return ConnectorView{}, apperror.Invalidf("connector type %q does not support source_item_acl mode", connectorType)
		}
	}
	if err := s.validateTargetFolder(ctx, principal.TenantID, knowledgeBaseID, config.TargetFolderID); err != nil {
		return ConnectorView{}, err
	}
	if err := s.validateACLMappingTargets(ctx, principal.TenantID, config.ACLMapping); err != nil {
		return ConnectorView{}, err
	}
	if input.SyncIntervalSeconds < 0 || input.SyncIntervalSeconds > 30*24*60*60 {
		return ConnectorView{}, apperror.Invalidf("sync interval must be between 0 and 30 days")
	}
	credentialRef, err := s.sealCredential(port, input.Credential)
	if err != nil {
		return ConnectorView{}, err
	}
	id, err := newID("conn")
	if err != nil {
		return ConnectorView{}, err
	}
	encodedConfig, err := json.Marshal(config)
	if err != nil {
		return ConnectorView{}, err
	}
	enabled := true
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	now := time.Now()
	connector := models.Connector{
		ID: id, TenantID: principal.TenantID, KnowledgeBaseID: knowledgeBaseID, Name: name, Type: connectorType,
		Config: string(encodedConfig), CredentialRef: credentialRef, Enabled: enabled,
		SyncIntervalSeconds: input.SyncIntervalSeconds, CreatedBy: principal.SubjectID,
	}
	if input.SyncIntervalSeconds > 0 {
		next := now.Add(time.Duration(input.SyncIntervalSeconds) * time.Second)
		connector.NextSyncAt = &next
	}
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Create(&connector).Error; err != nil {
		if isUniqueViolation(err) {
			return ConnectorView{}, fmt.Errorf("%w: a connector with this name already exists", apperror.ErrConflict)
		}
		return ConnectorView{}, fmt.Errorf("create connector: %w", err)
	}
	if err := s.audit(ctx, principal, "write", connector.ID, "connector_created"); err != nil {
		return ConnectorView{}, err
	}
	return connectorView(connector), nil
}

func (s *ConnectorManager) List(ctx context.Context, principal authz.Principal, knowledgeBaseID string) ([]ConnectorView, error) {
	if err := s.authz.RequireTenantOperator(ctx, principal); err != nil {
		return nil, err
	}
	if _, err := s.authorizedKnowledgeBase(ctx, principal, knowledgeBaseID, "read"); err != nil {
		return nil, err
	}
	var rows []models.Connector
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("knowledge_base_id = ?", knowledgeBaseID).Order("created_at DESC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list connectors: %w", err)
	}
	views := make([]ConnectorView, 0, len(rows))
	for _, row := range rows {
		views = append(views, connectorView(row))
	}
	return views, nil
}

func (s *ConnectorManager) Get(ctx context.Context, principal authz.Principal, connectorID string) (ConnectorView, error) {
	if err := s.authz.RequireTenantOperator(ctx, principal); err != nil {
		return ConnectorView{}, err
	}
	connector, err := s.authorizedConnector(ctx, principal, connectorID, "read")
	if err != nil {
		return ConnectorView{}, err
	}
	return connectorView(connector), nil
}

func (s *ConnectorManager) Update(ctx context.Context, principal authz.Principal, connectorID string, input UpdateConnectorInput) (ConnectorView, error) {
	if err := s.authz.RequireTenantOperator(ctx, principal); err != nil {
		return ConnectorView{}, err
	}
	connector, err := s.authorizedConnector(ctx, principal, connectorID, "write")
	if err != nil {
		return ConnectorView{}, err
	}
	updates := map[string]any{"updated_at": time.Now()}
	if input.Name != nil {
		name := strings.TrimSpace(*input.Name)
		if name == "" {
			return ConnectorView{}, apperror.Invalidf("connector name cannot be empty")
		}
		if len(name) > 255 {
			return ConnectorView{}, apperror.Invalidf("connector name must be at most 255 characters")
		}
		updates["name"] = name
	}
	port, ok := ConnectorFor(connector.Type)
	if !ok {
		return ConnectorView{}, apperror.Invalidf("unsupported connector type")
	}
	prevConfig := decodeConfig(connector.Config)
	var revokeManagedFolderACLs bool
	var clearSourceItemACLs bool
	if input.Config != nil {
		config, err := port.NormalizeConfig(*input.Config, s.maxItemsLimit)
		if err != nil {
			return ConnectorView{}, err
		}
		if config.ACLMode == ACLModeSourceItemACL {
			if desc, ok := connectorDescriptorFor(connector.Type); ok && !desc.SupportsSourceACL {
				return ConnectorView{}, apperror.Invalidf("connector type %q does not support source_item_acl mode", connector.Type)
			}
		}
		if err := s.validateTargetFolder(ctx, principal.TenantID, connector.KnowledgeBaseID, config.TargetFolderID); err != nil {
			return ConnectorView{}, err
		}
		if err := s.validateACLMappingTargets(ctx, principal.TenantID, config.ACLMapping); err != nil {
			return ConnectorView{}, err
		}
		if prevConfig.ACLMode == ACLModeExternalGroupMapping &&
			(config.ACLMode != ACLModeExternalGroupMapping || config.TargetFolderID != prevConfig.TargetFolderID) {
			revokeManagedFolderACLs = true
		}
		if prevConfig.ACLMode == ACLModeSourceItemACL && config.ACLMode != ACLModeSourceItemACL {
			clearSourceItemACLs = true
		}
		encoded, err := json.Marshal(config)
		if err != nil {
			return ConnectorView{}, err
		}
		updates["config"] = string(encoded)
	}
	if input.Credential != nil {
		credentialRef, err := s.sealCredential(port, input.Credential)
		if err != nil {
			return ConnectorView{}, err
		}
		updates["credential_ref"] = credentialRef
	}
	effectiveInterval := connector.SyncIntervalSeconds
	if input.SyncIntervalSeconds != nil {
		interval := *input.SyncIntervalSeconds
		if interval < 0 || interval > 30*24*60*60 {
			return ConnectorView{}, apperror.Invalidf("sync interval must be between 0 and 30 days")
		}
		effectiveInterval = interval
		updates["sync_interval_seconds"] = interval
		if interval == 0 {
			updates["next_sync_at"] = nil
		} else {
			next := time.Now().Add(time.Duration(interval) * time.Second)
			updates["next_sync_at"] = &next
		}
	}
	if input.Enabled != nil {
		updates["enabled"] = *input.Enabled
		if !*input.Enabled {
			updates["next_sync_at"] = nil
		} else if effectiveInterval > 0 && connector.NextSyncAt == nil && input.SyncIntervalSeconds == nil {
			next := time.Now().Add(time.Duration(effectiveInterval) * time.Second)
			updates["next_sync_at"] = &next
		}
	}
	var (
		aclChanged        bool
		sourceACLResyncID []string
	)
	now := time.Now().UTC()
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		aclChanged = false
		sourceACLResyncID = nil
		if revokeManagedFolderACLs || clearSourceItemACLs {
			var active int64
			if err := tenantdb.MustScoped(tx, principal.TenantID).
				Model(&models.SyncRun{}).
				Where("connector_id = ? AND status IN ?", connector.ID, []string{StatusPending, StatusRunning}).
				Count(&active).Error; err != nil {
				return fmt.Errorf("check active sync runs: %w", err)
			}
			if active > 0 {
				return fmt.Errorf("%w: cancel the active sync run before changing connector ACL settings", apperror.ErrConflict)
			}
		}
		if err := tenantdb.MustScoped(tx, principal.TenantID).
			Model(&models.Connector{}).
			Where("id = ?", connector.ID).
			Updates(updates).Error; err != nil {
			return err
		}
		if revokeManagedFolderACLs {
			removed, revErr := revokeConnectorFolderACLsTx(tx, principal.TenantID, connector.ID)
			if revErr != nil {
				return revErr
			}
			if removed > 0 {
				aclChanged = true
			}
		}
		if clearSourceItemACLs {
			cleared, docIDs, clearErr := clearConnectorSourceACLsTx(tx, principal.TenantID, connector.ID, now)
			if clearErr != nil {
				return clearErr
			}
			if cleared {
				aclChanged = true
			}
			sourceACLResyncID = docIDs
		}
		return nil
	}); err != nil {
		if errors.Is(err, apperror.ErrConflict) {
			return ConnectorView{}, err
		}
		if isUniqueViolation(err) {
			return ConnectorView{}, fmt.Errorf("%w: a connector with this name already exists", apperror.ErrConflict)
		}
		return ConnectorView{}, fmt.Errorf("update connector: %w", err)
	}
	if aclChanged && s.authz != nil {
		if bumpErr := s.authz.BumpRevision(ctx, principal.TenantID); bumpErr != nil {
			slog.Warn("datasource connector update failed to bump authz revision",
				"tenant_id", principal.TenantID,
				"connector_id", connector.ID,
				"error", bumpErr)
		}
	}
	auditErr := s.audit(ctx, principal, "write", connector.ID, "connector_updated")
	var updated models.Connector
	var loadErr error
	if auditErr == nil {
		updated, loadErr = s.loadConnector(ctx, principal.TenantID, connector.ID)
	}
	if len(sourceACLResyncID) > 0 && s.ingestion != nil {
		// NEW-P0-6: Refresh external search indexes (OpenSearch) so cleared
		// source_acl_enforced / allowed_principals take effect immediately
		// rather than permanently locking out documents in OpenSearch.
		// Detach request cancellation with a bounded timeout so client
		// disconnects after DB commit cannot strand OpenSearch state, and run
		// after audit/load so slow external index I/O cannot drop the audit log.
		syncCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		for idx, docID := range sourceACLResyncID {
			if syncCtx.Err() != nil {
				slog.Warn("datasource connector source-acl index resync timed out",
					"tenant_id", principal.TenantID,
					"connector_id", connector.ID,
					"remaining", len(sourceACLResyncID)-idx,
					"error", syncCtx.Err())
				break
			}
			s.ingestion.SyncDocumentIndex(syncCtx, principal.TenantID, docID)
		}
	}
	if auditErr != nil {
		return ConnectorView{}, auditErr
	}
	if loadErr != nil {
		return ConnectorView{}, loadErr
	}
	return connectorView(updated), nil
}

func (s *ConnectorManager) Delete(ctx context.Context, principal authz.Principal, connectorID string) error {
	if err := s.authz.RequireTenantOperator(ctx, principal); err != nil {
		return err
	}
	connector, err := s.authorizedConnector(ctx, principal, connectorID, "delete")
	if err != nil {
		return err
	}
	// Atomically verify no active sync runs exist, revoke connector-managed
	// folder grants, and delete the connector (shrinking access, fail-closed)
	// while intentionally preserving document_source_acls so previously synced
	// confidential docs never become public.
	var removed int64
	if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		var active int64
		if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.SyncRun{}).
			Where("connector_id = ? AND status IN ?", connector.ID, []string{StatusPending, StatusRunning}).
			Count(&active).Error; err != nil {
			return fmt.Errorf("check active sync runs: %w", err)
		}
		if active > 0 {
			return fmt.Errorf("%w: cancel the active sync run before deleting the connector", apperror.ErrConflict)
		}
		var revErr error
		removed, revErr = revokeConnectorFolderACLsTx(tx, principal.TenantID, connector.ID)
		if revErr != nil {
			return revErr
		}
		return tenantdb.MustScoped(tx, principal.TenantID).Delete(&models.Connector{}, "id = ?", connector.ID).Error
	}); err != nil {
		if errors.Is(err, apperror.ErrConflict) {
			return err
		}
		return fmt.Errorf("delete connector: %w", err)
	}
	if removed > 0 && s.authz != nil {
		if bumpErr := s.authz.BumpRevision(ctx, principal.TenantID); bumpErr != nil {
			slog.Warn("datasource connector delete failed to bump authz revision",
				"tenant_id", principal.TenantID,
				"connector_id", connector.ID,
				"error", bumpErr)
		}
	}
	return s.audit(ctx, principal, "delete", connector.ID, "connector_deleted")
}

// ListTypes returns every registered built-in and independently loaded
// external connector plugin type with capability metadata.
func (s *ConnectorManager) ListTypes() []ConnectorDescriptor {
	return ConnectorDescriptors()
}

func (s *ConnectorManager) Permissions(ctx context.Context, principal authz.Principal, connectorID string) (PermissionMappingView, error) {
	if err := s.authz.RequireTenantOperator(ctx, principal); err != nil {
		return PermissionMappingView{}, err
	}
	connector, err := s.authorizedConnector(ctx, principal, connectorID, "read")
	if err != nil {
		return PermissionMappingView{}, err
	}
	var knowledgeBase models.KnowledgeBase
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", connector.KnowledgeBaseID).First(&knowledgeBase).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return PermissionMappingView{}, apperror.ErrNotFound
		}
		return PermissionMappingView{}, fmt.Errorf("load knowledge base: %w", err)
	}
	var members []models.KnowledgeBaseMember
	if err := s.db.WithContext(ctx).Where("knowledge_base_id = ?", connector.KnowledgeBaseID).Order("user_id").Find(&members).Error; err != nil {
		return PermissionMappingView{}, fmt.Errorf("list knowledge base members: %w", err)
	}
	config := decodeConfig(connector.Config)
	aclMode := config.ACLMode
	if aclMode == "" {
		aclMode = ACLModeKnowledgeBase
	}
	views := make([]PermissionMemberView, 0, len(members))
	for _, member := range members {
		views = append(views, PermissionMemberView{UserID: member.UserID, Role: member.Role})
	}

	sourceACL := "none"
	effectiveACL := "knowledge_base_members"
	switch aclMode {
	case ACLModeExternalGroupMapping:
		sourceACL = ACLModeExternalGroupMapping
		effectiveACL = "folder_acl_entries"
	case ACLModeSourceItemACL:
		sourceACL = ACLModeSourceItemACL
		effectiveACL = "document_source_acls"
	default:
		if config.TargetFolderID != "" {
			effectiveACL = "knowledge_base_and_folder_acl"
		}
	}

	resp := PermissionMappingView{
		ConnectorID:     connector.ID,
		KnowledgeBaseID: connector.KnowledgeBaseID,
		SourceACL:       sourceACL,
		EffectiveACL:    effectiveACL,
		ACLMode:         aclMode,
		ACLVersion:      knowledgeBase.ACLVersion,
		TargetFolderID:  config.TargetFolderID,
		Members:         views,
	}

	if hasTableCached(s.db, &models.FolderACLEntry{}, "folder_acl_entries") {
		var managed []models.FolderACLEntry
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
			Where("source_connector_id = ?", connector.ID).
			Order("folder_id, principal_type, principal_id").
			Find(&managed).Error; err == nil && len(managed) > 0 {
			resolver, _ := loadTenantPrincipalResolver(ctx, s.db, principal.TenantID)
			grants := make([]ManagedFolderGrantView, 0, len(managed))
			for _, row := range managed {
				pType := row.EffectivePrincipalType()
				pID := row.EffectivePrincipalID()
				pName := ""
				if resolver != nil {
					switch pType {
					case models.FolderACLPrincipalUser:
						pName = resolver.userNameByID[pID]
					case models.FolderACLPrincipalDepartment:
						pName = resolver.deptByID[pID]
					case models.FolderACLPrincipalGroup:
						pName = resolver.groupByID[pID]
					}
				}
				grants = append(grants, ManagedFolderGrantView{
					FolderID:      row.FolderID,
					PrincipalType: pType,
					PrincipalID:   pID,
					PrincipalName: pName,
					Role:          row.Role,
					ExternalKey:   row.ExternalKey,
				})
			}
			resp.ManagedFolderGrants = grants
		}
	}

	if aclMode == ACLModeSourceItemACL && hasTableCached(s.db, &models.DocumentSourceACL{}, "document_source_acls") {
		summary := &ItemACLSummaryView{}
		if err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
			if err := tx.Table("connector_items ci").
				Joins("JOIN documents d ON d.id = ci.document_id AND d.tenant_id = ci.tenant_id AND d.deleted_at IS NULL AND d.source_acl_enforced = ?", true).
				Where("ci.tenant_id = ? AND ci.connector_id = ? AND ci.status = ? AND ci.document_id IS NOT NULL", principal.TenantID, connector.ID, ItemActive).
				Count(&summary.EnforcedDocuments).Error; err != nil {
				return err
			}
			activeACLBase := func() *gorm.DB {
				return tx.Table("document_source_acls dsa").
					Joins("JOIN documents d ON d.id = dsa.document_id AND d.tenant_id = dsa.tenant_id AND d.deleted_at IS NULL AND d.source_acl_enforced = ?", true).
					Where("dsa.tenant_id = ? AND dsa.connector_id = ?", principal.TenantID, connector.ID)
			}
			var grantCount int64
			_ = activeACLBase().Count(&grantCount).Error
			summary.TotalGrants = grantCount
			var grantedDocs int64
			_ = activeACLBase().Select("COUNT(DISTINCT dsa.document_id)").Scan(&grantedDocs).Error
			if summary.EnforcedDocuments > grantedDocs {
				summary.UnmappedDocuments = summary.EnforcedDocuments - grantedDocs
			}
			var distinctPrincipals int64
			_ = activeACLBase().Select("COUNT(DISTINCT dsa.principal_type || ':' || dsa.principal_id)").Scan(&distinctPrincipals).Error
			summary.DistinctPrincipals = distinctPrincipals
			return nil
		}); err == nil {
			resp.ItemACLSummary = summary
		}
	}

	// Surface bounded unmapped external keys from the latest sync run cursor.
	var lastRun models.SyncRun
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Where("connector_id = ?", connector.ID).
		Order("created_at DESC").
		First(&lastRun).Error; err == nil {
		state := decodeCursor(lastRun.Cursor)
		if len(state.UnmappedKeys) > 0 {
			resp.UnmappedKeys = state.UnmappedKeys
		}
	}
	return resp, nil
}

// Test probes connectivity and basic listing permissions for an existing
// connector using its stored encrypted credential without modifying any data.
func (s *ConnectorManager) Test(ctx context.Context, principal authz.Principal, connectorID string) (TestResult, error) {
	if err := s.authz.RequireTenantOperator(ctx, principal); err != nil {
		return TestResult{}, err
	}
	connector, err := s.authorizedConnector(ctx, principal, connectorID, "write")
	if err != nil {
		return TestResult{}, err
	}
	port, ok := ConnectorFor(connector.Type)
	if !ok {
		return TestResult{}, apperror.Invalidf("unsupported connector type")
	}
	config, err := port.NormalizeConfig(decodeConfig(connector.Config), s.maxItemsLimit)
	if err != nil {
		return TestResult{}, err
	}
	credential, err := s.worker.decryptCredential(connector.CredentialRef)
	if err != nil {
		return TestResult{}, fmt.Errorf("decrypt connector credential: %w", err)
	}
	if err := port.ValidateCredential(credential); err != nil {
		return TestResult{}, err
	}
	testCtx := tenantdb.WithTenant(ctx, connector.TenantID)
	result, err := port.TestConnection(testCtx, s.fetcher, connector.ID, config, credential)
	if err != nil {
		return TestResult{}, err
	}
	_ = s.audit(ctx, principal, "test", connector.ID, fmt.Sprintf("connector_tested:ok=%t;samples=%d", result.OK, result.SampleCount))
	return result, nil
}

func (s *ConnectorManager) validateTargetFolder(ctx context.Context, tenantID, knowledgeBaseID, folderID string) error {
	if strings.TrimSpace(folderID) == "" {
		return nil
	}
	var count int64
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		Model(&models.Folder{}).
		Where("knowledge_base_id = ? AND id = ?", knowledgeBaseID, folderID).
		Count(&count).Error; err != nil {
		return fmt.Errorf("verify target folder: %w", err)
	}
	if count == 0 {
		return apperror.Invalidf("targetFolderId %q does not exist in this knowledge base", folderID)
	}
	return nil
}

func (s *ConnectorManager) validateACLMappingTargets(ctx context.Context, tenantID string, cfg *ACLMappingConfig) error {
	if cfg == nil || (len(cfg.Rules) == 0 && len(cfg.PathRules) == 0) {
		return nil
	}
	resolver, err := loadTenantPrincipalResolver(ctx, s.db, tenantID)
	if err != nil {
		return err
	}
	return resolver.validateRuleTargets(cfg)
}
