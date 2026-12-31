package dlp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/authz"
	"github.com/hzc19970630/rag-platform/internal/contracts/metrics"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/redispubsub"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

const (
	StageIngest = "ingest"
	StageQuery  = "query"
	StageOutput = "output"

	MaxDryRunSampleBytes = 256 * 1024

	cacheTTL = 30 * time.Second
)

// PolicyView is the domain view of a persisted tenant or KB DLP policy.
type PolicyView struct {
	ID              string              `json:"id"`
	TenantID        string              `json:"tenantId"`
	KnowledgeBaseID string              `json:"knowledgeBaseId"`
	Enabled         bool                `json:"enabled"`
	Mode            string              `json:"mode"`
	ApplyOnIngest   bool                `json:"applyOnIngest"`
	ApplyOnQuery    bool                `json:"applyOnQuery"`
	ApplyOnOutput   bool                `json:"applyOnOutput"`
	BuiltinRules    []BuiltinRuleConfig `json:"builtinRules"`
	CustomRules     []CustomRuleConfig  `json:"customRules"`
	UpdatedBy       string              `json:"updatedBy"`
	CreatedAt       time.Time           `json:"createdAt"`
	UpdatedAt       time.Time           `json:"updatedAt"`
}

// UpsertInput creates or updates a tenant-default or KB-specific DLP policy.
type UpsertInput struct {
	KnowledgeBaseID string
	Enabled         bool
	Mode            string
	ApplyOnIngest   bool
	ApplyOnQuery    bool
	ApplyOnOutput   bool
	BuiltinRules    []BuiltinRuleConfig
	CustomRules     []CustomRuleConfig
}

type cachedPolicy struct {
	engine    *Engine
	spec      PolicySpec
	expiresAt time.Time
}

// Service manages tenant/KB DLP policies and caches compiled RE2 engines in
// memory so hot-path scans avoid repeated DB reads and regex recompilation.
type Service struct {
	db      *gorm.DB
	metrics metrics.Recorder

	mu    sync.RWMutex
	cache map[string]cachedPolicy

	invalidation *redispubsub.TenantInvalidator
}

func NewService(db *gorm.DB, recorder metrics.Recorder) *Service {
	if recorder == nil {
		recorder = metrics.Nop{}
	}
	s := &Service{
		db:      db,
		metrics: recorder,
		cache:   make(map[string]cachedPolicy, 16),
	}
	s.invalidation = redispubsub.NewTenantInvalidator(redispubsub.SubscriberConfig{
		Channel:           InvalidationChannel,
		ErrorPrefix:       "subscribe dlp invalidation channel",
		ReconnectLogEvent: "dlp_invalidation_pubsub_reconnecting",
		OnTenant:          s.invalidate,
		OnReset:           s.invalidateAll,
	})
	return s
}

func (s *Service) invalidate(tenantID string) {
	prefix := tenantID + "|"
	s.mu.Lock()
	for k := range s.cache {
		if strings.HasPrefix(k, prefix) {
			delete(s.cache, k)
		}
	}
	s.mu.Unlock()
}

func (s *Service) requireAdmin(ctx context.Context, principal authz.Principal) error {
	_, err := authz.CheckTenantAdminSession(ctx, s.db, principal, "owner", "admin")
	return err
}

// ListPolicies returns the tenant default policy plus any KB-level overrides.
func (s *Service) ListPolicies(ctx context.Context, principal authz.Principal) ([]PolicyView, error) {
	if err := s.requireAdmin(ctx, principal); err != nil {
		return nil, err
	}
	var rows []models.DLPPolicy
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
		Order("knowledge_base_id ASC, created_at ASC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list dlp policies: %w", err)
	}
	out := make([]PolicyView, 0, len(rows))
	for _, row := range rows {
		out = append(out, policyToView(row))
	}
	return out, nil
}

// UpsertPolicy validates, compiles, and saves a tenant or KB DLP policy.
func (s *Service) UpsertPolicy(ctx context.Context, principal authz.Principal, input UpsertInput) (PolicyView, error) {
	if err := s.requireAdmin(ctx, principal); err != nil {
		return PolicyView{}, err
	}
	kbID := strings.TrimSpace(input.KnowledgeBaseID)
	if kbID != "" {
		var count int64
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), principal.TenantID).
			Model(&models.KnowledgeBase{}).Where("id = ?", kbID).Count(&count).Error; err != nil {
			return PolicyView{}, fmt.Errorf("verify knowledge base: %w", err)
		}
		if count == 0 {
			return PolicyView{}, apperror.ErrNotFound
		}
	}
	builtins := input.BuiltinRules
	if len(builtins) == 0 {
		builtins = DefaultBuiltinRules()
	}
	spec := PolicySpec{
		Enabled:       input.Enabled,
		Mode:          strings.ToLower(strings.TrimSpace(input.Mode)),
		ApplyOnIngest: input.ApplyOnIngest,
		ApplyOnQuery:  input.ApplyOnQuery,
		ApplyOnOutput: input.ApplyOnOutput,
		BuiltinRules:  builtins,
		CustomRules:   input.CustomRules,
	}
	if spec.Mode == "" {
		spec.Mode = ModeMask
	}
	if _, err := Compile(spec); err != nil {
		return PolicyView{}, apperror.Invalidf("%v", err)
	}

	builtinsJSON, _ := json.Marshal(spec.BuiltinRules)
	customsJSON, _ := json.Marshal(spec.CustomRules)
	if len(spec.CustomRules) == 0 {
		customsJSON = []byte("[]")
	}

	now := time.Now().UTC()
	var saved models.DLPPolicy
	err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		var existing models.DLPPolicy
		findErr := tenantdb.MustScoped(tx, principal.TenantID).
			Where("knowledge_base_id = ?", kbID).First(&existing).Error
		if errors.Is(findErr, gorm.ErrRecordNotFound) {
			id, idErr := newDLPID()
			if idErr != nil {
				return idErr
			}
			saved = models.DLPPolicy{
				ID:              id,
				TenantID:        principal.TenantID,
				KnowledgeBaseID: kbID,
				Enabled:         spec.Enabled,
				Mode:            spec.Mode,
				ApplyOnIngest:   spec.ApplyOnIngest,
				ApplyOnQuery:    spec.ApplyOnQuery,
				ApplyOnOutput:   spec.ApplyOnOutput,
				BuiltinRules:    string(builtinsJSON),
				CustomRules:     string(customsJSON),
				UpdatedBy:       principal.SubjectID,
				CreatedAt:       now,
				UpdatedAt:       now,
			}
			if err := tx.Create(&saved).Error; err != nil {
				return fmt.Errorf("create dlp policy: %w", err)
			}
		} else if findErr != nil {
			return fmt.Errorf("load dlp policy: %w", findErr)
		} else {
			existing.Enabled = spec.Enabled
			existing.Mode = spec.Mode
			existing.ApplyOnIngest = spec.ApplyOnIngest
			existing.ApplyOnQuery = spec.ApplyOnQuery
			existing.ApplyOnOutput = spec.ApplyOnOutput
			existing.BuiltinRules = string(builtinsJSON)
			existing.UpdatedBy = principal.SubjectID
			existing.UpdatedAt = now
			updates := map[string]any{
				"enabled":         existing.Enabled,
				"mode":            existing.Mode,
				"apply_on_ingest": existing.ApplyOnIngest,
				"apply_on_query":  existing.ApplyOnQuery,
				"apply_on_output": existing.ApplyOnOutput,
				"builtin_rules":   existing.BuiltinRules,
				"updated_by":      existing.UpdatedBy,
				"updated_at":      existing.UpdatedAt,
			}
			if input.CustomRules != nil {
				existing.CustomRules = string(customsJSON)
				updates["custom_rules"] = existing.CustomRules
			}
			if err := tenantdb.MustScoped(tx, principal.TenantID).
				Model(&models.DLPPolicy{}).Where("id = ?", existing.ID).
				Updates(updates).Error; err != nil {
				return fmt.Errorf("update dlp policy: %w", err)
			}
			saved = existing
		}
		return tx.Create(&models.AuditLog{
			TenantID:     principal.TenantID,
			ActorID:      principal.SubjectID,
			Action:       "dlp_policy_updated",
			ResourceType: "dlp_policy",
			ResourceID:   saved.ID,
			Allowed:      true,
			Reason:       fmt.Sprintf("kb=%s;enabled=%t;mode=%s", kbID, saved.Enabled, saved.Mode),
			RequestID:    principal.RequestID,
			IPAddress:    principal.IPAddress,
			UserAgent:    principal.UserAgent,
		}).Error
	})
	if err != nil {
		return PolicyView{}, err
	}
	s.invalidate(principal.TenantID)
	s.publishInvalidation(ctx, principal.TenantID)
	return policyToView(saved), nil
}

// DeletePolicy removes a knowledge-base override so it falls back to the tenant
// default policy. Deleting the tenant default disables it instead.
func (s *Service) DeletePolicy(ctx context.Context, principal authz.Principal, id string) error {
	if err := s.requireAdmin(ctx, principal); err != nil {
		return err
	}
	err := tenantdb.InTx(ctx, s.db, principal.TenantID, func(tx *gorm.DB) error {
		var existing models.DLPPolicy
		if err := tenantdb.MustScoped(tx, principal.TenantID).First(&existing, "id = ?", id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrNotFound
			}
			return fmt.Errorf("load dlp policy: %w", err)
		}
		if err := tenantdb.MustScoped(tx, principal.TenantID).Delete(&models.DLPPolicy{}, "id = ?", id).Error; err != nil {
			return fmt.Errorf("delete dlp policy: %w", err)
		}
		return tx.Create(&models.AuditLog{
			TenantID:     principal.TenantID,
			ActorID:      principal.SubjectID,
			Action:       "dlp_policy_deleted",
			ResourceType: "dlp_policy",
			ResourceID:   existing.ID,
			Allowed:      true,
			Reason:       fmt.Sprintf("kb=%s", existing.KnowledgeBaseID),
			RequestID:    principal.RequestID,
			IPAddress:    principal.IPAddress,
			UserAgent:    principal.UserAgent,
		}).Error
	})
	if err != nil {
		return err
	}
	s.invalidate(principal.TenantID)
	s.publishInvalidation(ctx, principal.TenantID)
	return nil
}

// DryRun evaluates a sample text against either the supplied candidate policy
// or the effective persisted policy for tenant/KB without writing any raw PII.
func (s *Service) DryRun(ctx context.Context, principal authz.Principal, kbID, sample string, candidate *PolicySpec) (Result, error) {
	if err := s.requireAdmin(ctx, principal); err != nil {
		return Result{}, err
	}
	if len(sample) > MaxDryRunSampleBytes {
		return Result{}, apperror.Invalidf("sample exceeds maximum size of %d bytes", MaxDryRunSampleBytes)
	}
	var engine *Engine
	if candidate != nil {
		var err error
		engine, err = Compile(*candidate)
		if err != nil {
			return Result{}, apperror.Invalidf("%v", err)
		}
	} else {
		spec, loaded, err := s.resolve(ctx, principal.TenantID, strings.TrimSpace(kbID))
		if err != nil {
			return Result{}, err
		}
		if !spec.Enabled || loaded == nil {
			return Result{Text: sample}, nil
		}
		engine = loaded
	}
	return engine.Apply(sample), nil
}

// OutputDLPActive reports whether the effective DLP policy for (tenantID, kbID)
// is enabled and applies to output screening. It reuses the service's
// immediately-invalidated policy cache so enabling DLP on a tenant or knowledge
// base disables raw live SSE delta streaming with zero staleness on the same
// instance. Lookup errors fail closed (returning true, err).
func (s *Service) OutputDLPActive(ctx context.Context, tenantID, kbID string) (bool, error) {
	if s == nil {
		return false, nil
	}
	tenantID = strings.TrimSpace(tenantID)
	kbID = strings.TrimSpace(kbID)
	if tenantID == "" {
		return false, nil
	}
	spec, _, err := s.resolve(ctx, tenantID, kbID)
	if err != nil {
		return true, err
	}
	return spec.Enabled && spec.ApplyOnOutput, nil
}

// ApplyStage executes the effective tenant/KB policy for one pipeline stage
// (ingest, query, or output). It records Prometheus counters and (on block or
// detection) metadata-only audit rows containing rule IDs and counts only.
func (s *Service) ApplyStage(ctx context.Context, tenantID, kbID, stage, text string) (Result, error) {
	if s == nil || s.db == nil || strings.TrimSpace(tenantID) == "" || text == "" {
		return Result{Text: text}, nil
	}
	spec, engine, err := s.resolve(ctx, tenantID, kbID)
	if err != nil {
		return Result{Text: text}, err
	}
	if !spec.Enabled || engine == nil {
		return Result{Text: text}, nil
	}
	switch stage {
	case StageIngest:
		if !spec.ApplyOnIngest {
			return Result{Text: text}, nil
		}
	case StageQuery:
		if !spec.ApplyOnQuery {
			return Result{Text: text}, nil
		}
	case StageOutput:
		if !spec.ApplyOnOutput {
			return Result{Text: text}, nil
		}
	}
	res := engine.Apply(text)
	for _, f := range res.Findings {
		labels := metrics.Labels("stage", stage, "rule", f.Rule, "action", f.Action)
		for i := 0; i < f.Count; i++ {
			s.metrics.Inc("dlp_detections_total", labels)
		}
	}
	if res.Blocked {
		return res, fmt.Errorf("%w: blocked by DLP policy at stage %s (%s)", apperror.ErrDLPBlocked, stage, formatFindingSummary(res.Findings))
	}
	return res, nil
}

// BatchResult aggregates per-document or per-query DLP results across many
// text blocks so callers resolve policy once and emit a single audit row.
type BatchResult struct {
	Texts    []string
	Modified bool
	Blocked  bool
	Findings []FindingCount
	Total    int
}

// ApplyStageBatch resolves the effective tenant/KB policy once and scans every
// text in texts in linear O(sum(len(texts[i]))) time, aggregating findings so
// large multi-block documents write at most one audit log row.
func (s *Service) ApplyStageBatch(ctx context.Context, tenantID, kbID, stage string, texts []string) (BatchResult, error) {
	if s == nil || s.db == nil || strings.TrimSpace(tenantID) == "" || len(texts) == 0 {
		return BatchResult{Texts: texts}, nil
	}
	spec, engine, err := s.resolve(ctx, tenantID, kbID)
	if err != nil {
		return BatchResult{Texts: texts}, err
	}
	if !spec.Enabled || engine == nil {
		return BatchResult{Texts: texts}, nil
	}
	switch stage {
	case StageIngest:
		if !spec.ApplyOnIngest {
			return BatchResult{Texts: texts}, nil
		}
	case StageQuery:
		if !spec.ApplyOnQuery {
			return BatchResult{Texts: texts}, nil
		}
	case StageOutput:
		if !spec.ApplyOnOutput {
			return BatchResult{Texts: texts}, nil
		}
	}

	out := make([]string, len(texts))
	counts := make(map[string]*FindingCount, 8)
	var order []string
	total := 0
	modified := false
	for i, text := range texts {
		if text == "" {
			out[i] = ""
			continue
		}
		res := engine.Apply(text)
		for _, f := range res.Findings {
			key := f.Rule + "|" + f.Action
			fc, ok := counts[key]
			if !ok {
				fc = &FindingCount{Rule: f.Rule, Action: f.Action}
				counts[key] = fc
				order = append(order, key)
			}
			fc.Count += f.Count
			total += f.Count
		}
		if res.Blocked {
			findings := collectFindings(order, counts)
			recordMetrics(s.metrics, stage, findings)
			return BatchResult{
				Texts:    texts,
				Blocked:  true,
				Findings: findings,
				Total:    total,
			}, fmt.Errorf("%w: blocked by DLP policy at stage %s (%s)", apperror.ErrDLPBlocked, stage, formatFindingSummary(findings))
		}
		if res.Modified {
			modified = true
		}
		out[i] = res.Text
	}
	findings := collectFindings(order, counts)
	recordMetrics(s.metrics, stage, findings)
	return BatchResult{
		Texts:    out,
		Modified: modified,
		Findings: findings,
		Total:    total,
	}, nil
}

func collectFindings(order []string, counts map[string]*FindingCount) []FindingCount {
	if len(order) == 0 {
		return nil
	}
	out := make([]FindingCount, 0, len(order))
	for _, k := range order {
		out = append(out, *counts[k])
	}
	return out
}

func recordMetrics(rec metrics.Recorder, stage string, findings []FindingCount) {
	for _, f := range findings {
		labels := metrics.Labels("stage", stage, "rule", f.Rule, "action", f.Action)
		for i := 0; i < f.Count; i++ {
			rec.Inc("dlp_detections_total", labels)
		}
	}
}

// RecordEvent writes a metadata-only audit log entry describing DLP detections
// (never including raw matched PII text).
func (s *Service) RecordEvent(ctx context.Context, tenantID, actorID, stage, resourceType, resourceID string, blocked bool, findings []FindingCount) {
	if s == nil || s.db == nil || len(findings) == 0 || strings.TrimSpace(tenantID) == "" {
		return
	}
	if strings.TrimSpace(actorID) == "" {
		actorID = "system"
	}
	action := "dlp_masked"
	allowed := true
	if blocked {
		action = "dlp_blocked"
		allowed = false
	}
	_ = s.db.WithContext(tenantdb.WithTenant(ctx, tenantID)).Create(&models.AuditLog{
		TenantID:     tenantID,
		ActorID:      actorID,
		Action:       action,
		ResourceType: resourceType,
		ResourceID:   resourceID,
		Allowed:      allowed,
		Reason:       fmt.Sprintf("stage=%s;findings=%s", stage, formatFindingSummary(findings)),
	}).Error
}

// SummaryForTenant returns whether the tenant default policy is active and its
// rule counts for the compliance status overview.
func (s *Service) SummaryForTenant(ctx context.Context, tenantID string) (enabled bool, mode string, kbOverrides int, err error) {
	if s == nil || s.db == nil || strings.TrimSpace(tenantID) == "" {
		return false, ModeMask, 0, nil
	}
	var rows []models.DLPPolicy
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Find(&rows).Error; err != nil {
		return false, ModeMask, 0, err
	}
	mode = ModeMask
	for _, row := range rows {
		if row.KnowledgeBaseID == "" {
			enabled = row.Enabled
			mode = row.Mode
		} else if row.Enabled {
			kbOverrides++
		}
	}
	return enabled, mode, kbOverrides, nil
}

func (s *Service) resolve(ctx context.Context, tenantID, kbID string) (PolicySpec, *Engine, error) {
	key := tenantID + "|" + kbID
	now := time.Now()
	s.mu.RLock()
	cached, ok := s.cache[key]
	s.mu.RUnlock()
	if ok && now.Before(cached.expiresAt) {
		return cached.spec, cached.engine, nil
	}

	var rows []models.DLPPolicy
	q := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID)
	if kbID != "" {
		q = q.Where("knowledge_base_id IN ?", []string{"", kbID})
	} else {
		q = q.Where("knowledge_base_id = ''")
	}
	if err := q.Find(&rows).Error; err != nil {
		return PolicySpec{}, nil, fmt.Errorf("load dlp policy: %w", err)
	}
	var chosen *models.DLPPolicy
	for i := range rows {
		if rows[i].KnowledgeBaseID == kbID && kbID != "" {
			chosen = &rows[i]
			break
		}
		if rows[i].KnowledgeBaseID == "" && chosen == nil {
			chosen = &rows[i]
		}
	}
	var spec PolicySpec
	var engine *Engine
	if chosen != nil {
		view := policyToView(*chosen)
		spec = PolicySpec{
			Enabled:       view.Enabled,
			Mode:          view.Mode,
			ApplyOnIngest: view.ApplyOnIngest,
			ApplyOnQuery:  view.ApplyOnQuery,
			ApplyOnOutput: view.ApplyOnOutput,
			BuiltinRules:  view.BuiltinRules,
			CustomRules:   view.CustomRules,
		}
		if spec.Enabled {
			var err error
			engine, err = Compile(spec)
			if err != nil {
				return PolicySpec{}, nil, err
			}
		}
	}
	s.mu.Lock()
	if len(s.cache) > 512 {
		s.cache = make(map[string]cachedPolicy, 32)
	}
	s.cache[key] = cachedPolicy{engine: engine, spec: spec, expiresAt: now.Add(cacheTTL)}
	s.mu.Unlock()
	return spec, engine, nil
}

func policyToView(row models.DLPPolicy) PolicyView {
	var builtins []BuiltinRuleConfig
	if strings.TrimSpace(row.BuiltinRules) != "" {
		_ = json.Unmarshal([]byte(row.BuiltinRules), &builtins)
	}
	if len(builtins) == 0 {
		builtins = DefaultBuiltinRules()
	}
	var customs []CustomRuleConfig
	if strings.TrimSpace(row.CustomRules) != "" {
		_ = json.Unmarshal([]byte(row.CustomRules), &customs)
	}
	if customs == nil {
		customs = []CustomRuleConfig{}
	}
	return PolicyView{
		ID:              row.ID,
		TenantID:        row.TenantID,
		KnowledgeBaseID: row.KnowledgeBaseID,
		Enabled:         row.Enabled,
		Mode:            row.Mode,
		ApplyOnIngest:   row.ApplyOnIngest,
		ApplyOnQuery:    row.ApplyOnQuery,
		ApplyOnOutput:   row.ApplyOnOutput,
		BuiltinRules:    builtins,
		CustomRules:     customs,
		UpdatedBy:       row.UpdatedBy,
		CreatedAt:       row.CreatedAt,
		UpdatedAt:       row.UpdatedAt,
	}
}

func formatFindingSummary(findings []FindingCount) string {
	parts := make([]string, 0, len(findings))
	for _, f := range findings {
		parts = append(parts, fmt.Sprintf("%s:%s=%d", f.Rule, f.Action, f.Count))
	}
	return strings.Join(parts, ",")
}

func newDLPID() (string, error) {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate dlp id: %w", err)
	}
	return "dlp-" + hex.EncodeToString(buf), nil
}
