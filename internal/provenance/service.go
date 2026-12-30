package provenance

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

// Service provides B18 evidence-chain provenance exports (W3C PROV-O JSON-LD /
// RDF Turtle) and point-in-time evidence snapshot queries strictly scoped to
// the caller's tenant.
type Service struct {
	db    *gorm.DB
	authz *authz.Service
}

func NewService(db *gorm.DB, authorization *authz.Service) *Service {
	return &Service{db: db, authz: authorization}
}

func (s *Service) isTenantAdmin(ctx context.Context, principal authz.Principal) (bool, error) {
	if strings.TrimSpace(principal.TenantID) == "" || strings.TrimSpace(principal.SubjectID) == "" {
		return false, apperror.ErrUnauthenticated
	}
	// API keys are scoped credentials and must never be elevated to tenant-wide
	// admin provenance access (prevents single-KB API keys from bypassing scope).
	if principal.CredentialType == "api_key" {
		return false, nil
	}
	var membership models.Membership
	err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		First(&membership, "user_id = ?", principal.SubjectID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("load tenant membership: %w", err)
	}
	return membership.Role == "owner" || membership.Role == "admin", nil
}

func (s *Service) authorizeAnswer(ctx context.Context, principal authz.Principal, messageID string) (models.Message, bool, error) {
	if strings.TrimSpace(principal.TenantID) == "" || strings.TrimSpace(principal.SubjectID) == "" {
		return models.Message{}, false, apperror.ErrUnauthenticated
	}
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return models.Message{}, false, apperror.Invalidf("messageId is required")
	}
	isAdmin, err := s.isTenantAdmin(ctx, principal)
	if err != nil {
		return models.Message{}, false, err
	}
	var msg models.Message
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Where("id = ?", messageID).First(&msg).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.Message{}, false, apperror.ErrNotFound
		}
		return models.Message{}, false, fmt.Errorf("load answer message: %w", err)
	}
	if msg.Role != "assistant" {
		return models.Message{}, false, apperror.Invalidf("provenance is only available for assistant answers")
	}
	if isAdmin {
		return msg, true, nil
	}
	// Non-admin callers may only inspect provenance of their own conversation
	// answers when they still hold read permission on the knowledge base.
	var conv models.Conversation
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Where("id = ?", msg.ConversationID).First(&conv).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.Message{}, false, apperror.ErrNotFound
		}
		return models.Message{}, false, fmt.Errorf("load conversation: %w", err)
	}
	if conv.UserID != principal.SubjectID {
		return models.Message{}, false, apperror.ErrForbidden
	}
	if s.authz != nil {
		if strings.TrimSpace(msg.KnowledgeBaseID) != "" {
			allowed, err := s.authz.AuthorizeResource(ctx, principal, authz.ResourceTarget{KnowledgeBaseID: msg.KnowledgeBaseID}, "read")
			if err != nil {
				return models.Message{}, false, err
			}
			if !allowed {
				return models.Message{}, false, apperror.ErrForbidden
			}
		} else {
			scope, err := s.authz.BuildScope(ctx, principal, authz.QueryTarget{})
			if err != nil {
				return models.Message{}, false, err
			}
			if len(scope.KnowledgeBaseIDs) == 0 {
				return models.Message{}, false, apperror.ErrForbidden
			}
			var citedKBs []string
			if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
				Model(&models.MessageCitation{}).
				Where("message_id = ? AND knowledge_base_id <> ''", msg.ID).
				Distinct().Pluck("knowledge_base_id", &citedKBs).Error; err != nil {
				return models.Message{}, false, fmt.Errorf("load cited knowledge bases: %w", err)
			}
			if len(citedKBs) > 0 && !anyKBAllowed(citedKBs, scope.KnowledgeBaseIDs) {
				return models.Message{}, false, apperror.ErrForbidden
			}
		}
	}
	return msg, false, nil
}

func anyKBAllowed(citedKBs, allowedKBs []string) bool {
	allowed := make(map[string]struct{}, len(allowedKBs))
	for _, id := range allowedKBs {
		allowed[id] = struct{}{}
	}
	for _, id := range citedKBs {
		if _, ok := allowed[id]; ok {
			return true
		}
	}
	return false
}

// GetAnswerProvenance returns the structured provenance chain for one answer.
func (s *Service) GetAnswerProvenance(ctx context.Context, principal authz.Principal, messageID string, includeText bool) (AnswerProvenance, error) {
	msg, isAdmin, err := s.authorizeAnswer(ctx, principal, messageID)
	if err != nil {
		return AnswerProvenance{}, err
	}
	return s.buildAnswerProvenance(ctx, principal, isAdmin, msg, includeText)
}

// ExportAnswerProvenance builds and signs a W3C PROV-O (JSON-LD or Turtle)
// document for one assistant answer and records an audit event.
func (s *Service) ExportAnswerProvenance(ctx context.Context, principal authz.Principal, messageID, format string, includeText bool) (ExportResult, error) {
	msg, isAdmin, err := s.authorizeAnswer(ctx, principal, messageID)
	if err != nil {
		return ExportResult{}, err
	}
	fmtNorm, err := normalizeExportFormat(format)
	if err != nil {
		return ExportResult{}, err
	}
	prov, err := s.buildAnswerProvenance(ctx, principal, isAdmin, msg, includeText)
	if err != nil {
		return ExportResult{}, err
	}
	var (
		body        []byte
		nodeCount   int
		contentType string
		ext         string
	)
	switch fmtNorm {
	case FormatJSONLD:
		body, nodeCount, err = RenderAnswerJSONLD(prov)
		contentType = "application/ld+json; charset=utf-8"
		ext = "jsonld"
	case FormatTurtle:
		body, nodeCount, err = RenderAnswerTurtle(prov)
		contentType = "text/turtle; charset=utf-8"
		ext = "ttl"
	}
	if err != nil {
		return ExportResult{}, err
	}
	res, err := signExport(body, fmtNorm, contentType, fmt.Sprintf("provenance-%s.%s", msg.ID, ext), nodeCount, prov.GeneratedAt)
	if err != nil {
		return ExportResult{}, fmt.Errorf("sign provenance export: %w", err)
	}
	_ = s.audit(ctx, principal, "provenance_export", msg.ID, fmt.Sprintf("format=%s;includeText=%t;nodes=%d;%s=%s", fmtNorm, includeText, nodeCount, res.DigestAlg, res.Digest))
	return res, nil
}

// GetPointInTimeSnapshot returns the active evidence state of a knowledge base
// (and optional single document chunks) at query.At. Restricted to tenant
// owner/admin so folder-ACL-scoped viewers cannot inspect sibling folders.
func (s *Service) GetPointInTimeSnapshot(ctx context.Context, principal authz.Principal, query PointInTimeQuery) (PointInTimeSnapshot, error) {
	kb, err := s.authorizeSnapshot(ctx, principal, query)
	if err != nil {
		return PointInTimeSnapshot{}, err
	}
	snap, err := s.buildPointInTimeSnapshot(ctx, principal.TenantID, kb, query)
	if err != nil {
		return PointInTimeSnapshot{}, err
	}
	_ = s.audit(ctx, principal, "provenance_snapshot", kb.ID, fmt.Sprintf("at=%s;doc=%s;docs=%d", query.At.UTC().Format(time.RFC3339), query.DocumentID, len(snap.Documents)))
	return snap, nil
}

// ExportPointInTimeSnapshot exports a point-in-time snapshot as signed JSON,
// W3C PROV-O JSON-LD, or RDF/Turtle.
func (s *Service) ExportPointInTimeSnapshot(ctx context.Context, principal authz.Principal, query PointInTimeQuery, format string) (ExportResult, error) {
	kb, err := s.authorizeSnapshot(ctx, principal, query)
	if err != nil {
		return ExportResult{}, err
	}
	fmtNorm, err := normalizeSnapshotFormat(format)
	if err != nil {
		return ExportResult{}, err
	}
	snap, err := s.buildPointInTimeSnapshot(ctx, principal.TenantID, kb, query)
	if err != nil {
		return ExportResult{}, err
	}
	var (
		body        []byte
		nodeCount   int
		contentType string
		ext         string
	)
	switch fmtNorm {
	case FormatJSON:
		body, err = json.MarshalIndent(snap, "", "  ")
		body = append(body, '\n')
		nodeCount = len(snap.Documents) + len(snap.Chunks)
		contentType = "application/json; charset=utf-8"
		ext = "json"
	case FormatJSONLD:
		body, nodeCount, err = RenderSnapshotJSONLD(snap)
		contentType = "application/ld+json; charset=utf-8"
		ext = "jsonld"
	case FormatTurtle:
		body, nodeCount, err = RenderSnapshotTurtle(snap)
		contentType = "text/turtle; charset=utf-8"
		ext = "ttl"
	}
	if err != nil {
		return ExportResult{}, err
	}
	tsSlug := snap.SnapshotAt.UTC().Format("20060102T150405Z")
	res, err := signExport(body, fmtNorm, contentType, fmt.Sprintf("snapshot-%s-%s.%s", kb.ID, tsSlug, ext), nodeCount, snap.GeneratedAt)
	if err != nil {
		return ExportResult{}, fmt.Errorf("sign provenance snapshot: %w", err)
	}
	_ = s.audit(ctx, principal, "provenance_snapshot", kb.ID, fmt.Sprintf("format=%s;at=%s;docs=%d;%s=%s", fmtNorm, snap.SnapshotAt.UTC().Format(time.RFC3339), len(snap.Documents), res.DigestAlg, res.Digest))
	return res, nil
}

func (s *Service) authorizeSnapshot(ctx context.Context, principal authz.Principal, query PointInTimeQuery) (models.KnowledgeBase, error) {
	isAdmin, err := s.isTenantAdmin(ctx, principal)
	if err != nil {
		return models.KnowledgeBase{}, err
	}
	if !isAdmin {
		return models.KnowledgeBase{}, apperror.ErrForbidden
	}
	kbID := strings.TrimSpace(query.KnowledgeBaseID)
	if kbID == "" {
		return models.KnowledgeBase{}, apperror.Invalidf("knowledgeBaseId is required")
	}
	if query.At.IsZero() {
		return models.KnowledgeBase{}, apperror.Invalidf("at timestamp is required")
	}
	var kb models.KnowledgeBase
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Where("id = ?", kbID).First(&kb).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return models.KnowledgeBase{}, apperror.ErrNotFound
		}
		return models.KnowledgeBase{}, fmt.Errorf("load snapshot knowledge base: %w", err)
	}
	return kb, nil
}

func normalizeExportFormat(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", FormatJSONLD, "json-ld":
		return FormatJSONLD, nil
	case FormatTurtle, "ttl", "rdf":
		return FormatTurtle, nil
	default:
		return "", apperror.Invalidf("format must be jsonld or turtle")
	}
}

func normalizeSnapshotFormat(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", FormatJSON:
		return FormatJSON, nil
	case FormatJSONLD, "json-ld":
		return FormatJSONLD, nil
	case FormatTurtle, "ttl", "rdf":
		return FormatTurtle, nil
	default:
		return "", apperror.Invalidf("format must be json, jsonld, or turtle")
	}
}

func sanitizeFilename(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "._")
	if out == "" {
		return "provenance-export"
	}
	return out
}

func signExport(body []byte, format, contentType, filename string, nodeCount int, generatedAt time.Time) (ExportResult, error) {
	signer := persistence.DefaultAuditChainSigner()
	digestAlg := signer.DigestAlgorithm()
	digestHex := hex.EncodeToString(signer.DigestBytes(body))
	sig, alg, kid, err := signer.SignExportPayloadStrict(body)
	if err != nil {
		return ExportResult{}, err
	}
	sha256Val := ""
	if !signer.Profile().IsSM() {
		sha256Val = digestHex
	}
	return ExportResult{
		Format:      format,
		ContentType: contentType,
		Filename:    sanitizeFilename(filename),
		Body:        body,
		DigestAlg:   digestAlg,
		Digest:      digestHex,
		SHA256:      sha256Val,
		Signature:   sig,
		SignAlg:     alg,
		SignKID:     kid,
		NodeCount:   nodeCount,
		GeneratedAt: generatedAt,
	}, nil
}

func (s *Service) audit(ctx context.Context, principal authz.Principal, action, resourceID, reason string) error {
	if principal.CredentialType == "api_key" && principal.CredentialID != "" {
		reason += ";credential=api_key:" + principal.CredentialID
	}
	return tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).Create(&models.AuditLog{
		TenantID:     principal.TenantID,
		ActorID:      principal.SubjectID,
		Action:       action,
		ResourceType: "provenance",
		ResourceID:   resourceID,
		Allowed:      true,
		Reason:       reason,
		RequestID:    principal.RequestID,
		IPAddress:    principal.IPAddress,
		UserAgent:    principal.UserAgent,
	}).Error
}
