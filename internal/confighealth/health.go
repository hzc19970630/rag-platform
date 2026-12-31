// Package confighealth verifies the configuration chain the workbench exposes:
// model reachability, embedding dimension versus the vector index, RLS mode,
// backup freshness, license expiry, rerank reachability and drift between the
// running process and the stored/file configuration.
package confighealth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/configschema"
	"github.com/hzc19970630/rag-platform/internal/contracts/model"
	"github.com/hzc19970630/rag-platform/internal/modelregistry"
	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
	"github.com/hzc19970630/rag-platform/internal/platform/tenantdb"
	"gorm.io/gorm"
)

const (
	StatusOK      = "ok"
	StatusWarning = "warning"
	StatusError   = "error"
	StatusUnknown = "unknown"
	StatusSkipped = "skipped"
)

const (
	SeverityInfo    = "info"
	SeverityWarning = "warning"
	SeverityHigh    = "high"
)

// Check is one configuration verification.
type Check struct {
	ID          string
	Status      string
	Severity    string
	Summary     string
	Detail      string
	Remediation string
	CheckedAt   time.Time
}

// Report is the aggregate health view.
type Report struct {
	Status      string
	HighRisk    int
	Checks      []Check
	GeneratedAt time.Time
}

// ConnectionResult is one "test connection" outcome.
type ConnectionResult struct {
	Healthy   bool
	Error     string
	Dimension int
	CheckedAt time.Time
}

// Embedder is the narrow view of the ingestion embedding adapter the health
// check needs; the real adapter satisfies it.
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
	Dimension() int
	Name() string
}

// IndexStatus is one HNSW index as the health check needs it.
type IndexStatus struct {
	Name      string
	Dimension int
	Valid     bool
}

// IndexReport is the read-only index state. The composition root adapts the
// vector package into this shape so this package does not import an adapter.
type IndexReport struct {
	Indexes            []IndexStatus
	DimensionHistogram []DimensionCount
}

type DimensionCount struct {
	Dimension int
	Count     int64
}

// Service owns the checks. Probes are injectable so tests do not need network
// access or a live PostgreSQL.
type Service struct {
	db              *gorm.DB
	options         Options
	models          *modelregistry.Registry
	embedder        Embedder
	now             func() time.Time
	checkIndexes    func(context.Context) (IndexReport, error)
	indexDimension  func(context.Context) (int, bool, error)
	probeDeployment func(context.Context, model.Capability) (modelregistry.ProviderTestResult, error)
	probeProvider   func(context.Context, string, modelregistry.Actor, string) (modelregistry.ProviderTestResult, error)
}

type Options struct {
	DB *gorm.DB
	// Deployment values are passed as plain fields so this package does not
	// import the config loader.
	AppEnv              string
	EmbeddingDimension  int
	RerankSource        string
	BackupDir           string
	BackupMaxAgeHours   int
	LicenseExpiresAt    string
	RetrievalConfigFile string
	RetrievalFileHash   string
	Models              *modelregistry.Registry
	Embedder            Embedder
	Now                 func() time.Time
	// Index checks default to unavailable; the composition root supplies the
	// pgvector inspector.
	CheckIndexes   func(context.Context) (IndexReport, error)
	IndexDimension func(context.Context) (int, bool, error)
	// ProbeDeployment and ProbeProvider default to the model registry.
	ProbeDeployment func(context.Context, model.Capability) (modelregistry.ProviderTestResult, error)
	ProbeProvider   func(context.Context, string, modelregistry.Actor, string) (modelregistry.ProviderTestResult, error)
	// B8/B31 compliance & cryptographic agility health inputs.
	CryptoProfile           string
	CredentialCipher        string
	ObjectCipher            string
	SM2SigningEnabled       bool
	SM2KeyID                string
	SM2PublicKeyFingerprint string
	KMSProvider             string
	KMSKeyID                string
	CheckKMSReady           func(context.Context) error
	S3SSEMode               string
	ModelEgressMode         string
	AuditHMACSet            bool
	CheckAuditChain         func(ctx context.Context, tenantID string) (lastSeq int64, lastVerifiedValid *bool, err error)
	// B25 break-glass local admin login visibility.
	LocalAdminLoginEnabled bool
	LocalAdminMFARequired  bool
	IDPEnabled             bool
	// CheckDisabledShadowRLSTriggers optionally overrides the PostgreSQL
	// pg_trigger query for disabled rls_shadow_write triggers in shadow mode.
	CheckDisabledShadowRLSTriggers func(context.Context) (int64, error)
	// D4 external connector plugin types loaded at startup.
	ExternalConnectorPlugins []string
	// Pluggable keyword search backend (Pillar B) and external layout parser
	// provider (Pillar C) runtime posture.
	SearchBackend          string
	ExternalParserProvider string
}

func NewService(options Options) *Service {
	service := &Service{
		db: options.DB, options: options, models: options.Models,
		embedder: options.Embedder, now: options.Now,
		checkIndexes:    options.CheckIndexes,
		indexDimension:  options.IndexDimension,
		probeDeployment: options.ProbeDeployment,
		probeProvider:   options.ProbeProvider,
	}
	if service.now == nil {
		service.now = time.Now
	}
	if service.checkIndexes == nil {
		service.checkIndexes = func(context.Context) (IndexReport, error) {
			return IndexReport{}, fmt.Errorf("index inspector is not configured")
		}
	}
	if service.indexDimension == nil {
		service.indexDimension = func(context.Context) (int, bool, error) {
			return 0, false, fmt.Errorf("index inspector is not configured")
		}
	}
	if service.probeDeployment == nil && options.Models != nil {
		service.probeDeployment = options.Models.TestDeploymentCapability
	}
	if service.probeProvider == nil && options.Models != nil {
		service.probeProvider = options.Models.TestProvider
	}
	return service
}

// Health runs every check for one tenant. DB-scoped checks only see the
// caller's tenant; the deployment tier is the same for everyone.
func (s *Service) Health(ctx context.Context, tenantID string) (Report, error) {
	now := s.now().UTC()
	var modelStatuses []modelregistry.HealthStatus
	if s.models != nil {
		healthCtx := ctx
		if tenantID != "" {
			healthCtx = tenantdb.WithTenant(ctx, tenantID)
		}
		modelStatuses = s.models.Health(healthCtx)
	}
	var (
		cachedIndexReport IndexReport
		cachedIndexErr    error
		hasIndexReport    bool
	)
	loadIndexReport := func() (IndexReport, error) {
		if !hasIndexReport {
			cachedIndexReport, cachedIndexErr = s.checkIndexes(ctx)
			hasIndexReport = true
		}
		return cachedIndexReport, cachedIndexErr
	}
	checks := []Check{
		s.modelCheckFromStatuses(modelStatuses, now, model.CapabilityChat),
		s.modelCheckFromStatuses(modelStatuses, now, model.CapabilityEmbedding),
		s.modelCheckFromStatuses(modelStatuses, now, model.CapabilityRerank),
		s.tenantModelCheckFromStatuses(modelStatuses, tenantID, now),
		s.indexCheckWith(now, loadIndexReport),
		s.dimensionCheckWith(ctx, tenantID, now, loadIndexReport),
		s.rlsCheck(ctx, now),
		s.backupCheck(now),
		s.licenseCheck(now),
		s.fileDriftCheck(now),
		s.storedDriftCheck(ctx, tenantID, now),
		s.cryptoProfileCheck(now),
		s.kmsCheck(ctx, now),
		s.storageEncryptionCheck(now),
		s.modelEgressCheck(now),
		s.auditChainCheck(ctx, tenantID, now),
	}
	if s.options.LocalAdminLoginEnabled {
		checks = append(checks, s.localAdminCheck(now), s.localAdminMFACheck(now))
	}
	if len(s.options.ExternalConnectorPlugins) > 0 {
		checks = append(checks, s.connectorPluginsCheck(now))
	}
	if strings.TrimSpace(s.options.SearchBackend) != "" {
		checks = append(checks, s.searchBackendCheck(now))
	}
	if strings.TrimSpace(s.options.ExternalParserProvider) != "" {
		checks = append(checks, s.externalParserCheck(now))
	}
	report := Report{Checks: checks, GeneratedAt: now, Status: StatusOK}
	for _, check := range checks {
		if check.Severity == SeverityHigh && check.Status != StatusOK && check.Status != StatusSkipped && check.Status != StatusUnknown {
			report.HighRisk++
		}
		switch check.Status {
		case StatusError:
			report.Status = StatusError
		case StatusWarning:
			if report.Status != StatusError {
				report.Status = StatusWarning
			}
		}
	}
	return report, nil
}

// TestConnection probes one capability with the stored deployment or tenant
// provider. Credentials never come from the request body.
func (s *Service) TestConnection(ctx context.Context, tenantID string, actor modelregistry.Actor, capability, providerID string) (ConnectionResult, error) {
	now := s.now().UTC()
	if strings.TrimSpace(providerID) != "" {
		if s.probeProvider == nil {
			return ConnectionResult{}, apperror.Invalidf("model catalog is not available")
		}
		result, err := s.probeProvider(ctx, tenantID, actor, providerID)
		if err != nil {
			return ConnectionResult{}, err
		}
		return ConnectionResult{Healthy: result.Healthy, Error: result.Error, CheckedAt: now}, nil
	}
	kind, ok := parseCapability(capability)
	if !ok {
		return ConnectionResult{}, apperror.Invalidf("capability must be chat, embedding or rerank")
	}
	if s.probeDeployment == nil {
		return ConnectionResult{}, apperror.Invalidf("deployment models are not available")
	}
	result, err := s.probeDeployment(ctx, kind)
	if err != nil {
		return ConnectionResult{}, err
	}
	connection := ConnectionResult{Healthy: result.Healthy, Error: result.Error, CheckedAt: now}
	if kind == model.CapabilityEmbedding && result.Healthy {
		if s.embedder == nil {
			connection.Healthy = false
			connection.Error = "embedding adapter is not available"
			return connection, nil
		}
		vectors, err := s.embedder.Embed(ctx, []string{"configuration dimension probe"})
		if err != nil {
			connection.Healthy = false
			connection.Error = err.Error()
			return connection, nil
		}
		dimension := 0
		if len(vectors) > 0 {
			dimension = len(vectors[0])
		}
		connection.Dimension = dimension
		if dimension != s.options.EmbeddingDimension {
			connection.Healthy = false
			connection.Error = fmt.Sprintf("embedding returned dimension %d, configured %d", dimension, s.options.EmbeddingDimension)
		}
	}
	return connection, nil
}

func parseCapability(value string) (model.Capability, bool) {
	switch model.Capability(strings.ToLower(strings.TrimSpace(value))) {
	case model.CapabilityChat:
		return model.CapabilityChat, true
	case model.CapabilityEmbedding:
		return model.CapabilityEmbedding, true
	case model.CapabilityRerank:
		return model.CapabilityRerank, true
	default:
		return "", false
	}
}

func (s *Service) modelCheck(ctx context.Context, now time.Time, capability model.Capability) Check {
	if s.models == nil {
		return s.modelCheckFromStatuses(nil, now, capability)
	}
	return s.modelCheckFromStatuses(s.models.Health(ctx), now, capability)
}

func (s *Service) modelCheckFromStatuses(statuses []modelregistry.HealthStatus, now time.Time, capability model.Capability) Check {
	id := "model." + string(capability)
	if s.models == nil {
		return newCheck(id, StatusUnknown, SeverityInfo, "模型目录不可用", "", "确认 API 进程已完成模型装配", now)
	}
	relevant := make([]modelregistry.HealthStatus, 0, len(statuses))
	for _, status := range statuses {
		if status.Source == "deployment" && status.Capability == string(capability) {
			relevant = append(relevant, status)
		}
	}
	if len(relevant) == 0 {
		return newCheck(id, StatusWarning, SeverityHigh, "没有可用模型", "部署模型目录中没有承担 "+string(capability)+" 的模型", "在 env 或租户模型供应商中配置该能力", now)
	}
	failed := make([]string, 0)
	for _, status := range relevant {
		if status.Healthy {
			continue
		}
		message := status.Model + " (" + status.Provider + ")"
		if status.Error != "" {
			message += ": " + status.Error
		}
		failed = append(failed, message)
	}
	if len(failed) == 0 {
		return newCheck(id, StatusOK, SeverityInfo, "模型端点可达", strings.Join(modelNames(relevant), ", "), "", now)
	}
	severity := SeverityHigh
	if capability == model.CapabilityRerank && s.options.RerankSource == "none" {
		severity = SeverityWarning
	}
	return newCheck(id, StatusError, severity, "模型端点不可达", strings.Join(failed, "; "), "检查模型服务与网络，或在模型供应商页面测试连接", now)
}

func (s *Service) tenantModelCheck(ctx context.Context, tenantID string, now time.Time) Check {
	if s.models == nil || tenantID == "" {
		return s.tenantModelCheckFromStatuses(nil, tenantID, now)
	}
	return s.tenantModelCheckFromStatuses(s.models.Health(tenantdb.WithTenant(ctx, tenantID)), tenantID, now)
}

func (s *Service) tenantModelCheckFromStatuses(statuses []modelregistry.HealthStatus, tenantID string, now time.Time) Check {
	id := "model.tenant_providers"
	if s.models == nil {
		return newCheck(id, StatusSkipped, SeverityInfo, "租户模型供应商不可用", "", "", now)
	}
	if tenantID == "" {
		return newCheck(id, StatusSkipped, SeverityInfo, "无租户上下文", "", "", now)
	}
	tenantStatuses := make([]modelregistry.HealthStatus, 0)
	for _, status := range statuses {
		// Deployment entries keep the provider source; tenant entries name the
		// provider row, so a status whose provider belongs to no deployment entry
		// is tenant-owned. The registry reports both under one snapshot.
		if status.Source == "tenant" {
			tenantStatuses = append(tenantStatuses, status)
		}
	}
	if len(tenantStatuses) == 0 {
		return newCheck(id, StatusSkipped, SeverityInfo, "未配置租户模型供应商", "当前租户使用部署默认模型", "", now)
	}
	failed := make([]string, 0)
	for _, status := range tenantStatuses {
		if !status.Healthy {
			failed = append(failed, status.Model+": "+status.Error)
		}
	}
	if len(failed) == 0 {
		return newCheck(id, StatusOK, SeverityInfo, "租户模型供应商可达", strings.Join(modelNames(tenantStatuses), ", "), "", now)
	}
	return newCheck(id, StatusError, SeverityHigh, "租户模型供应商不可达", strings.Join(failed, "; "), "在租户模型供应商页面重新测试连接或更新凭据", now)
}

func modelNames(statuses []modelregistry.HealthStatus) []string {
	names := make([]string, 0, len(statuses))
	for _, status := range statuses {
		names = append(names, status.Model)
	}
	return names
}

func (s *Service) indexCheck(ctx context.Context, now time.Time) Check {
	return s.indexCheckWith(now, func() (IndexReport, error) {
		return s.checkIndexes(ctx)
	})
}

func (s *Service) indexCheckWith(now time.Time, loadIndexes func() (IndexReport, error)) Check {
	const id = "index.valid"
	if s.db == nil {
		return newCheck(id, StatusUnknown, SeverityInfo, "无法检查向量索引", "数据库不可用", "", now)
	}
	report, err := loadIndexes()
	if err != nil {
		return newCheck(id, StatusUnknown, SeverityHigh, "无法检查向量索引", err.Error(), "确认数据库连接与 pgvector 扩展", now)
	}
	if len(report.Indexes) == 0 {
		return newCheck(id, StatusWarning, SeverityHigh, "尚未建立 HNSW 索引", "检索将退化为顺序扫描", "运行 make embed-index 建立索引", now)
	}
	invalid := make([]string, 0)
	for _, status := range report.Indexes {
		if !status.Valid {
			invalid = append(invalid, status.Name)
		}
	}
	if len(invalid) > 0 {
		return newCheck(id, StatusError, SeverityHigh, "存在无效向量索引", strings.Join(invalid, ", "), "重建失败的索引（make embed-index）", now)
	}
	return newCheck(id, StatusOK, SeverityInfo, "向量索引有效", fmt.Sprintf("%d 个索引", len(report.Indexes)), "", now)
}

func (s *Service) dimensionCheck(ctx context.Context, tenantID string, now time.Time) Check {
	return s.dimensionCheckWith(ctx, tenantID, now, func() (IndexReport, error) {
		return s.checkIndexes(ctx)
	})
}

func (s *Service) dimensionCheckWith(ctx context.Context, tenantID string, now time.Time, loadIndexes func() (IndexReport, error)) Check {
	const id = "embedding.dimension"
	if s.db == nil {
		return newCheck(id, StatusUnknown, SeverityInfo, "无法检查 embedding 维度", "数据库不可用", "", now)
	}
	bindings := make(map[int][]string)
	if tenantID != "" {
		var rows []struct {
			ID                 string
			EmbeddingDimension int
		}
		if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Model(&models.KnowledgeBase{}).
			Select("id, embedding_dimension").Find(&rows).Error; err != nil {
			return newCheck(id, StatusUnknown, SeverityInfo, "无法读取知识库绑定", err.Error(), "", now)
		}
		for _, row := range rows {
			dimension := row.EmbeddingDimension
			if dimension == 0 {
				dimension = s.options.EmbeddingDimension
			}
			if dimension > 0 {
				bindings[dimension] = append(bindings[dimension], row.ID)
			}
		}
	}
	if len(bindings) == 0 {
		// No tenant bindings: keep the deployment-level contract check.
		indexDimension, found, err := s.indexDimension(ctx)
		if err != nil {
			return newCheck(id, StatusUnknown, SeverityHigh, "无法读取索引维度", err.Error(), "确认 pgvector 索引目录可读", now)
		}
		if !found {
			return newCheck(id, StatusWarning, SeverityHigh, "没有可用的 serving 索引", "无法确认向量维度", "运行 make embed-index", now)
		}
		if indexDimension != s.options.EmbeddingDimension {
			return newCheck(id, StatusError, SeverityHigh, "部署 embedding 维度与索引不一致",
				fmt.Sprintf("EMBEDDING_DIMENSION=%d，索引维度=%d", s.options.EmbeddingDimension, indexDimension),
				"要么恢复原维度，要么运行 make embed-rebuild 迁移索引", now)
		}
		return newCheck(id, StatusOK, SeverityInfo, "embedding 维度一致", fmt.Sprintf("维度 %d", indexDimension), "", now)
	}
	report, err := loadIndexes()
	if err != nil {
		return newCheck(id, StatusUnknown, SeverityHigh, "无法读取向量索引", err.Error(), "确认 pgvector 索引目录可读", now)
	}
	indexed := make(map[int]bool, len(report.Indexes))
	for _, index := range report.Indexes {
		if index.Valid && index.Dimension > 0 {
			indexed[index.Dimension] = true
		}
	}
	if len(indexed) == 0 {
		return newCheck(id, StatusWarning, SeverityHigh, "没有可用的 serving 索引", "无法确认向量维度", "运行 make embed-index", now)
	}
	missing := make([]string, 0)
	for dimension, ids := range bindings {
		if !indexed[dimension] {
			missing = append(missing, fmt.Sprintf("%d:%s", dimension, strings.Join(ids, ",")))
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return newCheck(id, StatusError, SeverityHigh, "知识库 embedding 绑定没有可用索引",
			strings.Join(missing, "; "), "为对应维度建立 HNSW 索引（make embed-index 或迁移作业）", now)
	}
	dimensions := make([]string, 0, len(bindings))
	for dimension := range bindings {
		dimensions = append(dimensions, strconv.Itoa(dimension))
	}
	sort.Strings(dimensions)
	return newCheck(id, StatusOK, SeverityInfo, "知识库 embedding 绑定均有索引", "维度 "+strings.Join(dimensions, ", "), "", now)
}

func (s *Service) countDisabledShadowRLSTriggers(ctx context.Context) (int64, error) {
	if s.options.CheckDisabledShadowRLSTriggers != nil {
		return s.options.CheckDisabledShadowRLSTriggers(ctx)
	}
	if s.db == nil || s.db.Dialector == nil || s.db.Dialector.Name() != "postgres" {
		return 0, nil
	}
	var disabled int64
	if err := s.db.WithContext(ctx).Raw(`
SELECT COUNT(*)
FROM pg_trigger t
JOIN pg_class c ON c.oid = t.tgrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = 'public'
  AND t.tgname = 'rls_shadow_write'
  AND NOT t.tgisinternal
  AND t.tgenabled = 'D'`).Scan(&disabled).Error; err != nil {
		return 0, err
	}
	return disabled, nil
}

func (s *Service) rlsCheck(ctx context.Context, now time.Time) Check {
	const id = "rls.mode"
	mode := strings.ToLower(strings.TrimSpace(string(tenantdb.CurrentRLSMode())))
	if mode == "" {
		mode = "off"
	}
	if s.options.AppEnv == "production" && mode != "enforce" {
		return newCheck(id, StatusError, SeverityHigh, "生产环境未强制 RLS", "TENANT_RLS_MODE="+mode, "生产必须使用 enforce 并拆分数据库角色", now)
	}
	if mode == "shadow" {
		disabled, err := s.countDisabledShadowRLSTriggers(ctx)
		if err == nil && disabled > 0 {
			return newCheck(id, StatusWarning, SeverityHigh,
				"RLS 处于 shadow 模式（影子触发器已禁用）",
				fmt.Sprintf("migration 0065 已默认禁用 rls_shadow_write 影子触发器，当前 shadow 模式不会记录越权写；请切换 TENANT_RLS_MODE=enforce 或显式运行 ./scripts/m13_rls_mode.sh shadow（已禁用 %d 张表）", disabled),
				"请切换 TENANT_RLS_MODE=enforce 或显式运行 ./scripts/m13_rls_mode.sh shadow",
				now)
		}
		return newCheck(id, StatusWarning, SeverityHigh, "RLS 处于 shadow 模式", "shadow 只记录越权写，不阻断", "生产切换为 enforce 并复跑 RLS 负向用例", now)
	}
	return newCheck(id, StatusOK, SeverityInfo, "RLS 模式可用", mode, "", now)
}

func (s *Service) backupCheck(now time.Time) Check {
	const id = "backup.age"
	if strings.TrimSpace(s.options.BackupDir) == "" {
		return newCheck(id, StatusUnknown, SeverityInfo, "未配置备份目录", "BACKUP_DIR 为空，无法校验备份时效", "挂载备份目录并设置 BACKUP_DIR 与 BACKUP_MAX_AGE_HOURS", now)
	}
	latest, found, err := newestBackup(s.options.BackupDir)
	if err != nil {
		return newCheck(id, StatusWarning, SeverityHigh, "备份目录不可读", err.Error(), "确认 BACKUP_DIR 挂载与权限", now)
	}
	if !found {
		return newCheck(id, StatusWarning, SeverityHigh, "尚无备份文件", s.options.BackupDir, "运行 make backup-postgres 或 backup-basebackup", now)
	}
	maxAge := time.Duration(s.options.BackupMaxAgeHours) * time.Hour
	if maxAge <= 0 {
		maxAge = 24 * time.Hour
	}
	age := now.Sub(latest)
	if age > maxAge {
		return newCheck(id, StatusWarning, SeverityHigh, "备份已过期",
			fmt.Sprintf("最近备份 %s，已 %s", latest.Format(time.RFC3339), age.Round(time.Minute)),
			"检查定时备份任务并立即执行一次备份", now)
	}
	return newCheck(id, StatusOK, SeverityInfo, "备份时效正常", fmt.Sprintf("最近备份 %s", latest.Format(time.RFC3339)), "", now)
}

func newestBackup(dir string) (time.Time, bool, error) {
	var latest time.Time
	found := false
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		name := strings.ToLower(entry.Name())
		if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".json") {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !found || info.ModTime().After(latest) {
			latest = info.ModTime()
			found = true
		}
		return nil
	})
	return latest, found, err
}

func (s *Service) licenseCheck(now time.Time) Check {
	const id = "license.expiry"
	value := strings.TrimSpace(s.options.LicenseExpiresAt)
	if value == "" {
		return newCheck(id, StatusUnknown, SeverityInfo, "未配置许可证", "LICENSE_EXPIRES_AT 为空；当前没有许可签发机制", "商业分发前接入许可证并把到期日写入 LICENSE_EXPIRES_AT", now)
	}
	expires, err := parseLicenseDate(value)
	if err != nil {
		return newCheck(id, StatusWarning, SeverityHigh, "许可证日期无效", err.Error(), "使用 RFC3339 或 YYYY-MM-DD", now)
	}
	if now.After(expires) {
		return newCheck(id, StatusError, SeverityHigh, "许可证已过期", expires.Format(time.RFC3339), "更新许可证或停止对外服务", now)
	}
	if expires.Sub(now) < 30*24*time.Hour {
		return newCheck(id, StatusWarning, SeverityHigh, "许可证即将到期", expires.Format(time.RFC3339), "提前续期", now)
	}
	return newCheck(id, StatusOK, SeverityInfo, "许可证有效", expires.Format(time.RFC3339), "", now)
}

func parseLicenseDate(value string) (time.Time, error) {
	layouts := []string{time.RFC3339, time.RFC3339Nano, "2006-01-02"}
	for _, layout := range layouts {
		parsed, err := time.Parse(layout, value)
		if err == nil {
			return parsed, nil
		}
	}
	return time.Time{}, fmt.Errorf("LICENSE_EXPIRES_AT must be RFC3339 or YYYY-MM-DD, got %q", value)
}

func (s *Service) fileDriftCheck(now time.Time) Check {
	const id = "drift.retrieval_file"
	path := strings.TrimSpace(s.options.RetrievalConfigFile)
	if path == "" {
		return newCheck(id, StatusSkipped, SeverityInfo, "未使用检索配置文件", "", "", now)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) && s.options.RetrievalFileHash == "" {
			return newCheck(id, StatusOK, SeverityInfo, "检索配置文件未启用", "启动时文件不存在，使用 schema 默认值", "", now)
		}
		return newCheck(id, StatusWarning, SeverityInfo, "无法读取检索配置文件", err.Error(), "确认 RETRIEVAL_CONFIG_FILE 可读", now)
	}
	sum := sha256.Sum256(raw)
	current := hex.EncodeToString(sum[:])
	if s.options.RetrievalFileHash == "" {
		return newCheck(id, StatusWarning, SeverityHigh, "检索配置文件在启动后出现", path, "重启 API/Worker 使配置生效", now)
	}
	if current != s.options.RetrievalFileHash {
		return newCheck(id, StatusWarning, SeverityHigh, "检索配置文件已变更但进程未重启", path, "重启 API/Worker 使部署层配置生效", now)
	}
	return newCheck(id, StatusOK, SeverityInfo, "检索配置文件与进程一致", path, "", now)
}

func (s *Service) storedDriftCheck(ctx context.Context, tenantID string, now time.Time) Check {
	const id = "drift.stored_config"
	if s.db == nil || tenantID == "" {
		return newCheck(id, StatusSkipped, SeverityInfo, "无法检查存储配置", "", "", now)
	}
	problems := make([]string, 0)
	var tenant models.Tenant
	if err := tenantdb.FromContext(tenantdb.WithTenant(ctx, tenantID), s.db).Where("id = ?", tenantID).Take(&tenant).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return newCheck(id, StatusError, SeverityHigh, "无法查询租户存储配置", err.Error(), "检查数据库连接与 tenants 表可读性", now)
		}
	} else {
		problems = append(problems, validateStored("tenant.retrieval", configschema.DomainRetrieval, tenant.RetrievalConfig)...)
		problems = append(problems, validateStored("tenant.chunking", configschema.DomainChunking, tenant.ChunkingConfig)...)
	}
	var knowledgeBases []models.KnowledgeBase
	if err := tenantdb.MustScoped(s.db.WithContext(ctx), tenantID).Model(&models.KnowledgeBase{}).
		Select("id, retrieval_config, chunking_config").Find(&knowledgeBases).Error; err != nil {
		return newCheck(id, StatusError, SeverityHigh, "无法查询知识库存储配置", err.Error(), "检查数据库连接与 knowledge_bases 表可读性", now)
	}
	for _, knowledgeBase := range knowledgeBases {
		problems = append(problems, validateStored("knowledge_base."+knowledgeBase.ID, configschema.DomainRetrieval, knowledgeBase.RetrievalConfig)...)
		problems = append(problems, validateStored("knowledge_base."+knowledgeBase.ID+".chunking", configschema.DomainChunking, knowledgeBase.ChunkingConfig)...)
	}
	if len(problems) > 0 {
		return newCheck(id, StatusError, SeverityHigh, "存储配置与 schema 漂移", strings.Join(problems, "; "),
			"通过设置页重新保存，或按 schema 修正数据库中的未知键/越界值", now)
	}
	return newCheck(id, StatusOK, SeverityInfo, "存储配置与 schema 一致", "", "", now)
}

func validateStored(label, domain, raw string) []string {
	if strings.TrimSpace(raw) == "" || strings.TrimSpace(raw) == "{}" {
		return nil
	}
	var values map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return []string{label + ": " + err.Error()}
	}
	if err := configschema.Validate(domain, values); err != nil {
		return []string{label + ": " + err.Error()}
	}
	return nil
}

func newCheck(id, status, severity, summary, detail, remediation string, now time.Time) Check {
	return Check{ID: id, Status: status, Severity: severity, Summary: summary, Detail: detail, Remediation: remediation, CheckedAt: now}
}

func (s *Service) cryptoProfileCheck(now time.Time) Check {
	const id = "compliance.crypto_profile"
	profile := strings.ToLower(strings.TrimSpace(s.options.CryptoProfile))
	if profile == "" {
		profile = "standard"
	}
	cred := strings.TrimSpace(s.options.CredentialCipher)
	if cred == "" {
		if profile == "sm" {
			cred = "sm4-gcm"
		} else {
			cred = "aes-256-gcm"
		}
	}
	obj := strings.TrimSpace(s.options.ObjectCipher)
	if obj == "" {
		obj = "none"
	}
	detail := fmt.Sprintf("profile=%s, credential=%s, object=%s", profile, cred, obj)
	if profile == "sm" {
		if s.options.SM2SigningEnabled {
			detail += fmt.Sprintf(", sm2=%s (%s)", s.options.SM2KeyID, s.options.SM2PublicKeyFingerprint)
		} else {
			detail += ", sm2=disabled"
		}
		return newCheck(id, StatusOK, SeverityInfo, "国密算法套件（SM2/SM3/SM4）已启用", detail, "", now)
	}
	return newCheck(id, StatusOK, SeverityInfo, "标准密码套件运行正常", detail, "", now)
}

func (s *Service) kmsCheck(ctx context.Context, now time.Time) Check {
	const id = "compliance.kms"
	provider := strings.ToLower(strings.TrimSpace(s.options.KMSProvider))
	if provider == "" {
		provider = "local"
	}
	if s.options.CheckKMSReady != nil {
		if err := s.options.CheckKMSReady(ctx); err != nil {
			return newCheck(id, StatusError, SeverityHigh, "KMS 密钥服务不可达", err.Error(), "检查 KMS_VAULT_ADDR/KMS_HTTP_ENDPOINT 与凭据配置", now)
		}
	}
	if provider == "local" {
		if s.options.AppEnv == "production" {
			return newCheck(id, StatusWarning, SeverityHigh, "生产环境仍使用本地密钥环", "KMS_PROVIDER=local", "金融/合规生产环境建议切换为 KMS_PROVIDER=vault、http 或 sm2 信封加密", now)
		}
		return newCheck(id, StatusOK, SeverityInfo, "本地密钥环可用", "provider=local", "", now)
	}
	if provider == "sm2" {
		keyID := s.options.SM2KeyID
		if keyID == "" {
			keyID = s.options.KMSKeyID
		}
		return newCheck(id, StatusOK, SeverityInfo, "SM2 非对称密钥封装正常", fmt.Sprintf("provider=sm2, key=%s", keyID), "", now)
	}
	return newCheck(id, StatusOK, SeverityInfo, "外部 KMS 密钥封装正常", fmt.Sprintf("provider=%s, key=%s", provider, s.options.KMSKeyID), "", now)
}

func (s *Service) storageEncryptionCheck(now time.Time) Check {
	const id = "compliance.storage_encryption"
	mode := strings.ToLower(strings.TrimSpace(s.options.S3SSEMode))
	if mode == "" {
		mode = "none"
	}
	if mode == "none" {
		if s.options.AppEnv == "production" {
			return newCheck(id, StatusWarning, SeverityHigh, "对象存储未开启应用侧服务端加密", "S3_SSE_MODE=none", "建议启用 S3_SSE_MODE=s3、kms 或 sm4（或确认底层对象存储桶强制默认加密）", now)
		}
		return newCheck(id, StatusOK, SeverityInfo, "对象存储加密未开启（非生产）", "S3_SSE_MODE=none", "", now)
	}
	if mode == "sm4" {
		return newCheck(id, StatusOK, SeverityInfo, "对象存储国密 SM4-GCM 流式加密已启用", "S3_SSE_MODE=sm4 (sm4-gcm-v1)", "", now)
	}
	return newCheck(id, StatusOK, SeverityInfo, "对象存储服务端加密已启用", "S3_SSE_MODE="+mode, "", now)
}

func (s *Service) modelEgressCheck(now time.Time) Check {
	const id = "compliance.model_egress"
	mode := strings.ToLower(strings.TrimSpace(s.options.ModelEgressMode))
	if mode == "" {
		mode = "off"
	}
	if mode == "off" {
		if s.options.AppEnv == "production" {
			return newCheck(id, StatusWarning, SeverityHigh, "模型出站白名单未开启", "MODEL_EGRESS_MODE=off", "生产环境建议开启 MODEL_EGRESS_MODE=enforce 并配置 MODEL_EGRESS_ALLOWLIST", now)
		}
		return newCheck(id, StatusOK, SeverityInfo, "模型出站白名单未开启（非生产）", "MODEL_EGRESS_MODE=off", "", now)
	}
	if mode == "audit" {
		return newCheck(id, StatusWarning, SeverityWarning, "模型出站处于审计模式", "MODEL_EGRESS_MODE=audit（仅记录不阻断）", "梳理白名单后切换为 MODEL_EGRESS_MODE=enforce", now)
	}
	return newCheck(id, StatusOK, SeverityInfo, "模型出站白名单已强制生效", "MODEL_EGRESS_MODE=enforce", "", now)
}

func (s *Service) auditChainCheck(ctx context.Context, tenantID string, now time.Time) Check {
	const id = "compliance.audit_chain"
	if s.options.CheckAuditChain != nil && tenantID != "" {
		lastSeq, valid, err := s.options.CheckAuditChain(ctx, tenantID)
		if err != nil {
			return newCheck(id, StatusUnknown, SeverityWarning, "无法读取审计链状态", err.Error(), "检查数据库迁移 0057 是否已执行", now)
		}
		if valid != nil && !*valid {
			return newCheck(id, StatusError, SeverityHigh, "审计哈希链校验失败", fmt.Sprintf("last_seq=%d", lastSeq), "立即排查 audit_logs 是否被非法篡改并运行 POST /api/v1/audit/verify", now)
		}
	}
	isSM := strings.EqualFold(strings.TrimSpace(s.options.CryptoProfile), "sm")
	if s.options.AppEnv == "production" && !s.options.AuditHMACSet && !s.options.SM2SigningEnabled {
		if isSM {
			return newCheck(id, StatusWarning, SeverityWarning, "审计链使用 SM3（未配置 HMAC 或 SM2 签章密钥）", "AUDIT_HMAC_KEY 与 CRYPTO_SM2_PRIVATE_KEY 均为空", "密评/金融生产建议配置 AUDIT_HMAC_KEY 或 CRYPTO_SM2_PRIVATE_KEY 提升抗篡改与抗抵赖能力", now)
		}
		return newCheck(id, StatusWarning, SeverityWarning, "审计链使用 SHA-256（未配置 HMAC 密钥）", "AUDIT_HMAC_KEY 为空", "金融生产建议配置独立 AUDIT_HMAC_KEY 升级为 hmac-sha256 防特权重算", now)
	}
	alg := "sha256"
	if isSM {
		alg = "sm3"
		if s.options.AuditHMACSet {
			alg = "hmac-sm3"
		}
		if s.options.SM2SigningEnabled {
			alg += "+sm2-sm3"
		}
	} else if s.options.AuditHMACSet {
		alg = "hmac-sha256"
	}
	return newCheck(id, StatusOK, SeverityInfo, "防篡改审计链正常", "alg="+alg, "", now)
}

func (s *Service) localAdminCheck(now time.Time) Check {
	const id = "auth.local_admin"
	if !s.options.IDPEnabled {
		severity := SeverityWarning
		if s.options.AppEnv == "production" {
			severity = SeverityHigh
		}
		return newCheck(id, StatusWarning, severity, "已启用本地应急管理员登录（未配置 IdP）", "LOCAL_ADMIN_LOGIN_ENABLED=true 且 OIDC/LDAP 未开启", "仅在无可用 IdP 场景使用；接入 OIDC/LDAP 后请关闭 LOCAL_ADMIN_LOGIN_ENABLED", now)
	}
	return newCheck(id, StatusWarning, SeverityWarning, "已启用本地应急管理员登录", "LOCAL_ADMIN_LOGIN_ENABLED=true（与 IdP 并存）", "完成应急操作后建议关闭 LOCAL_ADMIN_LOGIN_ENABLED=false", now)
}

func (s *Service) localAdminMFACheck(now time.Time) Check {
	const id = "auth.local_admin_mfa"
	if !s.options.LocalAdminMFARequired {
		severity := SeverityWarning
		if s.options.AppEnv == "production" {
			severity = SeverityHigh
		}
		return newCheck(id, StatusWarning, severity,
			"本地应急管理员未强制要求 MFA",
			"LOCAL_ADMIN_LOGIN_ENABLED=true 且 LOCAL_ADMIN_MFA_REQUIRED=false",
			"建议设置 LOCAL_ADMIN_MFA_REQUIRED=true 为本地应急管理员强制启用 TOTP MFA",
			now)
	}
	return newCheck(id, StatusOK, SeverityInfo,
		"本地应急管理员已强制要求 MFA",
		"LOCAL_ADMIN_MFA_REQUIRED=true",
		"",
		now)
}

func (s *Service) connectorPluginsCheck(now time.Time) Check {
	const id = "connectors.plugins"
	detail := fmt.Sprintf("已加载 %d 个外部连接器插件: %s", len(s.options.ExternalConnectorPlugins), strings.Join(s.options.ExternalConnectorPlugins, ", "))
	return newCheck(id, StatusOK, SeverityInfo, "外部连接器插件已加载", detail, "", now)
}

func (s *Service) searchBackendCheck(now time.Time) Check {
	const id = "search.backend"
	backend := strings.ToLower(strings.TrimSpace(s.options.SearchBackend))
	switch backend {
	case "paradedb":
		return newCheck(id, StatusOK, SeverityInfo, "关键词检索后端已就绪", "backend=paradedb", "", now)
	case "postgres_fts":
		return newCheck(id, StatusOK, SeverityInfo, "关键词检索后端已就绪", "backend=postgres_fts (PostgreSQL/openGauss FTS)", "", now)
	case "opensearch":
		return newCheck(id, StatusOK, SeverityInfo, "关键词检索后端已就绪", "backend=opensearch", "", now)
	default:
		return newCheck(id, StatusWarning, SeverityWarning, "关键词检索后端配置未知", "backend="+backend, "将 SEARCH_BACKEND 设置为 paradedb、postgres_fts 或 opensearch", now)
	}
}

func (s *Service) externalParserCheck(now time.Time) Check {
	const id = "parser.external"
	provider := strings.ToLower(strings.TrimSpace(s.options.ExternalParserProvider))
	switch provider {
	case "none":
		return newCheck(id, StatusOK, SeverityInfo, "文档解析使用内置沙箱 docreader", "provider=none", "", now)
	case "mineru", "docling", "generic_layout":
		return newCheck(id, StatusOK, SeverityInfo, "已启用外部版面解析路由", "provider="+provider, "", now)
	default:
		return newCheck(id, StatusWarning, SeverityWarning, "外部版面解析器配置未知", "provider="+provider, "将 EXTERNAL_PARSER_PROVIDER 设置为 none、mineru、docling 或 generic_layout", now)
	}
}
