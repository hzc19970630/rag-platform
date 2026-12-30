package ingestion

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

func (s *Service) authorizedKnowledgeBase(ctx context.Context, principal authz.Principal, id, action string) (models.KnowledgeBase, error) {
	return s.authorizedTarget(ctx, principal, authz.ResourceTarget{KnowledgeBaseID: id}, action)
}

func (s *Service) authorizedFolder(ctx context.Context, principal authz.Principal, knowledgeBaseID, folderID, action string) (models.KnowledgeBase, error) {
	return s.authorizedTarget(ctx, principal, authz.ResourceTarget{
		KnowledgeBaseID: knowledgeBaseID,
		FolderID:        folderID,
		FolderScoped:    true,
	}, action)
}

// authorizedDocument enforces D4 fail-closed per-document source ACLs across
// both read and mutation actions. Non-tenant-admins lacking a source-ACL grant
// on a source_acl_enforced document are denied even if they hold KB/folder
// editor or delete permissions; mutations additionally require authorizedFolder.
func (s *Service) authorizedDocument(ctx context.Context, principal authz.Principal, document models.Document, action string) (models.KnowledgeBase, error) {
	if document.SourceACLEnforced {
		scope, err := s.authz.BuildScope(ctx, principal, authz.QueryTarget{KnowledgeBaseID: document.KnowledgeBaseID})
		if err != nil {
			return models.KnowledgeBase{}, err
		}
		if scope.BypassSourceACL {
			// Tenant owners/admins bypass source ACLs, but still pass through
			// authorizedFolder so API-key capabilities (including
			// knowledge_base:read) remain enforced on every action.
			return s.authorizedFolder(ctx, principal, document.KnowledgeBaseID, document.FolderID, action)
		}
		if document.DeletedAt != nil {
			// authz.CanRead intentionally filters deleted_at IS NULL, so verify
			// the caller's explicit document_source_acls grant directly for
			// soft-deleted lifecycle actions (Restore/Purge) before falling
			// through to authorizedFolder.
			granted, err := s.hasDirectSourceACLGrant(ctx, scope, document)
			if err != nil {
				return models.KnowledgeBase{}, err
			}
			if !granted {
				return models.KnowledgeBase{}, apperror.ErrForbidden
			}
		} else {
			checkScope := scope
			if !checkScope.SourceACLRestrictedKBs[document.KnowledgeBaseID] {
				restricted := make(map[string]bool, len(scope.SourceACLRestrictedKBs)+1)
				for k, v := range scope.SourceACLRestrictedKBs {
					restricted[k] = v
				}
				restricted[document.KnowledgeBaseID] = true
				checkScope.SourceACLRestrictedKBs = restricted
			}
			allowed, err := s.authz.CanRead(ctx, checkScope, authz.ResourceRef{
				TenantID:        principal.TenantID,
				KnowledgeBaseID: document.KnowledgeBaseID,
				FolderID:        document.FolderID,
				ResourceID:      document.ID,
				ResourceType:    "document",
			})
			if err != nil {
				return models.KnowledgeBase{}, err
			}
			if !allowed {
				return models.KnowledgeBase{}, apperror.ErrForbidden
			}
		}
		if action == "read" {
			var knowledgeBase models.KnowledgeBase
			if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", document.KnowledgeBaseID).First(&knowledgeBase).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return models.KnowledgeBase{}, apperror.ErrNotFound
				}
				return models.KnowledgeBase{}, fmt.Errorf("load knowledge base: %w", err)
			}
			return knowledgeBase, nil
		}
	}
	return s.authorizedFolder(ctx, principal, document.KnowledgeBaseID, document.FolderID, action)
}

func (s *Service) hasDirectSourceACLGrant(ctx context.Context, scope authz.AuthorizationScope, document models.Document) (bool, error) {
	if !s.db.Migrator().HasTable(&models.DocumentSourceACL{}) {
		return false, nil
	}
	clauses := []string{"(principal_type = ? AND principal_id = ?)"}
	args := []any{models.FolderACLPrincipalUser, scope.SubjectID}
	if len(scope.EffectiveDepartmentIDs) > 0 {
		clauses = append(clauses, "(principal_type = ? AND principal_id IN ?)")
		args = append(args, models.FolderACLPrincipalDepartment, scope.EffectiveDepartmentIDs)
	}
	if len(scope.EffectiveGroupIDs) > 0 {
		clauses = append(clauses, "(principal_type = ? AND principal_id IN ?)")
		args = append(args, models.FolderACLPrincipalGroup, scope.EffectiveGroupIDs)
	}
	var count int64
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), scope.TenantID).
		Model(&models.DocumentSourceACL{}).
		Where("knowledge_base_id = ? AND document_id = ?", document.KnowledgeBaseID, document.ID).
		Where(strings.Join(clauses, " OR "), args...).
		Count(&count).Error; err != nil {
		return false, fmt.Errorf("check source acl grant: %w", err)
	}
	return count > 0, nil
}

func (s *Service) authorizedTarget(ctx context.Context, principal authz.Principal, target authz.ResourceTarget, action string) (models.KnowledgeBase, error) {
	if _, err := s.authz.BuildScope(ctx, principal, authz.QueryTarget{KnowledgeBaseID: target.KnowledgeBaseID}); err != nil {
		return models.KnowledgeBase{}, err
	}
	allowed, err := s.authz.AuthorizeResource(ctx, principal, target, action)
	if err != nil {
		return models.KnowledgeBase{}, err
	}
	if !allowed {
		return models.KnowledgeBase{}, apperror.ErrForbidden
	}
	var knowledgeBase models.KnowledgeBase
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", target.KnowledgeBaseID).First(&knowledgeBase).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.KnowledgeBase{}, apperror.ErrNotFound
		}
		return models.KnowledgeBase{}, fmt.Errorf("load knowledge base: %w", err)
	}
	return knowledgeBase, nil
}

func (s *Service) authorizedKnowledgeBaseScope(ctx context.Context, principal authz.Principal, id, action string) (authz.AuthorizationScope, models.KnowledgeBase, error) {
	scope, err := s.authz.BuildScope(ctx, principal, authz.QueryTarget{KnowledgeBaseID: id})
	if err != nil {
		return authz.AuthorizationScope{}, models.KnowledgeBase{}, err
	}
	allowed, err := s.authz.AuthorizeResource(ctx, principal, authz.ResourceTarget{KnowledgeBaseID: id}, action)
	if err != nil {
		return authz.AuthorizationScope{}, models.KnowledgeBase{}, err
	}
	if !allowed {
		return authz.AuthorizationScope{}, models.KnowledgeBase{}, apperror.ErrForbidden
	}
	var knowledgeBase models.KnowledgeBase
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Where("id = ?", id).First(&knowledgeBase).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return authz.AuthorizationScope{}, models.KnowledgeBase{}, apperror.ErrNotFound
		}
		return authz.AuthorizationScope{}, models.KnowledgeBase{}, fmt.Errorf("load knowledge base: %w", err)
	}
	return scope, knowledgeBase, nil
}

func (s *Service) bumpAuthorization(ctx context.Context, tenantID string) error {
	if s.authz == nil {
		return nil
	}
	return s.authz.BumpRevision(ctx, tenantID)
}

// requireSessionPrincipal keeps hard deletes and active-version changes
// attributable to a person. API keys can ingest and read, but those two actions
// change or destroy published content.
func requireSessionPrincipal(principal authz.Principal) error {
	if principal.CredentialType == "api_key" {
		return apperror.ErrForbidden
	}
	return nil
}

func (s *Service) recordDocumentAudit(ctx context.Context, principal authz.Principal, action, documentID string) error {
	if err := s.db.WithContext(ctx).Create(&models.AuditLog{
		TenantID: principal.TenantID, ActorID: principal.SubjectID, Action: action,
		ResourceType: "document", ResourceID: documentID, Allowed: true,
		RequestID: principal.RequestID, IPAddress: principal.IPAddress, UserAgent: principal.UserAgent,
	}).Error; err != nil {
		return fmt.Errorf("record %s audit: %w", action, err)
	}
	return nil
}
