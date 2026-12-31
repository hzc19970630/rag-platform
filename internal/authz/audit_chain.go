package authz

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

const (
	auditVerifyBatchSize  = 500
	auditExportBatchSize  = 500
	defaultAuditExportMax = 10000
	maxAuditExportLimit   = 50000
)

// AuditChainVerification summarizes an O(n) streaming hash-chain check for one
// tenant.
type AuditChainVerification struct {
	TenantID           string    `json:"tenantId"`
	Valid              bool      `json:"valid"`
	Algorithm          string    `json:"algorithm"`
	KeyID              string    `json:"keyId,omitempty"`
	CheckedCount       int64     `json:"checkedCount"`
	LegacyCount        int64     `json:"legacyCount"`
	AnchorSeq          int64     `json:"anchorSeq"`
	FirstSeq           int64     `json:"firstSeq"`
	LastSeq            int64     `json:"lastSeq"`
	HeadHash           string    `json:"headHash"`
	HeadSignature      string    `json:"headSignature,omitempty"`
	HeadSignatureAlg   string    `json:"headSignatureAlg,omitempty"`
	HeadSignatureKeyID string    `json:"headSignatureKeyId,omitempty"`
	BrokenAtSeq        int64     `json:"brokenAtSeq,omitempty"`
	BrokenReason       string    `json:"brokenReason,omitempty"`
	VerifiedAt         time.Time `json:"verifiedAt"`
}

// AuditChainSummary is the lightweight status reported in compliance overview.
type AuditChainSummary struct {
	Algorithm          string     `json:"algorithm"`
	HMACConfigured     bool       `json:"hmacConfigured"`
	KeyID              string     `json:"keyId,omitempty"`
	LastSeq            int64      `json:"lastSeq"`
	LastHash           string     `json:"lastHash"`
	AnchorSeq          int64      `json:"anchorSeq"`
	LastVerifiedSeq    int64      `json:"lastVerifiedSeq"`
	LastVerifiedAt     *time.Time `json:"lastVerifiedAt,omitempty"`
	LastVerifiedValid  *bool      `json:"lastVerifiedValid,omitempty"`
	HeadSignature      string     `json:"headSignature,omitempty"`
	HeadSignatureAlg   string     `json:"headSignatureAlg,omitempty"`
	HeadSignatureKeyID string     `json:"headSignatureKeyId,omitempty"`
}

// AuditExportQuery configures a signed server-side audit export.
type AuditExportQuery struct {
	ActorID      string
	Action       string
	ResourceType string
	ResourceID   string
	Allowed      *bool
	From         *time.Time
	To           *time.Time
	Format       string // jsonl | csv
	Limit        int
}

// AuditExportResult carries the rendered export bytes plus cryptographic
// integrity metadata for response headers.
type AuditExportResult struct {
	Format           string
	ContentType      string
	Filename         string
	Body             []byte
	Count            int64
	DigestAlg        string
	Digest           string
	SHA256           string
	Signature        string
	SignAlg          string
	SignKID          string
	SignatureVersion string
	HeadSeq          int64
	HeadHash         string
	Truncated        bool
}

func (s *Service) requireAuditAdmin(ctx context.Context, principal Principal) error {
	if strings.TrimSpace(principal.TenantID) == "" || strings.TrimSpace(principal.SubjectID) == "" {
		return apperror.ErrUnauthenticated
	}
	if principal.CredentialType == "api_key" {
		return apperror.ErrForbidden
	}
	role, ok, err := s.auditStore.MemberRole(ctx, principal.TenantID, principal.SubjectID)
	if err != nil {
		return err
	}
	if !ok || (role != "owner" && role != "admin") {
		return apperror.ErrForbidden
	}
	return nil
}

// AuditChainStatus returns the tenant's current chain head and last verification
// outcome in O(1).
func (s *Service) AuditChainStatus(ctx context.Context, tenantID string) (AuditChainSummary, error) {
	signer := persistence.DefaultAuditChainSigner()
	summary := AuditChainSummary{
		Algorithm:      signer.Algorithm(),
		HMACConfigured: signer.HMACConfigured(),
		KeyID:          signer.KeyID(),
	}
	store, ok := s.auditStore.(AuditChainStore)
	if !ok || strings.TrimSpace(tenantID) == "" {
		return summary, nil
	}
	head, found, err := store.LoadChainHead(ctx, tenantID)
	if err != nil {
		return AuditChainSummary{}, err
	}
	if found {
		summary.LastSeq = head.LastSeq
		summary.LastHash = head.LastHash
		summary.AnchorSeq = head.AnchorSeq
		summary.LastVerifiedSeq = head.LastVerifiedSeq
		summary.LastVerifiedAt = head.LastVerifiedAt
		summary.LastVerifiedValid = head.LastVerifiedValid
		if sig, alg, kid := signer.SignChainHead(tenantID, head.LastSeq, head.LastHash); sig != "" {
			summary.HeadSignature = sig
			summary.HeadSignatureAlg = alg
			summary.HeadSignatureKeyID = kid
		}
	}
	return summary, nil
}

type auditChainSnapshotStore interface {
	InAuditVerifySnapshot(ctx context.Context, tenantID string, fn func(snapCtx context.Context) error) error
}

type auditChainCheckpointStore interface {
	FindAnchorCheckpoint(ctx context.Context, tenantID string, purgedUpTo int64) (models.AuditChainCheckpoint, bool, error)
}

// VerifyAuditChain verifies the tamper-evident hash chain for principal's
// tenant in O(n) time and O(1) memory using keyset pagination inside a single
// REPEATABLE READ read-only transaction on PostgreSQL so concurrent retention
// purges cannot race with verification.
func (s *Service) VerifyAuditChain(ctx context.Context, principal Principal) (AuditChainVerification, error) {
	if err := s.requireAuditAdmin(ctx, principal); err != nil {
		return AuditChainVerification{}, err
	}
	store, ok := s.auditStore.(AuditChainStore)
	if !ok {
		return AuditChainVerification{}, apperror.ErrNotReady
	}
	signer := persistence.DefaultAuditChainSigner()
	now := s.now().UTC()

	var (
		head        models.AuditChainHead
		hasHead     bool
		legacyCount int64
		result      AuditChainVerification
		lastSeq     int64
		lastHash    string
	)
	runVerify := func(readCtx context.Context) error {
		var err error
		head, hasHead, err = store.LoadChainHead(readCtx, principal.TenantID)
		if err != nil {
			return err
		}
		legacyCount, err = store.CountLegacyAudit(readCtx, principal.TenantID)
		if err != nil {
			return err
		}

		result = AuditChainVerification{
			TenantID:    principal.TenantID,
			Valid:       true,
			Algorithm:   signer.Algorithm(),
			KeyID:       signer.KeyID(),
			LegacyCount: legacyCount,
			AnchorSeq:   head.AnchorSeq,
			HeadHash:    head.LastHash,
			VerifiedAt:  now,
		}

		expectedSeq := int64(1)
		expectedPrev := persistence.GenesisAuditHash
		if hasHead && head.AnchorSeq > 0 {
			expectedSeq = head.AnchorSeq + 1
			expectedPrev = head.AnchorHash
		}

		cursor := head.AnchorSeq
		if !hasHead {
			batch, err := store.ListChainedBatch(readCtx, principal.TenantID, 0, 1)
			if err != nil {
				return err
			}
			if len(batch) > 0 {
				result.Valid = false
				result.BrokenAtSeq = batch[0].ChainSeq
				result.BrokenReason = "missing_chain_head"
			}
		} else if head.LastSeq < head.AnchorSeq {
			result.Valid = false
			result.BrokenAtSeq = head.AnchorSeq
			result.BrokenReason = "invalid_chain_head_bounds"
		} else if head.LastSeq > 0 && head.AnchorSeq == head.LastSeq && head.AnchorHash != head.LastHash {
			result.Valid = false
			result.BrokenAtSeq = head.LastSeq
			result.BrokenReason = "anchor_head_hash_mismatch"
		} else {
			if head.AnchorSeq > 0 {
				if cpStore, ok := s.auditStore.(auditChainCheckpointStore); ok {
					cp, found, cpErr := cpStore.FindAnchorCheckpoint(readCtx, principal.TenantID, head.AnchorSeq)
					if cpErr != nil {
						return cpErr
					}
					if !found {
						result.Valid = false
						result.BrokenAtSeq = head.AnchorSeq
						result.BrokenReason = "missing_anchor_checkpoint"
					} else if cp.AnchorHash != head.AnchorHash {
						result.Valid = false
						result.BrokenAtSeq = head.AnchorSeq
						result.BrokenReason = "anchor_checkpoint_hash_mismatch"
					}
				}
			}
			// Cap verification at the snapshot head.LastSeq so concurrent audit
			// writes committed during scanning never trigger false tamper alerts.
			// Enforce monotonic keyed-hash policy: once a keyed HMAC row appears,
			// any subsequent unkeyed row is rejected as an algorithm downgrade.
			seenKeyed := false
			for result.Valid && cursor < head.LastSeq {
				remaining := head.LastSeq - cursor
				batchLimit := auditVerifyBatchSize
				if remaining < int64(batchLimit) {
					batchLimit = int(remaining)
				}
				batch, err := store.ListChainedBatch(readCtx, principal.TenantID, cursor, batchLimit)
				if err != nil {
					return err
				}
				if len(batch) == 0 {
					break
				}
				reachedCap := false
				for _, row := range batch {
					if row.ChainSeq > head.LastSeq {
						reachedCap = true
						break
					}
					if result.FirstSeq == 0 {
						result.FirstSeq = row.ChainSeq
					}
					if row.ChainSeq != expectedSeq {
						result.Valid = false
						result.BrokenAtSeq = expectedSeq
						result.BrokenReason = fmt.Sprintf("sequence_gap:expected=%d,got=%d", expectedSeq, row.ChainSeq)
						break
					}
					if row.PrevHash != expectedPrev {
						result.Valid = false
						result.BrokenAtSeq = row.ChainSeq
						result.BrokenReason = "prev_hash_mismatch"
						break
					}
					if ok, reason := signer.VerifyEntry(row); !ok {
						result.Valid = false
						result.BrokenAtSeq = row.ChainSeq
						result.BrokenReason = reason
						break
					}
					isKeyed := persistence.IsKeyedAuditHashAlg(row.HashAlg)
					if seenKeyed && !isKeyed {
						result.Valid = false
						result.BrokenAtSeq = row.ChainSeq
						result.BrokenReason = "alg_downgrade_rejected"
						break
					}
					if isKeyed {
						seenKeyed = true
					}
					result.CheckedCount++
					lastSeq = row.ChainSeq
					lastHash = row.EntryHash
					expectedSeq = row.ChainSeq + 1
					expectedPrev = row.EntryHash
					cursor = row.ChainSeq
				}
				if !result.Valid || reachedCap || len(batch) < batchLimit {
					break
				}
			}
		}
		return nil
	}

	if snapStore, ok := s.auditStore.(auditChainSnapshotStore); ok {
		if err := snapStore.InAuditVerifySnapshot(ctx, principal.TenantID, runVerify); err != nil {
			return AuditChainVerification{}, err
		}
	} else {
		if err := runVerify(ctx); err != nil {
			return AuditChainVerification{}, err
		}
	}

	if result.Valid && hasHead {
		if head.LastSeq > head.AnchorSeq {
			if lastSeq != head.LastSeq || lastHash != head.LastHash {
				result.Valid = false
				result.BrokenAtSeq = head.LastSeq
				result.BrokenReason = "head_mismatch_or_tail_truncated"
			}
		} else if head.LastSeq > 0 && head.AnchorSeq == head.LastSeq && head.AnchorHash != head.LastHash {
			result.Valid = false
			result.BrokenAtSeq = head.LastSeq
			result.BrokenReason = "anchor_head_hash_mismatch"
		}
	}
	if lastSeq > 0 {
		result.LastSeq = lastSeq
		result.HeadHash = lastHash
	} else if hasHead {
		result.LastSeq = head.LastSeq
		result.HeadHash = head.LastHash
	}
	if result.Valid {
		if sig, alg, kid := signer.SignChainHead(principal.TenantID, result.LastSeq, result.HeadHash); sig != "" {
			result.HeadSignature = sig
			result.HeadSignatureAlg = alg
			result.HeadSignatureKeyID = kid
		}
	}

	if hasHead {
		_ = store.UpdateChainVerification(ctx, principal.TenantID, result.LastSeq, now, result.Valid)
	}
	_ = s.auditStore.Create(ctx, models.AuditLog{
		TenantID:     principal.TenantID,
		ActorID:      principal.SubjectID,
		Action:       "audit_verify",
		ResourceType: "audit_chain",
		ResourceID:   principal.TenantID,
		Allowed:      result.Valid,
		Reason:       fmt.Sprintf("valid=%t;checked=%d;legacy=%d;last_seq=%d;broken=%d:%s", result.Valid, result.CheckedCount, result.LegacyCount, result.LastSeq, result.BrokenAtSeq, result.BrokenReason),
		RequestID:    principal.RequestID,
		IPAddress:    principal.IPAddress,
		UserAgent:    principal.UserAgent,
	})
	return result, nil
}

type exportedAuditJSONL struct {
	ID           uint64 `json:"id"`
	TenantID     string `json:"tenantId"`
	ActorID      string `json:"actorId"`
	Action       string `json:"action"`
	ResourceType string `json:"resourceType"`
	ResourceID   string `json:"resourceId"`
	Allowed      bool   `json:"allowed"`
	Reason       string `json:"reason"`
	RequestID    string `json:"requestId"`
	IPAddress    string `json:"ipAddress"`
	UserAgent    string `json:"userAgent"`
	ChainSeq     int64  `json:"chainSeq"`
	PrevHash     string `json:"prevHash"`
	EntryHash    string `json:"entryHash"`
	HashAlg      string `json:"hashAlg"`
	HashKID      string `json:"hashKid,omitempty"`
	CreatedAt    string `json:"createdAt"`
}

// ExportAudit streams filtered tenant audit records in keyset-paginated O(n)
// batches, producing a SHA-256 + signed JSONL or CSV payload and recording an
// audit_export event.
func (s *Service) ExportAudit(ctx context.Context, principal Principal, query AuditExportQuery) (AuditExportResult, error) {
	if err := s.requireAuditAdmin(ctx, principal); err != nil {
		return AuditExportResult{}, err
	}
	store, ok := s.auditStore.(AuditChainStore)
	if !ok {
		return AuditExportResult{}, apperror.ErrNotReady
	}
	format := strings.ToLower(strings.TrimSpace(query.Format))
	if format == "" {
		format = "jsonl"
	}
	if format != "jsonl" && format != "csv" {
		return AuditExportResult{}, apperror.Invalidf("format must be jsonl or csv")
	}
	limit := query.Limit
	if limit <= 0 {
		limit = defaultAuditExportMax
	}
	if limit > maxAuditExportLimit {
		limit = maxAuditExportLimit
	}

	filter := AuditFilter{
		ActorID:      strings.TrimSpace(query.ActorID),
		Action:       strings.TrimSpace(query.Action),
		ResourceType: strings.TrimSpace(query.ResourceType),
		ResourceID:   strings.TrimSpace(query.ResourceID),
		Allowed:      query.Allowed,
		From:         query.From,
		To:           query.To,
	}

	signer := persistence.DefaultAuditChainSigner()
	var buf bytes.Buffer
	var jsonEnc *json.Encoder

	contentType := "application/x-ndjson; charset=utf-8"
	ext := "jsonl"
	if format == "csv" {
		contentType = "text/csv; charset=utf-8"
		ext = "csv"
		_, _ = buf.Write([]byte("\uFEFFid,createdAt,tenantId,actorId,action,resourceType,resourceId,allowed,reason,requestId,ipAddress,userAgent,chainSeq,prevHash,entryHash,hashAlg,hashKid\r\n"))
	} else {
		jsonEnc = json.NewEncoder(&buf)
		jsonEnc.SetEscapeHTML(false)
	}

	var (
		cursor    uint64
		written   int64
		truncated bool
	)
	for int(written) < limit {
		need := limit - int(written)
		batchLimit := auditExportBatchSize
		if need <= batchLimit {
			batchLimit = need + 1 // +1 sentinel detects truncation without extra query
		}
		rows, err := store.ListExportBatch(ctx, principal.TenantID, filter, cursor, batchLimit)
		if err != nil {
			return AuditExportResult{}, err
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			if int(written) >= limit {
				truncated = true
				break
			}
			ts := row.CreatedAt.UTC().Truncate(time.Microsecond).Format("2006-01-02T15:04:05.000000Z")
			if format == "jsonl" {
				_ = jsonEnc.Encode(exportedAuditJSONL{
					ID:           row.ID,
					TenantID:     row.TenantID,
					ActorID:      row.ActorID,
					Action:       row.Action,
					ResourceType: row.ResourceType,
					ResourceID:   row.ResourceID,
					Allowed:      row.Allowed,
					Reason:       row.Reason,
					RequestID:    row.RequestID,
					IPAddress:    row.IPAddress,
					UserAgent:    row.UserAgent,
					ChainSeq:     row.ChainSeq,
					PrevHash:     row.PrevHash,
					EntryHash:    row.EntryHash,
					HashAlg:      row.HashAlg,
					HashKID:      row.HashKID,
					CreatedAt:    ts,
				})
			} else {
				cols := []string{
					strconv.FormatUint(row.ID, 10),
					ts,
					row.TenantID,
					row.ActorID,
					row.Action,
					row.ResourceType,
					row.ResourceID,
					strconv.FormatBool(row.Allowed),
					row.Reason,
					row.RequestID,
					row.IPAddress,
					row.UserAgent,
					strconv.FormatInt(row.ChainSeq, 10),
					row.PrevHash,
					row.EntryHash,
					row.HashAlg,
					row.HashKID,
				}
				for i, col := range cols {
					if i > 0 {
						_, _ = buf.Write([]byte(","))
					}
					_, _ = buf.Write([]byte(csvEscape(col)))
				}
				_, _ = buf.Write([]byte("\r\n"))
			}
			cursor = row.ID
			written++
		}
		if truncated || len(rows) < batchLimit {
			break
		}
	}

	integrity, err := signer.SignExportBytes(buf.Bytes())
	if err != nil {
		return AuditExportResult{}, fmt.Errorf("sign audit export: %w", err)
	}

	head, _, _ := store.LoadChainHead(ctx, principal.TenantID)
	stamp := s.now().UTC().Format("20060102T150405Z")
	filename := fmt.Sprintf("audit-%s-%s.%s", principal.TenantID, stamp, ext)

	digestPrefix := integrity.Digest
	if len(digestPrefix) > 16 {
		digestPrefix = digestPrefix[:16]
	}
	_ = s.auditStore.Create(ctx, models.AuditLog{
		TenantID:     principal.TenantID,
		ActorID:      principal.SubjectID,
		Action:       "audit_export",
		ResourceType: "audit_chain",
		ResourceID:   principal.TenantID,
		Allowed:      true,
		Reason:       fmt.Sprintf("format=%s;count=%d;truncated=%t;%s=%s", format, written, truncated, integrity.DigestAlg, digestPrefix),
		RequestID:    principal.RequestID,
		IPAddress:    principal.IPAddress,
		UserAgent:    principal.UserAgent,
	})

	return AuditExportResult{
		Format:           format,
		ContentType:      contentType,
		Filename:         filename,
		Body:             buf.Bytes(),
		Count:            written,
		DigestAlg:        integrity.DigestAlg,
		Digest:           integrity.Digest,
		SHA256:           integrity.SHA256,
		Signature:        integrity.Signature,
		SignAlg:          integrity.SignAlg,
		SignKID:          integrity.SignKID,
		SignatureVersion: integrity.SignatureVersion,
		HeadSeq:          head.LastSeq,
		HeadHash:         head.LastHash,
		Truncated:        truncated,
	}, nil
}

// csvEscape neutralizes spreadsheet formula injection (=, +, -, @, tab, CR,
// LF, including after leading whitespace) and quotes RFC 4180 delimiters.
func csvEscape(raw string) string {
	if raw != "" {
		prefixNeeded := raw[0] == '\t' || raw[0] == '\r' || raw[0] == '\n'
		if !prefixNeeded {
			trimmed := strings.TrimLeftFunc(raw, unicode.IsSpace)
			if trimmed != "" {
				switch trimmed[0] {
				case '=', '+', '-', '@':
					prefixNeeded = true
				}
			}
		}
		if prefixNeeded {
			raw = "'" + raw
		}
	}
	if strings.ContainsAny(raw, "\",\r\n") {
		return `"` + strings.ReplaceAll(raw, `"`, `""`) + `"`
	}
	return raw
}
