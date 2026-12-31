package legalhold

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

// ListRetentionPolicies returns the tenant default policy (synthesizing the
// deployment default if none is persisted yet) plus any per-KB overrides.
func (s *Service) ListRetentionPolicies(ctx context.Context, principal authz.Principal) ([]RetentionPolicyView, error) {
	if err := s.requireOperator(ctx, principal); err != nil {
		return nil, err
	}
	var rows []models.RetentionPolicy
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Order("knowledge_base_id ASC").
		Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list retention policies: %w", err)
	}
	tenantDays := s.defaultRetDays
	tenantAction := ExpiryActionDelete
	hasTenantRow := false
	for _, row := range rows {
		if row.KnowledgeBaseID == "" {
			hasTenantRow = true
			if row.RetentionDays > 0 {
				tenantDays = row.RetentionDays
			}
			if row.ExpiryAction != "" {
				tenantAction = row.ExpiryAction
			}
		}
	}
	views := make([]RetentionPolicyView, 0, len(rows)+1)
	if !hasTenantRow {
		views = append(views, RetentionPolicyView{
			TenantID:               principal.TenantID,
			KnowledgeBaseID:        "",
			RetentionDays:          0,
			EffectiveRetentionDays: s.defaultRetDays,
			ExpiryAction:           ExpiryActionDelete,
			AutoExpireDays:         0,
			DualControlRelease:     false,
			Source:                 "default",
		})
	}
	for _, row := range rows {
		effectiveDays := tenantDays
		if row.RetentionDays > 0 {
			effectiveDays = row.RetentionDays
		}
		action := row.ExpiryAction
		if action == "" {
			action = tenantAction
		}
		source := "tenant"
		if row.KnowledgeBaseID != "" {
			source = "knowledge_base"
		}
		views = append(views, RetentionPolicyView{
			ID:                     row.ID,
			TenantID:               row.TenantID,
			KnowledgeBaseID:        row.KnowledgeBaseID,
			RetentionDays:          row.RetentionDays,
			EffectiveRetentionDays: effectiveDays,
			ExpiryAction:           action,
			AutoExpireDays:         row.AutoExpireDays,
			DualControlRelease:     row.DualControlRelease,
			Source:                 source,
			UpdatedBy:              row.UpdatedBy,
			UpdatedAt:              row.UpdatedAt,
		})
	}
	return views, nil
}

// UpsertRetentionPolicy updates the tenant default (knowledgeBaseId == "") or
// a specific knowledge-base retention policy.
func (s *Service) UpsertRetentionPolicy(ctx context.Context, principal authz.Principal, input RetentionPolicyInput) (RetentionPolicyView, error) {
	if err := s.requireOperator(ctx, principal); err != nil {
		return RetentionPolicyView{}, err
	}
	kbID := strings.TrimSpace(input.KnowledgeBaseID)
	if kbID != "" {
		var kb models.KnowledgeBase
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", kbID).First(&kb).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return RetentionPolicyView{}, apperror.ErrNotFound
			}
			return RetentionPolicyView{}, fmt.Errorf("validate retention policy kb: %w", err)
		}
	}
	if input.RetentionDays < 0 || input.RetentionDays > 36500 {
		return RetentionPolicyView{}, apperror.Invalidf("retentionDays must be between 0 and 36500")
	}
	if input.AutoExpireDays < 0 || input.AutoExpireDays > 36500 {
		return RetentionPolicyView{}, apperror.Invalidf("autoExpireDays must be between 0 and 36500")
	}
	action := strings.ToLower(strings.TrimSpace(input.ExpiryAction))
	if action == "" {
		action = ExpiryActionDelete
	}
	if action != ExpiryActionDelete && action != ExpiryActionKeepMetadataOnly {
		return RetentionPolicyView{}, apperror.Invalidf("expiryAction must be delete or keep_metadata_only")
	}
	now := s.currentTime()
	var saved models.RetentionPolicy
	err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		var existing models.RetentionPolicy
		err := tenantdb.MustScoped(tx, principal.TenantID).Where("knowledge_base_id = ?", kbID).First(&existing).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			id, idErr := newComplianceID("rp")
			if idErr != nil {
				return idErr
			}
			saved = models.RetentionPolicy{
				ID:                 id,
				TenantID:           principal.TenantID,
				KnowledgeBaseID:    kbID,
				RetentionDays:      input.RetentionDays,
				ExpiryAction:       action,
				AutoExpireDays:     input.AutoExpireDays,
				DualControlRelease: input.DualControlRelease,
				UpdatedBy:          principal.SubjectID,
				CreatedAt:          now,
				UpdatedAt:          now,
			}
			if err := tx.Create(&saved).Error; err != nil {
				return fmt.Errorf("create retention policy: %w", err)
			}
		} else if err != nil {
			return fmt.Errorf("load retention policy: %w", err)
		} else {
			if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.RetentionPolicy{}).
				Where("id = ?", existing.ID).
				Updates(map[string]any{
					"retention_days":       input.RetentionDays,
					"expiry_action":        action,
					"auto_expire_days":     input.AutoExpireDays,
					"dual_control_release": input.DualControlRelease,
					"updated_by":           principal.SubjectID,
					"updated_at":           now,
				}).Error; err != nil {
				return fmt.Errorf("update retention policy: %w", err)
			}
			existing.RetentionDays = input.RetentionDays
			existing.ExpiryAction = action
			existing.AutoExpireDays = input.AutoExpireDays
			existing.DualControlRelease = input.DualControlRelease
			existing.UpdatedBy = principal.SubjectID
			existing.UpdatedAt = now
			saved = existing
		}
		target := kbID
		if target == "" {
			target = principal.TenantID
		}
		return recordAuditTx(tx, principal, "retention_policy_updated", "retention_policy", target, true,
			fmt.Sprintf("retentionDays=%d;expiryAction=%s;autoExpireDays=%d;dualControl=%t",
				input.RetentionDays, action, input.AutoExpireDays, input.DualControlRelease))
	})
	if err != nil {
		return RetentionPolicyView{}, err
	}
	return s.resolvePolicyForKB(ctx, principal.TenantID, kbID)
}

// ResolveRetention returns the effective retention days and expiry action
// (delete or keep_metadata_only) for a tenant/knowledge base pair.
func (s *Service) ResolveRetention(ctx context.Context, tenantID, knowledgeBaseID string) (int, string, error) {
	policy, err := s.resolvePolicyForKB(ctx, tenantID, knowledgeBaseID)
	if err != nil {
		return s.defaultRetDays, ExpiryActionDelete, err
	}
	return policy.EffectiveRetentionDays, policy.ExpiryAction, nil
}

// ListAutoExpirePolicies returns all persisted policies with auto_expire_days > 0
// across tenants for the worker maintenance sweep. Tenant-level policies carry
// ExcludedKnowledgeBaseIDs for any KB that defines an explicit override policy
// so KB overrides (including auto_expire_days = 0) are never clobbered.
func (s *Service) ListAutoExpirePolicies(ctx context.Context) ([]AutoExpirePolicy, error) {
	if !s.hasTable(s.contextDB(ctx), &s.hasRetentionTable, &models.RetentionPolicy{}) {
		return nil, nil
	}
	var rows []models.RetentionPolicy
	if err := tenantdb.Unscoped(s.maintDB().WithContext(ctx), "retention: list auto-expire policies across tenants").
		Order("tenant_id ASC, knowledge_base_id DESC").
		Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list auto-expire policies: %w", err)
	}
	overriddenKBs := map[string][]string{}
	for _, row := range rows {
		if row.KnowledgeBaseID != "" {
			overriddenKBs[row.TenantID] = append(overriddenKBs[row.TenantID], row.KnowledgeBaseID)
		}
	}
	policies := make([]AutoExpirePolicy, 0, len(rows))
	for _, row := range rows {
		if row.AutoExpireDays <= 0 {
			continue
		}
		action := row.ExpiryAction
		if action == "" {
			action = ExpiryActionDelete
		}
		policy := AutoExpirePolicy{
			TenantID:        row.TenantID,
			KnowledgeBaseID: row.KnowledgeBaseID,
			AutoExpireDays:  row.AutoExpireDays,
			ExpiryAction:    action,
		}
		if row.KnowledgeBaseID == "" && len(overriddenKBs[row.TenantID]) > 0 {
			excluded := append([]string(nil), overriddenKBs[row.TenantID]...)
			sort.Strings(excluded)
			policy.ExcludedKnowledgeBaseIDs = excluded
		}
		policies = append(policies, policy)
	}
	return policies, nil
}

func (s *Service) resolvePolicyForKB(ctx context.Context, tenantID, kbID string) (RetentionPolicyView, error) {
	result := RetentionPolicyView{
		TenantID:               tenantID,
		KnowledgeBaseID:        kbID,
		EffectiveRetentionDays: s.defaultRetDays,
		ExpiryAction:           ExpiryActionDelete,
		Source:                 "default",
	}
	if !s.hasTable(s.contextDB(ctx), &s.hasRetentionTable, &models.RetentionPolicy{}) {
		return result, nil
	}
	var rows []models.RetentionPolicy
	query := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID)
	if kbID != "" {
		query = query.Where("knowledge_base_id IN ?", []string{"", kbID})
	} else {
		query = query.Where("knowledge_base_id = ''")
	}
	if err := query.Find(&rows).Error; err != nil {
		return result, fmt.Errorf("resolve retention policy: %w", err)
	}
	var tenantRow, kbRow *models.RetentionPolicy
	for i := range rows {
		if rows[i].KnowledgeBaseID == "" {
			tenantRow = &rows[i]
		} else if rows[i].KnowledgeBaseID == kbID {
			kbRow = &rows[i]
		}
	}
	if tenantRow != nil {
		result.ID = tenantRow.ID
		result.RetentionDays = tenantRow.RetentionDays
		if tenantRow.RetentionDays > 0 {
			result.EffectiveRetentionDays = tenantRow.RetentionDays
		}
		if tenantRow.ExpiryAction != "" {
			result.ExpiryAction = tenantRow.ExpiryAction
		}
		result.AutoExpireDays = tenantRow.AutoExpireDays
		result.DualControlRelease = tenantRow.DualControlRelease
		result.Source = "tenant"
		result.UpdatedBy = tenantRow.UpdatedBy
		result.UpdatedAt = tenantRow.UpdatedAt
	}
	if kbRow != nil {
		result.ID = kbRow.ID
		result.KnowledgeBaseID = kbRow.KnowledgeBaseID
		result.RetentionDays = kbRow.RetentionDays
		if kbRow.RetentionDays > 0 {
			result.EffectiveRetentionDays = kbRow.RetentionDays
		}
		if kbRow.ExpiryAction != "" {
			result.ExpiryAction = kbRow.ExpiryAction
		}
		result.AutoExpireDays = kbRow.AutoExpireDays
		result.DualControlRelease = kbRow.DualControlRelease
		result.Source = "knowledge_base"
		result.UpdatedBy = kbRow.UpdatedBy
		result.UpdatedAt = kbRow.UpdatedAt
	}
	return result, nil
}

// CheckDocumentHold reports whether an active legal hold covers the document or
// any of its versions using a single indexed SQL lookup (LIMIT 1).
func (s *Service) CheckDocumentHold(ctx context.Context, tenantID, knowledgeBaseID, documentID string, versionIDs []string) (*HoldMatch, error) {
	if !s.hasTable(s.contextDB(ctx), &s.hasLegalHoldsTable, &models.LegalHold{}) {
		return nil, nil
	}
	now := s.currentTime()
	hasVersionsTable := s.hasTable(s.contextDB(ctx), &s.hasDocVersionsTable, &models.DocumentVersion{})
	var holds []models.LegalHold
	if err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		query := activeHoldsOn(tx, tenantID, now)
		switch {
		case len(versionIDs) > 0 && len(versionIDs) <= sqlInBatchSize:
			query = query.Where(
				"(scope_type = ? OR (scope_type = ? AND scope_id = ?) OR (scope_type = ? AND scope_id = ?) OR (scope_type = ? AND scope_id IN ?))",
				ScopeTenant, ScopeKnowledgeBase, knowledgeBaseID, ScopeDocument, documentID, ScopeDocumentVersion, versionIDs,
			)
		case documentID != "" && hasVersionsTable:
			query = query.Where(
				"(scope_type = ? OR (scope_type = ? AND scope_id = ?) OR (scope_type = ? AND scope_id = ?) OR (scope_type = ? AND scope_id IN (SELECT id FROM document_versions WHERE tenant_id = ? AND document_id = ?)))",
				ScopeTenant, ScopeKnowledgeBase, knowledgeBaseID, ScopeDocument, documentID, ScopeDocumentVersion, tenantID, documentID,
			)
		default:
			query = query.Where(
				"(scope_type = ? OR (scope_type = ? AND scope_id = ?) OR (scope_type = ? AND scope_id = ?))",
				ScopeTenant, ScopeKnowledgeBase, knowledgeBaseID, ScopeDocument, documentID,
			)
		}
		if err := query.Limit(1).Find(&holds).Error; err != nil {
			return fmt.Errorf("check document legal hold: %w", err)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if len(holds) == 0 {
		return nil, nil
	}
	return matchFromHold(holds[0]), nil
}

// BatchHeldDocumentIDs checks a batch of documents in one O(n) pass and returns
// a map of held documentID -> matching HoldMatch. It short-circuits on tenant
// holds and only queries document_versions for unmatched documents intersected
// with active version-scoped hold IDs.
func (s *Service) BatchHeldDocumentIDs(ctx context.Context, tenantID string, docs []models.Document) (map[string]HoldMatch, error) {
	matched := map[string]HoldMatch{}
	if len(docs) == 0 || !s.hasTable(s.contextDB(ctx), &s.hasLegalHoldsTable, &models.LegalHold{}) {
		return matched, nil
	}
	now := s.currentTime()
	err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		var holds []models.LegalHold
		if err := activeHoldsOn(tx, tenantID, now).Find(&holds).Error; err != nil {
			return fmt.Errorf("batch check legal holds: %w", err)
		}
		if len(holds) == 0 {
			return nil
		}
		var tenantHold *HoldMatch
		kbHolds := map[string]HoldMatch{}
		docHolds := map[string]HoldMatch{}
		versionHolds := map[string]HoldMatch{}
		for _, hold := range holds {
			m := *matchFromHold(hold)
			switch hold.ScopeType {
			case ScopeTenant:
				if tenantHold == nil {
					cp := m
					tenantHold = &cp
				}
			case ScopeKnowledgeBase:
				if _, exists := kbHolds[hold.ScopeID]; !exists {
					kbHolds[hold.ScopeID] = m
				}
			case ScopeDocument:
				if _, exists := docHolds[hold.ScopeID]; !exists {
					docHolds[hold.ScopeID] = m
				}
			case ScopeDocumentVersion:
				if _, exists := versionHolds[hold.ScopeID]; !exists {
					versionHolds[hold.ScopeID] = m
				}
			}
		}
		if tenantHold != nil {
			for _, doc := range docs {
				matched[doc.ID] = *tenantHold
			}
			return nil
		}
		unmatchedDocIDs := make([]string, 0, len(docs))
		for _, doc := range docs {
			if m, ok := kbHolds[doc.KnowledgeBaseID]; ok {
				matched[doc.ID] = m
				continue
			}
			if m, ok := docHolds[doc.ID]; ok {
				matched[doc.ID] = m
				continue
			}
			unmatchedDocIDs = append(unmatchedDocIDs, doc.ID)
		}
		if len(versionHolds) == 0 || len(unmatchedDocIDs) == 0 {
			return nil
		}
		heldVersionIDs := make([]string, 0, len(versionHolds))
		for vid := range versionHolds {
			heldVersionIDs = append(heldVersionIDs, vid)
		}
		return forEachBatch(unmatchedDocIDs, sqlInBatchSize, func(docBatch []string) error {
			return forEachBatch(heldVersionIDs, sqlInBatchSize, func(verBatch []string) error {
				var versions []models.DocumentVersion
				if err := tenantdb.MustScoped(tx, tenantID).
					Select("id, document_id").
					Where("document_id IN ? AND id IN ?", docBatch, verBatch).
					Find(&versions).Error; err != nil {
					return fmt.Errorf("load versions for batch hold check: %w", err)
				}
				for _, ver := range versions {
					if m, ok := versionHolds[ver.ID]; ok {
						if _, already := matched[ver.DocumentID]; !already {
							matched[ver.DocumentID] = m
						}
					}
				}
				return nil
			})
		})
	})
	if err != nil {
		return nil, err
	}
	return matched, nil
}

// CheckKnowledgeBaseHold reports whether an active legal hold covers the
// knowledge base directly or via any document/version inside it.
func (s *Service) CheckKnowledgeBaseHold(ctx context.Context, tenantID, knowledgeBaseID string) (*HoldMatch, error) {
	if !s.hasTable(s.contextDB(ctx), &s.hasLegalHoldsTable, &models.LegalHold{}) {
		return nil, nil
	}
	now := s.currentTime()
	var result *HoldMatch
	err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		var holds []models.LegalHold
		if err := activeHoldsOn(tx, tenantID, now).Find(&holds).Error; err != nil {
			return fmt.Errorf("check knowledge base legal hold: %w", err)
		}
		if len(holds) == 0 {
			return nil
		}
		docScopeHolds := map[string]models.LegalHold{}
		verScopeHolds := map[string]models.LegalHold{}
		for _, hold := range holds {
			switch hold.ScopeType {
			case ScopeTenant:
				result = matchFromHold(hold)
				return nil
			case ScopeKnowledgeBase:
				if hold.ScopeID == knowledgeBaseID {
					result = matchFromHold(hold)
					return nil
				}
			case ScopeDocument:
				docScopeHolds[hold.ScopeID] = hold
			case ScopeDocumentVersion:
				verScopeHolds[hold.ScopeID] = hold
			}
		}
		if len(docScopeHolds) > 0 {
			ids := make([]string, 0, len(docScopeHolds))
			for id := range docScopeHolds {
				ids = append(ids, id)
			}
			if err := forEachBatch(ids, sqlInBatchSize, func(batch []string) error {
				if result != nil {
					return nil
				}
				var matchedDocIDs []string
				if err := tenantdb.MustScoped(tx, tenantID).Model(&models.Document{}).
					Where("knowledge_base_id = ? AND id IN ?", knowledgeBaseID, batch).
					Limit(1).
					Pluck("id", &matchedDocIDs).Error; err != nil {
					return err
				}
				if len(matchedDocIDs) > 0 {
					result = matchFromHold(docScopeHolds[matchedDocIDs[0]])
				}
				return nil
			}); err != nil {
				return err
			}
			if result != nil {
				return nil
			}
		}
		if len(verScopeHolds) > 0 {
			ids := make([]string, 0, len(verScopeHolds))
			for id := range verScopeHolds {
				ids = append(ids, id)
			}
			if err := forEachBatch(ids, sqlInBatchSize, func(batch []string) error {
				if result != nil {
					return nil
				}
				var matchedVerIDs []string
				if err := tenantdb.MustScoped(tx, tenantID).Model(&models.DocumentVersion{}).
					Where("knowledge_base_id = ? AND id IN ?", knowledgeBaseID, batch).
					Limit(1).
					Pluck("id", &matchedVerIDs).Error; err != nil {
					return err
				}
				if len(matchedVerIDs) > 0 {
					result = matchFromHold(verScopeHolds[matchedVerIDs[0]])
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
	return result, err
}

// RecordBlockedDeletion writes a denied audit_logs record whenever an active
// legal hold stops an API delete, folder delete, KB delete, retention purge, or
// object-store deletion.
func (s *Service) RecordBlockedDeletion(ctx context.Context, tenantID, actorID, action, resourceType, resourceID, requestID, ipAddress, userAgent string, match HoldMatch, source string) {
	s.RecordBlockedDeletions(ctx, tenantID, []BlockedDeletionAudit{{
		ActorID:      actorID,
		Action:       action,
		ResourceType: resourceType,
		ResourceID:   resourceID,
		RequestID:    requestID,
		IPAddress:    ipAddress,
		UserAgent:    userAgent,
		Match:        match,
		Source:       source,
	}})
}

// RecordBlockedDeletions records a batch of blocked deletion audit rows for one
// tenant in O(n) batched queries (1 cooldown query + 1 batched insert), avoiding
// per-document audit round trips during retention sweeps.
func (s *Service) RecordBlockedDeletions(ctx context.Context, tenantID string, entries []BlockedDeletionAudit) {
	if s == nil || s.db == nil || strings.TrimSpace(tenantID) == "" || len(entries) == 0 {
		return
	}
	type pendingAudit struct {
		row        models.AuditLog
		dedupeKey  string
		isWorkerOp bool
	}
	prepared := make([]pendingAudit, 0, len(entries))
	workerResourceIDs := make([]string, 0)
	workerIDSeen := map[string]struct{}{}
	for _, entry := range entries {
		actor := strings.TrimSpace(entry.ActorID)
		if actor == "" {
			actor = "system"
		}
		reason := fmt.Sprintf("legal_hold_active:hold=%s;case=%s;scope=%s", entry.Match.HoldID, entry.Match.CaseNumber, entry.Match.ScopeType)
		if entry.Source != "" {
			reason += ";source=" + entry.Source
		}
		isWorker := entry.Source == "retention_worker"
		if isWorker {
			if _, ok := workerIDSeen[entry.ResourceID]; !ok {
				workerIDSeen[entry.ResourceID] = struct{}{}
				workerResourceIDs = append(workerResourceIDs, entry.ResourceID)
			}
		}
		prepared = append(prepared, pendingAudit{
			row: models.AuditLog{
				TenantID:     tenantID,
				ActorID:      actor,
				Action:       entry.Action,
				ResourceType: entry.ResourceType,
				ResourceID:   entry.ResourceID,
				Allowed:      false,
				Reason:       reason,
				RequestID:    entry.RequestID,
				IPAddress:    entry.IPAddress,
				UserAgent:    entry.UserAgent,
			},
			dedupeKey:  entry.Action + "\x00" + entry.ResourceType + "\x00" + entry.ResourceID + "\x00" + reason,
			isWorkerOp: isWorker,
		})
	}
	if len(prepared) == 0 {
		return
	}
	auditCtx, cancel := context.WithTimeout(tenantdb.WithTenant(context.Background(), tenantID), 5*time.Second)
	defer cancel()
	if err := tenantdb.InTx(auditCtx, s.db, tenantID, func(tx *gorm.DB) error {
		recentKeys := map[string]struct{}{}
		if len(workerResourceIDs) > 0 {
			cutoff := s.currentTime().Add(-10 * time.Minute)
			_ = forEachBatch(workerResourceIDs, sqlInBatchSize, func(batch []string) error {
				var recent []models.AuditLog
				if err := tenantdb.MustScoped(tx, tenantID).
					Select("action, resource_type, resource_id, reason").
					Where("resource_id IN ? AND allowed = ? AND created_at >= ?", batch, false, cutoff).
					Find(&recent).Error; err != nil {
					return err
				}
				for _, r := range recent {
					recentKeys[r.Action+"\x00"+r.ResourceType+"\x00"+r.ResourceID+"\x00"+r.Reason] = struct{}{}
				}
				return nil
			})
		}
		toInsert := make([]models.AuditLog, 0, len(prepared))
		for _, item := range prepared {
			if item.isWorkerOp {
				if _, exists := recentKeys[item.dedupeKey]; exists {
					continue
				}
				recentKeys[item.dedupeKey] = struct{}{}
			}
			toInsert = append(toInsert, item.row)
		}
		if len(toInsert) == 0 {
			return nil
		}
		return tx.CreateInBatches(&toInsert, 200).Error
	}); err != nil {
		slog.Warn("legalhold failed to persist blocked deletion audit",
			"tenant_id", tenantID,
			"count", len(prepared),
			"error", err)
	}
}

func activeHoldsOn(tx *gorm.DB, tenantID string, now time.Time) *gorm.DB {
	return tenantdb.MustScoped(tx, tenantID).
		Where("status IN ? AND starts_at <= ? AND (ends_at IS NULL OR ends_at > ?)",
			[]string{HoldStatusActive, HoldStatusReleasePending}, now, now).
		Order("created_at ASC")
}
