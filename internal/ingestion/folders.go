package ingestion

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

const (
	maxFolderDepth                = 16
	maxFolderNameSize             = 255
	maxTagNameSize                = 64
	folderIndexRefreshInlineLimit = 16
	folderIndexRefreshConcurrency = 4
	folderIndexRefreshTimeout     = 2 * time.Minute
)

var (
	folderPrefixUpdateMaxAttempts = 3
	folderPrefixUpdateBaseBackoff = 25 * time.Millisecond
)

type folderPathPrefixUpdater interface {
	UpdateFolderPathPrefix(ctx context.Context, tenantID, knowledgeBaseID, oldPrefix, newPrefix string) error
}

// FolderUpdate changes a folder name and/or moves it under another folder.
// nil means "keep", an empty ParentID means the root level.
type FolderUpdate struct {
	Name     *string
	ParentID *string
}

func (s *Service) ListFolders(ctx context.Context, principal authz.Principal, knowledgeBaseID string) ([]models.Folder, error) {
	scope, _, err := s.authorizedKnowledgeBaseScope(ctx, principal, knowledgeBaseID, "read")
	if err != nil {
		return nil, err
	}
	query := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Where("knowledge_base_id = ?", knowledgeBaseID)
	if scope.SourceACLOnlyKBs[knowledgeBaseID] {
		return []models.Folder{}, nil
	}
	if access, restricted := scope.FolderScopes[knowledgeBaseID]; restricted {
		if len(access.FolderIDs) == 0 {
			return []models.Folder{}, nil
		}
		query = query.Where("id IN ?", access.FolderIDs)
	}
	var rows []models.Folder
	if err := query.Order("path").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list folders: %w", err)
	}
	return rows, nil
}

func (s *Service) CreateFolder(ctx context.Context, principal authz.Principal, knowledgeBaseID, name, parentID string) (models.Folder, error) {
	if _, err := s.authorizedKnowledgeBase(ctx, principal, knowledgeBaseID, "read"); err != nil {
		return models.Folder{}, err
	}
	if parentID != "" {
		if _, err := s.loadFolder(ctx, principal.TenantID, knowledgeBaseID, parentID); err != nil {
			return models.Folder{}, err
		}
	}
	if _, err := s.authorizedFolder(ctx, principal, knowledgeBaseID, parentID, "write"); err != nil {
		return models.Folder{}, err
	}
	name, err := validFolderName(name)
	if err != nil {
		return models.Folder{}, err
	}
	id, err := newID("fld")
	if err != nil {
		return models.Folder{}, err
	}
	var folder models.Folder
	err = tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		if err := persistence.LockKnowledgeBaseXact(tx, principal.TenantID, knowledgeBaseID); err != nil {
			return err
		}
		depth := 1
		pathPrefix := "/"
		if parentID != "" {
			loaded, err := s.loadFolderOn(ctx, tx, principal.TenantID, knowledgeBaseID, parentID)
			if err != nil {
				return err
			}
			depth = loaded.Depth + 1
			pathPrefix = loaded.Path
		}
		if depth > maxFolderDepth {
			return apperror.Invalidf("folder depth exceeds %d", maxFolderDepth)
		}
		if err := s.ensureSiblingNameFreeOn(ctx, tx, principal.TenantID, knowledgeBaseID, parentID, name, ""); err != nil {
			return err
		}
		folder = models.Folder{
			ID: id, TenantID: principal.TenantID, KnowledgeBaseID: knowledgeBaseID,
			ParentID: nullableString(parentID), Name: name, Path: pathPrefix + id + "/", Depth: depth,
		}
		if err := tx.Create(&folder).Error; err != nil {
			if isDuplicateSibling(err) {
				return apperror.Invalidf("folder name already exists")
			}
			return fmt.Errorf("create folder: %w", err)
		}
		return nil
	})
	if err != nil {
		return models.Folder{}, err
	}
	if err := s.bumpAuthorization(ctx, principal.TenantID); err != nil {
		return models.Folder{}, err
	}
	if err := s.recordWorkspaceAudit(ctx, principal, "create", "folder", folder.ID, name); err != nil {
		return models.Folder{}, err
	}
	return folder, nil
}

func (s *Service) UpdateFolder(ctx context.Context, principal authz.Principal, folderID string, input FolderUpdate) (models.Folder, error) {
	folder, err := s.loadFolderByID(ctx, principal.TenantID, folderID)
	if err != nil {
		return models.Folder{}, err
	}
	if _, err := s.authorizedFolder(ctx, principal, folder.KnowledgeBaseID, folder.ID, "write"); err != nil {
		return models.Folder{}, err
	}
	name := folder.Name
	if input.Name != nil {
		name, err = validFolderName(*input.Name)
		if err != nil {
			return models.Folder{}, err
		}
	}
	newParent := deref(folder.ParentID)
	if input.ParentID != nil {
		newParent = strings.TrimSpace(*input.ParentID)
	}
	movingRequested := newParent != deref(folder.ParentID)
	if movingRequested {
		if newParent != "" {
			if _, err := s.loadFolder(ctx, principal.TenantID, folder.KnowledgeBaseID, newParent); err != nil {
				return models.Folder{}, err
			}
		}
		if _, err := s.authorizedFolder(ctx, principal, folder.KnowledgeBaseID, newParent, "write"); err != nil {
			return models.Folder{}, err
		}
	}
	var (
		actuallyMoved bool
		oldPath       string
		movedPath     string
		movedKBID     string
	)
	// Every validation below re-runs inside the transaction: the KB lock makes
	// the cycle/depth checks and the subtree rewrite one serial unit.
	err = tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		actuallyMoved = false
		oldPath = ""
		movedPath = ""
		movedKBID = ""
		if err := persistence.LockKnowledgeBaseXact(tx, principal.TenantID, folder.KnowledgeBaseID); err != nil {
			return err
		}
		current, err := s.loadFolderByIDOn(ctx, tx, principal.TenantID, folderID)
		if err != nil {
			return err
		}
		var parent *models.Folder
		if newParent != "" {
			if newParent == current.ID {
				return apperror.Invalidf("folder cannot be its own parent")
			}
			loaded, err := s.loadFolderOn(ctx, tx, principal.TenantID, current.KnowledgeBaseID, newParent)
			if err != nil {
				return err
			}
			if strings.HasPrefix(loaded.Path, current.Path) {
				return apperror.Invalidf("folder cannot move into its subtree")
			}
			parent = &loaded
		}
		if err := s.ensureSiblingNameFreeOn(ctx, tx, principal.TenantID, current.KnowledgeBaseID, newParent, name, current.ID); err != nil {
			return err
		}
		moving := newParent != deref(current.ParentID)
		newPath := current.Path
		newDepth := current.Depth
		delta := 0
		if moving {
			pathPrefix := "/"
			if parent != nil {
				pathPrefix = parent.Path
			}
			newPath = pathPrefix + current.ID + "/"
			newDepth = 1
			if parent != nil {
				newDepth = parent.Depth + 1
			}
			delta = newDepth - current.Depth
			escapedPath := escapeLikeValue(current.Path) + "%"
			var deepest int
			if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.Folder{}).
				Where("knowledge_base_id = ? AND path LIKE ? ESCAPE '!'", current.KnowledgeBaseID, escapedPath).
				Select("COALESCE(MAX(depth), 0)").Scan(&deepest).Error; err != nil {
				return fmt.Errorf("load folder subtree depth: %w", err)
			}
			if deepest+delta > maxFolderDepth {
				return apperror.Invalidf("folder depth exceeds %d", maxFolderDepth)
			}
			var subtree []models.Folder
			if err := tenantdb.MustScoped(tx, principal.TenantID).
				Where("knowledge_base_id = ? AND path LIKE ? ESCAPE '!'", current.KnowledgeBaseID, escapedPath).
				Find(&subtree).Error; err != nil {
				return fmt.Errorf("load folder subtree: %w", err)
			}
			for _, node := range subtree {
				suffix := strings.TrimPrefix(node.Path, current.Path)
				if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.Folder{}).
					Where("id = ?", node.ID).
					Updates(map[string]any{"path": newPath + suffix, "depth": node.Depth + delta, "updated_at": time.Now().UTC()}).Error; err != nil {
					return fmt.Errorf("move folder subtree: %w", err)
				}
			}
			actuallyMoved = true
			oldPath = current.Path
			movedPath = newPath
			movedKBID = current.KnowledgeBaseID
		}
		updates := map[string]any{"name": name, "updated_at": time.Now().UTC()}
		if moving {
			updates["parent_id"] = nullableString(newParent)
			updates["path"] = newPath
			updates["depth"] = newDepth
		}
		if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.Folder{}).
			Where("id = ? AND knowledge_base_id = ?", current.ID, current.KnowledgeBaseID).
			Updates(updates).Error; err != nil {
			if isDuplicateSibling(err) {
				return apperror.Invalidf("folder name already exists")
			}
			return fmt.Errorf("update folder: %w", err)
		}
		return nil
	})
	if err != nil {
		return models.Folder{}, err
	}
	if movingRequested || actuallyMoved {
		if err := s.bumpAuthorization(ctx, principal.TenantID); err != nil {
			return models.Folder{}, err
		}
		if actuallyMoved {
			s.refreshMovedFolderIndex(ctx, principal.TenantID, movedKBID, oldPath, movedPath)
		}
	}
	return s.loadFolderByID(ctx, principal.TenantID, folder.ID)
}

func (s *Service) refreshMovedFolderIndex(ctx context.Context, tenantID, knowledgeBaseID, oldPath, newPath string) {
	if s.index == nil || oldPath == "" || newPath == "" || oldPath == newPath {
		return
	}
	if updater, ok := s.index.(folderPathPrefixUpdater); ok {
		updateCtx := tenantdb.WithTenant(ctx, tenantID)
		maxAttempts := max(1, folderPrefixUpdateMaxAttempts)
		attempts := 0
		var lastErr error
	retryLoop:
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			attempts = attempt
			if err := updater.UpdateFolderPathPrefix(updateCtx, tenantID, knowledgeBaseID, oldPath, newPath); err == nil {
				return
			} else {
				lastErr = err
			}
			if attempt < maxAttempts {
				backoff := folderPrefixUpdateBaseBackoff << (attempt - 1)
				if backoff > 0 {
					timer := time.NewTimer(backoff)
					select {
					case <-updateCtx.Done():
						timer.Stop()
						break retryLoop
					case <-timer.C:
					}
				}
			}
		}
		slog.Warn("folder_move_prefix_index_update_failed_falling_back",
			"tenant_id", tenantID,
			"knowledge_base_id", knowledgeBaseID,
			"old_path", oldPath,
			"new_path", newPath,
			"attempts", attempts,
			"error", lastErr,
		)
	}
	db := tenantdb.FromContext(ctx, s.db)
	var folderIDs []string
	if err := tenantdb.MustScoped(db, tenantID).
		Model(&models.Folder{}).
		Where("knowledge_base_id = ? AND path LIKE ? ESCAPE '!'", knowledgeBaseID, escapeLikeValue(newPath)+"%").
		Pluck("id", &folderIDs).Error; err != nil || len(folderIDs) == 0 {
		return
	}
	var docs []models.Document
	if err := tenantdb.MustScoped(db, tenantID).
		Select("id, latest_version_id").
		Where("knowledge_base_id = ? AND folder_id IN ? AND deleted_at IS NULL AND status = ?", knowledgeBaseID, folderIDs, StatusEvidenceReady).
		Find(&docs).Error; err != nil || len(docs) == 0 {
		return
	}
	if len(docs) <= folderIndexRefreshInlineLimit {
		for _, doc := range docs {
			s.syncVersionIndex(ctx, tenantID, doc.ID, doc.LatestVersionID)
		}
		return
	}
	// Build a clean detached context carrying ONLY the tenant ID (never
	// inheriting an HTTP request's *sql.Tx via context.WithoutCancel) so
	// concurrent background workers never share or race on a request tx.
	bgCtx, cancel := context.WithTimeout(tenantdb.WithTenant(context.Background(), tenantID), folderIndexRefreshTimeout)
	go func() {
		defer cancel()
		sem := make(chan struct{}, folderIndexRefreshConcurrency)
		var wg sync.WaitGroup
		for _, doc := range docs {
			select {
			case <-bgCtx.Done():
				wg.Wait()
				return
			case sem <- struct{}{}:
			}
			wg.Add(1)
			go func(docID, versionID string) {
				defer wg.Done()
				defer func() { <-sem }()
				s.syncVersionIndex(bgCtx, tenantID, docID, versionID)
			}(doc.ID, doc.LatestVersionID)
		}
		wg.Wait()
	}()
}

func (s *Service) DeleteFolder(ctx context.Context, principal authz.Principal, folderID string, recursive bool) error {
	folder, err := s.loadFolderByID(ctx, principal.TenantID, folderID)
	if err != nil {
		return err
	}
	if recursive {
		// Deleting documents is a delete-level action; a recursive folder delete
		// must not be reachable with write-only permission.
		if _, err := s.authorizedFolder(ctx, principal, folder.KnowledgeBaseID, folder.ID, "delete"); err != nil {
			return err
		}
		return s.deleteFolderTree(ctx, principal, folder)
	}
	// Deleting an empty folder modifies its parent level; a folder-only editor
	// may clean up empty subfolders inside their grant, not remove the granted
	// root folder itself.
	if _, err := s.authorizedFolder(ctx, principal, folder.KnowledgeBaseID, deref(folder.ParentID), "write"); err != nil {
		return err
	}
	err = tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		if err := persistence.LockKnowledgeBaseXact(tx, principal.TenantID, folder.KnowledgeBaseID); err != nil {
			return err
		}
		current, err := s.loadFolderByIDOn(ctx, tx, principal.TenantID, folder.ID)
		if err != nil {
			return err
		}
		var children int64
		if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.Folder{}).
			Where("knowledge_base_id = ? AND parent_id = ?", current.KnowledgeBaseID, current.ID).Count(&children).Error; err != nil {
			return fmt.Errorf("count child folders: %w", err)
		}
		var documents int64
		if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.Document{}).
			Where("knowledge_base_id = ? AND folder_id = ? AND deleted_at IS NULL", current.KnowledgeBaseID, current.ID).Count(&documents).Error; err != nil {
			return fmt.Errorf("count folder documents: %w", err)
		}
		if children > 0 || documents > 0 {
			return apperror.Invalidf("folder is not empty")
		}
		// Soft-deleted documents still point at the folder for restore. They no
		// longer make it "non-empty"; detach them so restore lands at the root.
		if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.Document{}).
			Where("knowledge_base_id = ? AND folder_id = ? AND deleted_at IS NOT NULL", current.KnowledgeBaseID, current.ID).
			Update("folder_id", nil).Error; err != nil {
			return fmt.Errorf("detach deleted folder documents: %w", err)
		}
		if tx.Migrator().HasTable(&models.FolderACLEntry{}) {
			if err := tenantdb.MustScoped(tx, principal.TenantID).
				Where("knowledge_base_id = ? AND folder_id = ?", current.KnowledgeBaseID, current.ID).
				Delete(&models.FolderACLEntry{}).Error; err != nil {
				return fmt.Errorf("delete folder acl entries: %w", err)
			}
		}
		if err := tenantdb.MustScoped(tx, principal.TenantID).
			Where("id = ? AND knowledge_base_id = ?", current.ID, current.KnowledgeBaseID).
			Delete(&models.Folder{}).Error; err != nil {
			return fmt.Errorf("delete folder: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := s.bumpAuthorization(ctx, principal.TenantID); err != nil {
		return err
	}
	return s.recordWorkspaceAudit(ctx, principal, "delete", "folder", folder.ID, folder.Name)
}

// deleteFolderTree removes one folder subtree and soft-deletes every live
// document inside it. Folders themselves have no recycle bin; documents keep
// their retention window and are detached so a restore lands at the root.
func (s *Service) deleteFolderTree(ctx context.Context, principal authz.Principal, folder models.Folder) error {
	// Resolve retention window and pre-check legal holds outside the locked
	// write transaction so we never acquire a second pooled DB connection while
	// holding the KB advisory lock (which would also deadlock single-conn pools).
	retentionWindow := s.effectiveRetentionWindow(ctx, principal.TenantID, folder.KnowledgeBaseID)
	checkedDocs := map[string]struct{}{}
	checkedSourceACL := map[string]struct{}{}
	checkDocsAuthorizedAndUnheld := func(docs []models.Document) error {
		if len(docs) == 0 {
			return nil
		}
		for _, doc := range docs {
			if doc.SourceACLEnforced {
				if _, ok := checkedSourceACL[doc.ID]; !ok {
					if _, err := s.authorizedDocument(ctx, principal, doc, "delete"); err != nil {
						return err
					}
					checkedSourceACL[doc.ID] = struct{}{}
				}
			}
		}
		if s.legalHold != nil {
			heldMap, holdErr := s.legalHold.BatchHeldDocumentIDs(ctx, principal.TenantID, docs)
			if holdErr != nil {
				return holdErr
			}
			for _, doc := range docs {
				if match, held := heldMap[doc.ID]; held {
					s.legalHold.RecordBlockedDeletion(ctx, principal.TenantID, principal.SubjectID, "delete", "document", doc.ID, principal.RequestID, principal.IPAddress, principal.UserAgent, match, "api_folder_delete")
					return fmt.Errorf("%w: hold=%s case=%s", apperror.ErrLegalHoldActive, match.HoldID, match.CaseNumber)
				}
			}
		}
		for _, doc := range docs {
			checkedDocs[doc.ID] = struct{}{}
		}
		return nil
	}

	var deletedDocuments []models.Document
	var uncheckedDocs []models.Document
	errNeedDocRecheck := errors.New("folder delete needs document recheck")

	for attempt := 0; attempt < 3; attempt++ {
		if len(uncheckedDocs) > 0 {
			if err := checkDocsAuthorizedAndUnheld(uncheckedDocs); err != nil {
				return err
			}
			uncheckedDocs = nil
		} else if attempt == 0 {
			var preSubtree []models.Folder
			if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
				Select("id").
				Where("knowledge_base_id = ? AND path LIKE ? ESCAPE '!'", folder.KnowledgeBaseID, escapeLikeValue(folder.Path)+"%").
				Find(&preSubtree).Error; err != nil {
				return fmt.Errorf("load folder subtree: %w", err)
			}
			if len(preSubtree) > 0 {
				preFolderIDs := make([]string, 0, len(preSubtree))
				for _, node := range preSubtree {
					preFolderIDs = append(preFolderIDs, node.ID)
				}
				var preDocs []models.Document
				if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
					Where("knowledge_base_id = ? AND folder_id IN ? AND deleted_at IS NULL", folder.KnowledgeBaseID, preFolderIDs).
					Find(&preDocs).Error; err != nil {
					return fmt.Errorf("load folder documents: %w", err)
				}
				if err := checkDocsAuthorizedAndUnheld(preDocs); err != nil {
					return err
				}
			}
		}

		// The subtree read, document soft-deletes and folder deletes share one
		// transaction under the KB lock, so a concurrent move cannot land between
		// the read and the delete.
		err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
			if err := persistence.LockKnowledgeBaseXact(tx, principal.TenantID, folder.KnowledgeBaseID); err != nil {
				return err
			}
			current, err := s.loadFolderByIDOn(ctx, tx, principal.TenantID, folder.ID)
			if err != nil {
				return err
			}
			var subtree []models.Folder
			if err := tenantdb.MustScoped(tx, principal.TenantID).
				Where("knowledge_base_id = ? AND path LIKE ? ESCAPE '!'", current.KnowledgeBaseID, escapeLikeValue(current.Path)+"%").
				Order("depth DESC").Find(&subtree).Error; err != nil {
				return fmt.Errorf("load folder subtree: %w", err)
			}
			folderIDs := make([]string, 0, len(subtree))
			for _, node := range subtree {
				folderIDs = append(folderIDs, node.ID)
			}
			var documents []models.Document
			if err := tenantdb.MustScoped(tx, principal.TenantID).
				Where("knowledge_base_id = ? AND folder_id IN ? AND deleted_at IS NULL", current.KnowledgeBaseID, folderIDs).
				Find(&documents).Error; err != nil {
				return fmt.Errorf("load folder documents: %w", err)
			}
			for _, doc := range documents {
				_, holdChecked := checkedDocs[doc.ID]
				_, aclChecked := checkedSourceACL[doc.ID]
				if (s.legalHold != nil && !holdChecked) || (doc.SourceACLEnforced && !aclChecked) {
					uncheckedDocs = append(uncheckedDocs, doc)
				}
			}
			if len(uncheckedDocs) > 0 {
				return errNeedDocRecheck
			}
			now := time.Now()
			for _, document := range documents {
				if err := s.softDeleteTx(tx, document, principal.SubjectID, now, retentionWindow); err != nil {
					return err
				}
			}
			deletedDocuments = documents
			if err := tenantdb.MustScoped(tx, principal.TenantID).Model(&models.Document{}).
				Where("knowledge_base_id = ? AND folder_id IN ?", current.KnowledgeBaseID, folderIDs).
				Update("folder_id", nil).Error; err != nil {
				return fmt.Errorf("detach folder documents: %w", err)
			}
			if tx.Migrator().HasTable(&models.FolderACLEntry{}) {
				if err := tenantdb.MustScoped(tx, principal.TenantID).
					Where("knowledge_base_id = ? AND folder_id IN ?", current.KnowledgeBaseID, folderIDs).
					Delete(&models.FolderACLEntry{}).Error; err != nil {
					return fmt.Errorf("delete folder acl entries: %w", err)
				}
			}
			for _, node := range subtree {
				if err := tenantdb.MustScoped(tx, principal.TenantID).
					Where("id = ? AND knowledge_base_id = ?", node.ID, current.KnowledgeBaseID).
					Delete(&models.Folder{}).Error; err != nil {
					return fmt.Errorf("delete folder subtree: %w", err)
				}
			}
			return nil
		})
		if errors.Is(err, errNeedDocRecheck) {
			continue
		}
		if err != nil {
			return err
		}
		break
	}
	if len(uncheckedDocs) > 0 {
		return fmt.Errorf("%w: folder contents changed concurrently during delete authorization", apperror.ErrConflict)
	}
	for _, document := range deletedDocuments {
		s.deleteDocumentFromIndex(ctx, document)
		if err := s.invalidateDeletedDocument(ctx, document); err != nil {
			return err
		}
	}
	if err := s.bumpAuthorization(ctx, principal.TenantID); err != nil {
		return err
	}
	return s.recordWorkspaceAudit(ctx, principal, "delete", "folder", folder.ID, folder.Name+" (recursive)")
}

func (s *Service) loadFolder(ctx context.Context, tenantID, knowledgeBaseID, folderID string) (models.Folder, error) {
	return s.loadFolderOn(ctx, tenantdb.FromContext(ctx, s.db), tenantID, knowledgeBaseID, folderID)
}

func (s *Service) loadFolderOn(ctx context.Context, db *gorm.DB, tenantID, knowledgeBaseID, folderID string) (models.Folder, error) {
	var folder models.Folder
	if err := tenantdb.MustScoped(db.WithContext(ctx), tenantID).
		Where("knowledge_base_id = ? AND id = ?", knowledgeBaseID, folderID).First(&folder).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.Folder{}, apperror.ErrNotFound
		}
		return models.Folder{}, fmt.Errorf("load folder: %w", err)
	}
	return folder, nil
}

func (s *Service) loadFolderByID(ctx context.Context, tenantID, folderID string) (models.Folder, error) {
	return s.loadFolderByIDOn(ctx, tenantdb.FromContext(ctx, s.db), tenantID, folderID)
}

func (s *Service) loadFolderByIDOn(ctx context.Context, db *gorm.DB, tenantID, folderID string) (models.Folder, error) {
	var folder models.Folder
	if err := tenantdb.MustScoped(db.WithContext(ctx), tenantID).Where("id = ?", folderID).First(&folder).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.Folder{}, apperror.ErrNotFound
		}
		return models.Folder{}, fmt.Errorf("load folder: %w", err)
	}
	return folder, nil
}

func (s *Service) ensureSiblingNameFree(ctx context.Context, tenantID, knowledgeBaseID, parentID, name, excludeID string) error {
	return s.ensureSiblingNameFreeOn(ctx, tenantdb.FromContext(ctx, s.db), tenantID, knowledgeBaseID, parentID, name, excludeID)
}

func (s *Service) ensureSiblingNameFreeOn(ctx context.Context, db *gorm.DB, tenantID, knowledgeBaseID, parentID, name, excludeID string) error {
	var count int64
	query := tenantdb.MustScoped(db.WithContext(ctx), tenantID).Model(&models.Folder{}).
		Where("knowledge_base_id = ? AND COALESCE(parent_id, '') = ? AND lower(name) = lower(?)", knowledgeBaseID, parentID, name)
	if excludeID != "" {
		query = query.Where("id <> ?", excludeID)
	}
	if err := query.Count(&count).Error; err != nil {
		return fmt.Errorf("check sibling folder name: %w", err)
	}
	if count > 0 {
		return apperror.Invalidf("folder name already exists")
	}
	return nil
}

func validFolderName(value string) (string, error) {
	name := strings.TrimSpace(value)
	if name == "" {
		return "", apperror.Invalidf("folder name is required")
	}
	if utf8.RuneCountInString(name) > maxFolderNameSize {
		return "", apperror.Invalidf("folder name is too long")
	}
	return name, nil
}

func nullableString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func deref(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func isDuplicateSibling(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "folders_sibling_name")
}

// recordWorkspaceAudit writes folder/tag state changes; document mutations in a
// batch are audited separately per document.
func (s *Service) recordWorkspaceAudit(ctx context.Context, principal authz.Principal, action, resourceType, resourceID, reason string) error {
	if err := s.db.WithContext(ctx).Create(&models.AuditLog{
		TenantID: principal.TenantID, ActorID: principal.SubjectID, Action: action,
		ResourceType: resourceType, ResourceID: resourceID, Allowed: true, Reason: reason,
		RequestID: principal.RequestID, IPAddress: principal.IPAddress, UserAgent: principal.UserAgent,
	}).Error; err != nil {
		return fmt.Errorf("record %s %s audit: %w", action, resourceType, err)
	}
	return nil
}
