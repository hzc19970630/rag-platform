package conversation

import (
	"context"
	"errors"
	"fmt"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const conversationDeleteBatchSize = 500

// SessionStore is the narrow persistence port for the session/message
// aggregate. The service no longer needs a *gorm.DB to create or read a
// conversation; another store can implement the same methods.
type SessionStore interface {
	Create(ctx context.Context, conversation models.Conversation) error
	List(ctx context.Context, tenantID, userID string, knowledgeBaseIDs []string) ([]models.Conversation, error)
	Load(ctx context.Context, tenantID, userID, conversationID string) (models.Conversation, error)
	Messages(ctx context.Context, tenantID, conversationID string) ([]models.Message, error)
	Touch(ctx context.Context, tenantID, conversationID string, values map[string]any) error
}

// SessionDeleter is an optional SessionStore extension for removing ephemeral
// or failed-preflight conversations without leaving orphan rows behind.
type SessionDeleter interface {
	Delete(ctx context.Context, tenantID, userID, conversationID string) error
}

// LegalHoldMatch mirrors the active legal hold metadata required to block
// and audit conversation deletions without coupling internal/conversation to
// internal/legalhold.
type LegalHoldMatch struct {
	HoldID     string
	CaseNumber string
	ScopeType  string
	CreatedBy  string
}

// LegalHoldGuard enforces B32 legal holds when deleting conversations whose
// persisted messages cite held documents.
type LegalHoldGuard interface {
	BatchHeldDocumentIDs(ctx context.Context, tenantID string, docs []models.Document) (map[string]LegalHoldMatch, error)
	RecordBlockedDeletion(ctx context.Context, tenantID, actorID, action, resourceType, resourceID, requestID, ipAddress, userAgent string, match LegalHoldMatch, source string)
}

type PostgresSessionStore struct {
	db        *gorm.DB
	legalHold LegalHoldGuard
}

func NewPostgresSessionStore(db *gorm.DB) *PostgresSessionStore {
	return &PostgresSessionStore{db: db}
}

func (s *PostgresSessionStore) SetLegalHoldGuard(guard LegalHoldGuard) {
	if s != nil {
		s.legalHold = guard
	}
}

func (s *PostgresSessionStore) Create(ctx context.Context, conversation models.Conversation) error {
	return s.db.WithContext(ctx).Create(&conversation).Error
}

func (s *PostgresSessionStore) List(ctx context.Context, tenantID, userID string, knowledgeBaseIDs []string) ([]models.Conversation, error) {
	var rows []models.Conversation
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		Where("user_id = ? AND knowledge_base_id IN ?", userID, knowledgeBaseIDs).
		Order("updated_at DESC").Limit(100).Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list conversations: %w", err)
	}
	return rows, nil
}

func (s *PostgresSessionStore) Load(ctx context.Context, tenantID, userID, conversationID string) (models.Conversation, error) {
	var conversation models.Conversation
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		Where("user_id = ? AND id = ?", userID, conversationID).First(&conversation).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.Conversation{}, apperror.ErrNotFound
		}
		return models.Conversation{}, fmt.Errorf("load conversation: %w", err)
	}
	return conversation, nil
}

func (s *PostgresSessionStore) Messages(ctx context.Context, tenantID, conversationID string) ([]models.Message, error) {
	var messages []models.Message
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		Where("conversation_id = ?", conversationID).Order("created_at, id").Find(&messages).Error; err != nil {
		return nil, fmt.Errorf("list messages: %w", err)
	}
	return messages, nil
}

func (s *PostgresSessionStore) Touch(ctx context.Context, tenantID, conversationID string, values map[string]any) error {
	return tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).
		Model(&models.Conversation{}).Where("id = ?", conversationID).Updates(values).Error
}

func (s *PostgresSessionStore) Delete(ctx context.Context, tenantID, userID, conversationID string) error {
	var blockedMatch *LegalHoldMatch
	err := tenantdb.InTx(ctx, s.db, tenantID, func(tx *gorm.DB) error {
		blockedMatch = nil
		var conv models.Conversation
		convQuery := tenantdb.MustScoped(tx, tenantID)
		if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
			convQuery = convQuery.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := convQuery.Where("user_id = ? AND id = ?", userID, conversationID).First(&conv).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return fmt.Errorf("load conversation for delete: %w", err)
		}
		var msgIDs []string
		if err := tenantdb.MustScoped(tx, tenantID).Model(&models.Message{}).
			Where("conversation_id = ?", conversationID).Pluck("id", &msgIDs).Error; err != nil {
			return fmt.Errorf("list conversation messages for delete: %w", err)
		}
		if len(msgIDs) > 0 {
			if tx.Migrator().HasTable(&models.MessageCitation{}) {
				if s.legalHold != nil {
					seenCited := make(map[string]struct{})
					var citedDocs []models.Document
					for start := 0; start < len(msgIDs); start += conversationDeleteBatchSize {
						end := min(start+conversationDeleteBatchSize, len(msgIDs))
						var citedRows []struct {
							DocumentID      string
							KnowledgeBaseID string
						}
						if err := tenantdb.MustScoped(tx, tenantID).
							Model(&models.MessageCitation{}).
							Select("DISTINCT document_id, knowledge_base_id").
							Where("message_id IN ? AND document_id <> ''", msgIDs[start:end]).
							Scan(&citedRows).Error; err != nil {
							return fmt.Errorf("load conversation citations for legal hold check: %w", err)
						}
						for _, row := range citedRows {
							kbID := row.KnowledgeBaseID
							if kbID == "" {
								kbID = conv.KnowledgeBaseID
							}
							key := row.DocumentID + "\x00" + kbID
							if _, dup := seenCited[key]; dup {
								continue
							}
							seenCited[key] = struct{}{}
							citedDocs = append(citedDocs, models.Document{
								ID:              row.DocumentID,
								TenantID:        tenantID,
								KnowledgeBaseID: kbID,
							})
						}
					}
					if len(citedDocs) > 0 {
						held, holdErr := s.legalHold.BatchHeldDocumentIDs(tenantdb.WithTx(ctx, tx), tenantID, citedDocs)
						if holdErr != nil {
							return fmt.Errorf("check conversation legal holds: %w", holdErr)
						}
						for _, doc := range citedDocs {
							if match, ok := held[doc.ID]; ok {
								cp := match
								blockedMatch = &cp
								return fmt.Errorf("%w: conversation cites document %s under legal hold %s (case %s)",
									apperror.ErrLegalHoldActive, doc.ID, match.HoldID, match.CaseNumber)
							}
						}
					}
				}
				for start := 0; start < len(msgIDs); start += conversationDeleteBatchSize {
					end := min(start+conversationDeleteBatchSize, len(msgIDs))
					if err := tenantdb.MustScoped(tx, tenantID).
						Where("message_id IN ?", msgIDs[start:end]).Delete(&models.MessageCitation{}).Error; err != nil {
						return fmt.Errorf("delete conversation citations: %w", err)
					}
				}
			}
			if err := tenantdb.MustScoped(tx, tenantID).
				Where("conversation_id = ?", conversationID).Delete(&models.Message{}).Error; err != nil {
				return fmt.Errorf("delete conversation messages: %w", err)
			}
		}
		if err := tenantdb.MustScoped(tx, tenantID).
			Where("user_id = ? AND id = ?", userID, conversationID).Delete(&models.Conversation{}).Error; err != nil {
			return fmt.Errorf("delete conversation: %w", err)
		}
		return nil
	})
	if err != nil {
		if blockedMatch != nil && s.legalHold != nil {
			s.legalHold.RecordBlockedDeletion(ctx, tenantID, userID, "delete", "conversation", conversationID, "", "", "", *blockedMatch, "api")
		}
		return err
	}
	return nil
}
