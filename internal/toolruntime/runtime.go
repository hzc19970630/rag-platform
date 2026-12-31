// Package toolruntime resolves the KB-level tool policy for the conversation
// loop. It owns no tool implementations; the shared agenttools registry is
// injected by the composition root.
package toolruntime

import (
	"context"
	"errors"
	"strings"

	"gorm.io/gorm"

	"github.com/hzc19970630/rag-platform/internal/agenttools"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"github.com/hzc19970630/rag-platform/internal/status"
)

type Runtime struct {
	db       *gorm.DB
	registry *agenttools.Registry
	enabled  bool
}

func New(db *gorm.DB, registry *agenttools.Registry, enabled bool) *Runtime {
	return &Runtime{db: db, registry: registry, enabled: enabled}
}

func (r *Runtime) Registry() *agenttools.Registry { return r.registry }

// Enabled applies the deployment kill switch, the knowledge-base override and,
// for auto, the presence of a table asset on the live document version.
func (r *Runtime) Enabled(ctx context.Context, scope authz.AuthorizationScope, knowledgeBaseID string) bool {
	if r == nil || !r.enabled || r.db == nil || r.registry == nil {
		return false
	}
	if len(r.registry.Specs()) == 0 {
		return false
	}
	var (
		mode   string
		assets int64
		found  bool
	)
	err := tenantdb.InTx(ctx, r.db, scope.TenantID, func(tx *gorm.DB) error {
		var knowledgeBase models.KnowledgeBase
		if err := tenantdb.MustScoped(tx, scope.TenantID).
			Select("table_qa_enabled").
			Where("id = ?", knowledgeBaseID).
			Take(&knowledgeBase).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		found = true
		mode = strings.ToLower(strings.TrimSpace(knowledgeBase.TableQAEnabled))
		if mode == "off" || mode == "on" {
			return nil
		}
		query := tenantdb.MustScoped(tx, scope.TenantID).
			Model(&models.TableAsset{}).
			Where("knowledge_base_id = ?", knowledgeBaseID)
		docClause := ""
		var docArgs []any
		_, folderRestricted := scope.FolderScopes[knowledgeBaseID]
		if folderRestricted || scope.HasSourceACLRestriction([]string{knowledgeBaseID}) {
			var denyAll bool
			docClause, docArgs, denyAll = scope.SingleKBDocumentAccessSQL("d", knowledgeBaseID)
			if denyAll {
				return nil
			}
		}
		existsSQL := "EXISTS (SELECT 1 FROM documents d WHERE d.id = table_assets.document_id AND d.tenant_id = ? AND d.status = ? AND d.deleted_at IS NULL AND d.latest_version_id = table_assets.document_version_id"
		existsArgs := []any{scope.TenantID, status.EvidenceReady}
		if docClause != "" {
			existsSQL += " AND " + docClause
			existsArgs = append(existsArgs, docArgs...)
		}
		existsSQL += ")"
		query = query.Where(existsSQL, existsArgs...)
		return query.Count(&assets).Error
	})
	if err != nil || !found {
		return false
	}
	switch mode {
	case "off":
		return false
	case "on":
		return true
	}
	return assets > 0
}
