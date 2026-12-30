package datasource

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/formats"
)

const (
	DMSPresetGenericREST = "generic_rest"
	DMSPresetWeaverOA    = "weaver_oa"
	DMSPresetLandrayOA   = "landray_oa"
	DMSPresetDocumentum  = "documentum_rest"

	DMSPaginationCursor = "cursor"
	DMSPaginationPage   = "page"
	DMSPaginationOffset = "offset"

	defaultDMSPageSize = 100
	maxDMSPageSize     = 200
	defaultDMSMaxPages = 50
	hardDMSMaxPages    = 200
)

// DMSFieldMap defines dot-delimited JSON paths for extracting document items
// and pagination metadata from enterprise DMS / OA / ECM REST responses.
type DMSFieldMap struct {
	ItemsPath           string `json:"itemsPath,omitempty"`
	IDField             string `json:"idField,omitempty"`
	NameField           string `json:"nameField,omitempty"`
	PathField           string `json:"pathField,omitempty"`
	VersionField        string `json:"versionField,omitempty"`
	ChecksumField       string `json:"checksumField,omitempty"`
	DownloadURLField    string `json:"downloadUrlField,omitempty"`
	DeletedField        string `json:"deletedField,omitempty"`
	NextCursorField     string `json:"nextCursorField,omitempty"`
	HasMoreField        string `json:"hasMoreField,omitempty"`
	ACLGroupsField      string `json:"aclGroupsField,omitempty"`
	ACLDepartmentsField string `json:"aclDepartmentsField,omitempty"`
	ACLUsersField       string `json:"aclUsersField,omitempty"`
	ACLPrincipalsField  string `json:"aclPrincipalsField,omitempty"`
}

// EnterpriseDMSConfig configures a paginated REST connector for financial/
// enterprise document systems (Weaver Ecology OA, Landray EKP OA, Documentum
// REST, or in-house DMS APIs).
type EnterpriseDMSConfig struct {
	Preset               string            `json:"preset,omitempty"`
	BaseURL              string            `json:"baseUrl"`
	ListPath             string            `json:"listPath"`
	DownloadURLTemplate  string            `json:"downloadUrlTemplate,omitempty"`
	PaginationMode       string            `json:"paginationMode,omitempty"` // cursor | page | offset
	PageSize             int               `json:"pageSize,omitempty"`
	MaxPages             int               `json:"maxPages,omitempty"`
	PageParam            string            `json:"pageParam,omitempty"`
	PageSizeParam        string            `json:"pageSizeParam,omitempty"`
	CursorParam          string            `json:"cursorParam,omitempty"`
	OffsetParam          string            `json:"offsetParam,omitempty"`
	ExtraHeaders         map[string]string `json:"extraHeaders,omitempty"`
	FieldMap             DMSFieldMap       `json:"fieldMap,omitempty"`
	SkipUnsupportedFiles *bool             `json:"skipUnsupportedFiles,omitempty"`
}

func (c *EnterpriseDMSConfig) skipUnsupported() bool {
	if c == nil || c.SkipUnsupportedFiles == nil {
		return true
	}
	return *c.SkipUnsupportedFiles
}

func presetFieldMap(preset string) (DMSFieldMap, string, string, string, string, string) {
	switch preset {
	case DMSPresetWeaverOA:
		// Weaver Ecology OA typical paginated document API shape.
		return DMSFieldMap{
			ItemsPath:           "data.records",
			IDField:             "docId",
			NameField:           "fileName",
			PathField:           "filePath",
			VersionField:        "modifyTime",
			ChecksumField:       "sha256",
			DownloadURLField:    "downloadUrl",
			DeletedField:        "deleted",
			NextCursorField:     "data.nextCursor",
			HasMoreField:        "data.hasMore",
			ACLGroupsField:      "acl.groups",
			ACLDepartmentsField: "acl.departments",
			ACLUsersField:       "acl.users",
			ACLPrincipalsField:  "acl.principals",
		}, DMSPaginationCursor, "pageNo", "pageSize", "cursor", "offset"
	case DMSPresetLandrayOA:
		// Landray EKP document API typical shape.
		return DMSFieldMap{
			ItemsPath:           "data.list",
			IDField:             "fdId",
			NameField:           "fdFileName",
			PathField:           "fdPath",
			VersionField:        "docAlterTime",
			ChecksumField:       "fdSha256",
			DownloadURLField:    "downloadUrl",
			DeletedField:        "isDeleted",
			NextCursorField:     "data.nextCursor",
			HasMoreField:        "data.hasNext",
			ACLGroupsField:      "acl.groups",
			ACLDepartmentsField: "acl.departments",
			ACLUsersField:       "acl.users",
			ACLPrincipalsField:  "acl.principals",
		}, DMSPaginationPage, "pageno", "rowsize", "cursor", "offset"
	case DMSPresetDocumentum:
		// OpenText Documentum REST entries shape.
		return DMSFieldMap{
			ItemsPath:           "entries",
			IDField:             "id",
			NameField:           "title",
			PathField:           "content.properties.object_name",
			VersionField:        "updated",
			ChecksumField:       "content.properties.r_content_hash",
			DownloadURLField:    "content.src",
			DeletedField:        "deleted",
			NextCursorField:     "nextCursor",
			HasMoreField:        "hasMore",
			ACLGroupsField:      "acl.groups",
			ACLDepartmentsField: "acl.departments",
			ACLUsersField:       "acl.users",
			ACLPrincipalsField:  "acl.principals",
		}, DMSPaginationPage, "page", "items-per-page", "cursor", "offset"
	default:
		return DMSFieldMap{
			ItemsPath:           "items",
			IDField:             "id",
			NameField:           "name",
			PathField:           "path",
			VersionField:        "version",
			ChecksumField:       "sha256",
			DownloadURLField:    "downloadUrl",
			DeletedField:        "deleted",
			NextCursorField:     "nextCursor",
			HasMoreField:        "hasMore",
			ACLGroupsField:      "acl.groups",
			ACLDepartmentsField: "acl.departments",
			ACLUsersField:       "acl.users",
			ACLPrincipalsField:  "acl.principals",
		}, DMSPaginationCursor, "page", "pageSize", "cursor", "offset"
	}
}

func mergeFieldMap(base, override DMSFieldMap) DMSFieldMap {
	pick := func(a, b string) string {
		if s := strings.TrimSpace(b); s != "" {
			return s
		}
		return a
	}
	return DMSFieldMap{
		ItemsPath:           pick(base.ItemsPath, override.ItemsPath),
		IDField:             pick(base.IDField, override.IDField),
		NameField:           pick(base.NameField, override.NameField),
		PathField:           pick(base.PathField, override.PathField),
		VersionField:        pick(base.VersionField, override.VersionField),
		ChecksumField:       pick(base.ChecksumField, override.ChecksumField),
		DownloadURLField:    pick(base.DownloadURLField, override.DownloadURLField),
		DeletedField:        pick(base.DeletedField, override.DeletedField),
		NextCursorField:     pick(base.NextCursorField, override.NextCursorField),
		HasMoreField:        pick(base.HasMoreField, override.HasMoreField),
		ACLGroupsField:      pick(base.ACLGroupsField, override.ACLGroupsField),
		ACLDepartmentsField: pick(base.ACLDepartmentsField, override.ACLDepartmentsField),
		ACLUsersField:       pick(base.ACLUsersField, override.ACLUsersField),
		ACLPrincipalsField:  pick(base.ACLPrincipalsField, override.ACLPrincipalsField),
	}
}

// EnterpriseDMSConnector syncs documents from paginated enterprise DMS / OA /
// ECM REST APIs in strict O(n) single-pass traversal with O(1) cursor-loop and
// item deduplication guards.
type EnterpriseDMSConnector struct{}

func (EnterpriseDMSConnector) Type() string { return TypeEnterpriseDMS }

func (EnterpriseDMSConnector) NormalizeConfig(input ConnectorConfig, maxItemsPerRun int) (ConnectorConfig, error) {
	if input.EnterpriseDMS == nil {
		return ConnectorConfig{}, apperror.Invalidf("enterpriseDms configuration is required for enterprise_dms connector")
	}
	common, err := normalizeCommonConfig(input, maxItemsPerRun)
	if err != nil {
		return ConnectorConfig{}, err
	}
	dms := input.EnterpriseDMS
	preset := strings.ToLower(strings.TrimSpace(dms.Preset))
	if preset == "" {
		preset = DMSPresetGenericREST
	}
	switch preset {
	case DMSPresetGenericREST, DMSPresetWeaverOA, DMSPresetLandrayOA, DMSPresetDocumentum:
	default:
		return ConnectorConfig{}, apperror.Invalidf("unsupported enterpriseDms.preset %q", dms.Preset)
	}
	baseURL, err := ParseManifestURL(dms.BaseURL)
	if err != nil {
		return ConnectorConfig{}, apperror.Invalidf("enterpriseDms.baseUrl is invalid")
	}
	listPath := strings.TrimSpace(dms.ListPath)
	if listPath == "" {
		listPath = "/api/documents"
	}
	if !strings.HasPrefix(listPath, "/") {
		listPath = "/" + listPath
	}

	defMap, defPag, defPageP, defSizeP, defCursorP, defOffsetP := presetFieldMap(preset)
	pagMode := strings.ToLower(strings.TrimSpace(dms.PaginationMode))
	if pagMode == "" {
		pagMode = defPag
	}
	switch pagMode {
	case DMSPaginationCursor, DMSPaginationPage, DMSPaginationOffset:
	default:
		return ConnectorConfig{}, apperror.Invalidf("enterpriseDms.paginationMode must be cursor, page, or offset")
	}
	pageSize := dms.PageSize
	if pageSize <= 0 {
		pageSize = defaultDMSPageSize
	}
	if pageSize > maxDMSPageSize {
		return ConnectorConfig{}, apperror.Invalidf("enterpriseDms.pageSize must be between 1 and %d", maxDMSPageSize)
	}
	maxPages := dms.MaxPages
	if maxPages <= 0 {
		maxPages = defaultDMSMaxPages
	}
	if maxPages > hardDMSMaxPages {
		return ConnectorConfig{}, apperror.Invalidf("enterpriseDms.maxPages must be between 1 and %d", hardDMSMaxPages)
	}
	pickParam := func(v, fallback string) string {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
		return fallback
	}
	cleanHeaders := make(map[string]string, len(dms.ExtraHeaders))
	for k, v := range dms.ExtraHeaders {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if err := validateHeaderName(k); err != nil {
			return ConnectorConfig{}, err
		}
		lower := strings.ToLower(k)
		if lower == "authorization" || lower == "cookie" {
			return ConnectorConfig{}, apperror.Invalidf("sensitive header %q must be stored in credential instead of extraHeaders", k)
		}
		cleanHeaders[k] = strings.TrimSpace(v)
	}
	if len(cleanHeaders) == 0 {
		cleanHeaders = nil
	}
	skipUnsupported := true
	if dms.SkipUnsupportedFiles != nil {
		skipUnsupported = *dms.SkipUnsupportedFiles
	}
	return ConnectorConfig{
		RequestsPerSecond: common.requestsPerSecond,
		MaxItemsPerRun:    common.maxItemsPerRun,
		ACLMode:           common.aclMode,
		ACLMapping:        common.aclMapping,
		TargetFolderID:    common.targetFolderID,
		TargetTagNames:    common.targetTagNames,
		EnterpriseDMS: &EnterpriseDMSConfig{
			Preset:               preset,
			BaseURL:              strings.TrimRight(baseURL.String(), "/"),
			ListPath:             listPath,
			DownloadURLTemplate:  strings.TrimSpace(dms.DownloadURLTemplate),
			PaginationMode:       pagMode,
			PageSize:             pageSize,
			MaxPages:             maxPages,
			PageParam:            pickParam(dms.PageParam, defPageP),
			PageSizeParam:        pickParam(dms.PageSizeParam, defSizeP),
			CursorParam:          pickParam(dms.CursorParam, defCursorP),
			OffsetParam:          pickParam(dms.OffsetParam, defOffsetP),
			ExtraHeaders:         cleanHeaders,
			FieldMap:             mergeFieldMap(defMap, dms.FieldMap),
			SkipUnsupportedFiles: &skipUnsupported,
		},
	}, nil
}

func (EnterpriseDMSConnector) ValidateCredential(credential *Credentials) error {
	return validateHTTPConnectorCredential(TypeEnterpriseDMS, credential)
}

func (c EnterpriseDMSConnector) FetchManifest(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, credential *Credentials) (Manifest, string, error) {
	items, truncated, err := c.fetchPages(ctx, fetcher, connectorID, config, credential, config.EnterpriseDMS.MaxPages, config.MaxItemsPerRun)
	if err != nil {
		return Manifest{}, "", err
	}
	manifest := Manifest{Items: items, Truncated: truncated}
	return manifest, manifestHash(manifest), nil
}

func (c EnterpriseDMSConnector) fetchPages(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, credential *Credentials, maxPages, maxItems int) ([]ManifestItem, bool, error) {
	dms := config.EnterpriseDMS
	if dms == nil {
		return nil, false, apperror.Invalidf("enterpriseDms configuration is required")
	}
	baseURL, err := ParseManifestURL(dms.BaseURL)
	if err != nil {
		return nil, false, err
	}
	if maxPages <= 0 {
		maxPages = defaultDMSMaxPages
	}
	if maxItems <= 0 {
		maxItems = defaultMaxItemsPerRun
	}
	skipUnsupported := dms.skipUnsupported()
	reg := formats.Default()

	headers := make(map[string]string, len(dms.ExtraHeaders)+1)
	headers["Accept"] = "application/json"
	for k, v := range dms.ExtraHeaders {
		headers[k] = v
	}

	items := make([]ManifestItem, 0, min(maxItems, 128))
	seenIDs := make(map[string]struct{}, 128)
	seenCursors := make(map[string]struct{}, 16)
	cursor := ""
	page := 1
	offset := 0
	truncated := false

	for pageCount := 0; pageCount < maxPages; pageCount++ {
		reqURL, err := buildDMSPageURL(baseURL, dms, page, offset, cursor)
		if err != nil {
			return nil, false, err
		}
		body, _, _, err := fetcher.DoRequest(ctx, connectorID, http.MethodGet, reqURL, baseURL, credential, headers, nil, config.RequestsPerSecond, fetcher.MaxManifestBytes(), http.StatusOK)
		if err != nil {
			return nil, false, fmt.Errorf("fetch enterprise_dms page %d: %w", pageCount+1, err)
		}
		var doc any
		if err := json.Unmarshal(body, &doc); err != nil {
			return nil, false, fmt.Errorf("decode enterprise_dms page %d: %w", pageCount+1, err)
		}
		rawItems, ok := lookupJSONSlice(doc, dms.FieldMap.ItemsPath)
		if !ok {
			return nil, false, fmt.Errorf("enterprise_dms response missing items array at %q", dms.FieldMap.ItemsPath)
		}
		for idx, rawItem := range rawItems {
			item, skip, parseErr := parseDMSItem(baseURL, dms, rawItem, idx)
			if parseErr != nil {
				return nil, false, parseErr
			}
			if skip {
				continue
			}
			if _, dup := seenIDs[item.ExternalID]; dup {
				continue
			}
			if !item.Deleted && skipUnsupported {
				fname := ItemFilename(item)
				if fname != "" && !reg.ExtensionSupported(fname) {
					continue
				}
			}
			seenIDs[item.ExternalID] = struct{}{}
			items = append(items, item)
			if len(items) > maxItems {
				return items, true, nil
			}
		}

		// Decide whether another page exists in O(1).
		if len(rawItems) == 0 {
			break
		}
		hasMoreVal, hasMorePresent := lookupJSONBool(doc, dms.FieldMap.HasMoreField)
		if hasMorePresent && !hasMoreVal {
			break
		}
		hasMore := false
		switch dms.PaginationMode {
		case DMSPaginationCursor:
			nextCursor := lookupJSONString(doc, dms.FieldMap.NextCursorField)
			if nextCursor == "" {
				return items, hasMorePresent && hasMoreVal, nil
			}
			if _, loop := seenCursors[nextCursor]; loop {
				return nil, false, fmt.Errorf("enterprise_dms pagination cursor loop detected")
			}
			seenCursors[nextCursor] = struct{}{}
			cursor = nextCursor
			hasMore = true
		case DMSPaginationPage:
			if !hasMorePresent && len(rawItems) < dms.PageSize {
				return items, false, nil
			}
			page++
			hasMore = true
		case DMSPaginationOffset:
			if !hasMorePresent && len(rawItems) < dms.PageSize {
				return items, false, nil
			}
			offset += len(rawItems)
			hasMore = true
		}
		if pageCount+1 == maxPages && hasMore {
			truncated = true
		}
	}
	return items, truncated, nil
}

func (EnterpriseDMSConnector) FetchFile(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, item ManifestItem, credential *Credentials) (RemoteFile, error) {
	if config.EnterpriseDMS == nil {
		return RemoteFile{}, apperror.Invalidf("enterpriseDms configuration is required")
	}
	baseURL, err := ParseManifestURL(config.EnterpriseDMS.BaseURL)
	if err != nil {
		return RemoteFile{}, err
	}
	downloadURL, err := resolveItemURL(baseURL, item.URL)
	if err != nil {
		return RemoteFile{}, fmt.Errorf("enterprise_dms item %q: %w", item.ExternalID, err)
	}
	headers := make(map[string]string, len(config.EnterpriseDMS.ExtraHeaders)+1)
	headers["Accept"] = "*/*"
	if parsedDownload, parseErr := url.Parse(downloadURL); parseErr == nil && sameOrigin(baseURL, parsedDownload) {
		for k, v := range config.EnterpriseDMS.ExtraHeaders {
			headers[k] = v
		}
	}
	body, contentType, _, err := fetcher.DoRequest(ctx, connectorID, http.MethodGet, downloadURL, baseURL, credential, headers, nil, config.RequestsPerSecond, fetcher.MaxFileBytes(), http.StatusOK)
	if err != nil {
		return RemoteFile{}, fmt.Errorf("fetch enterprise_dms item %q: %w", item.ExternalID, err)
	}
	digest := sha256.Sum256(body)
	contentHash := hex.EncodeToString(digest[:])
	if item.SHA256 != "" && contentHash != item.SHA256 {
		return RemoteFile{}, fmt.Errorf("enterprise_dms item %q checksum mismatch", item.ExternalID)
	}
	return RemoteFile{Content: body, ContentHash: contentHash, ContentType: contentType}, nil
}

func (c EnterpriseDMSConnector) TestConnection(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, credential *Credentials) (TestResult, error) {
	started := time.Now()
	items, _, err := c.fetchPages(ctx, fetcher, connectorID, config, credential, 1, 20)
	checkedAt := time.Now().UTC()
	if err != nil {
		return TestResult{OK: false, Message: err.Error(), LatencyMS: time.Since(started).Milliseconds(), CheckedAt: checkedAt}, nil
	}
	return TestResult{
		OK:          true,
		Message:     fmt.Sprintf("enterprise_dms (%s) reachable (%d sample items)", config.EnterpriseDMS.Preset, len(items)),
		SampleCount: len(items),
		LatencyMS:   time.Since(started).Milliseconds(),
		CheckedAt:   checkedAt,
	}, nil
}

func buildDMSPageURL(baseURL *url.URL, dms *EnterpriseDMSConfig, page, offset int, cursor string) (string, error) {
	ref, err := url.Parse(dms.ListPath)
	if err != nil {
		return "", fmt.Errorf("invalid enterpriseDms.listPath: %w", err)
	}
	u := baseURL.ResolveReference(ref)
	q := u.Query()
	if dms.PageSizeParam != "" && dms.PageSize > 0 {
		q.Set(dms.PageSizeParam, strconv.Itoa(dms.PageSize))
	}
	switch dms.PaginationMode {
	case DMSPaginationCursor:
		if cursor != "" && dms.CursorParam != "" {
			q.Set(dms.CursorParam, cursor)
		}
	case DMSPaginationPage:
		if dms.PageParam != "" {
			q.Set(dms.PageParam, strconv.Itoa(page))
		}
	case DMSPaginationOffset:
		if dms.OffsetParam != "" {
			q.Set(dms.OffsetParam, strconv.Itoa(offset))
		}
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func parseDMSItem(baseURL *url.URL, dms *EnterpriseDMSConfig, raw any, index int) (ManifestItem, bool, error) {
	fm := dms.FieldMap
	id := strings.TrimSpace(lookupJSONString(raw, fm.IDField))
	if id == "" {
		return ManifestItem{}, false, fmt.Errorf("enterprise_dms item %d is missing id field %q", index, fm.IDField)
	}
	if len(id) > 512 {
		return ManifestItem{}, false, fmt.Errorf("enterprise_dms item id exceeds 512 characters")
	}
	deleted, _ := lookupJSONBool(raw, fm.DeletedField)
	filePath := strings.TrimSpace(lookupJSONString(raw, fm.PathField))
	name := strings.TrimSpace(lookupJSONString(raw, fm.NameField))
	if filePath == "" {
		filePath = name
	} else if name != "" && path.Ext(filePath) == "" && path.Ext(name) != "" {
		filePath = strings.TrimRight(filePath, "/") + "/" + name
	}
	version := strings.TrimSpace(lookupJSONString(raw, fm.VersionField))
	if len(version) > 255 {
		version = version[:255]
	}
	checksum := strings.ToLower(strings.TrimSpace(lookupJSONString(raw, fm.ChecksumField)))
	if checksum != "" && !isHexDigest(checksum) {
		checksum = ""
	}
	dlURL := strings.TrimSpace(lookupJSONString(raw, fm.DownloadURLField))
	if dlURL == "" && dms.DownloadURLTemplate != "" {
		dlURL = strings.ReplaceAll(dms.DownloadURLTemplate, "{id}", url.PathEscape(id))
	}
	if !deleted {
		if dlURL == "" {
			return ManifestItem{}, true, nil
		}
		resolved, err := resolveItemURL(baseURL, dlURL)
		if err != nil {
			return ManifestItem{}, false, fmt.Errorf("enterprise_dms item %q: %w", id, err)
		}
		dlURL = resolved
	}
	var itemACL *SourceACL
	if rawMap, ok := raw.(map[string]any); ok {
		itemACL = extractSourceACLFromMap(rawMap, fm.ACLGroupsField, fm.ACLDepartmentsField, fm.ACLUsersField, fm.ACLPrincipalsField)
	}
	return ManifestItem{
		ExternalID: id,
		URL:        dlURL,
		Path:       filePath,
		Version:    version,
		SHA256:     checksum,
		Deleted:    deleted,
		ACL:        itemACL,
	}, false, nil
}

// lookupJSONValue walks a dot-delimited JSON path in O(depth).
func lookupJSONValue(root any, fieldPath string) (any, bool) {
	fieldPath = strings.TrimSpace(fieldPath)
	if fieldPath == "" || root == nil {
		return nil, false
	}
	cur := root
	for {
		dot := strings.IndexByte(fieldPath, '.')
		var seg string
		if dot < 0 {
			seg = fieldPath
		} else {
			seg = fieldPath[:dot]
			fieldPath = fieldPath[dot+1:]
		}
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := obj[seg]
		if !exists {
			return nil, false
		}
		cur = next
		if dot < 0 {
			return cur, true
		}
	}
}

func lookupJSONSlice(root any, fieldPath string) ([]any, bool) {
	if strings.TrimSpace(fieldPath) == "" {
		if arr, ok := root.([]any); ok {
			return arr, true
		}
		return nil, false
	}
	val, ok := lookupJSONValue(root, fieldPath)
	if !ok {
		return nil, false
	}
	arr, ok := val.([]any)
	return arr, ok
}

func lookupJSONString(root any, fieldPath string) string {
	val, ok := lookupJSONValue(root, fieldPath)
	if !ok || val == nil {
		return ""
	}
	switch v := val.(type) {
	case string:
		return v
	case float64:
		if v == float64(int64(v)) {
			return strconv.FormatInt(int64(v), 10)
		}
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	default:
		return ""
	}
}

func lookupJSONBool(root any, fieldPath string) (bool, bool) {
	val, ok := lookupJSONValue(root, fieldPath)
	if !ok || val == nil {
		return false, false
	}
	switch v := val.(type) {
	case bool:
		return v, true
	case string:
		lower := strings.ToLower(strings.TrimSpace(v))
		if lower == "true" || lower == "1" || lower == "yes" {
			return true, true
		}
		if lower == "false" || lower == "0" || lower == "no" {
			return false, true
		}
	case float64:
		return v != 0, true
	}
	return false, false
}

func init() {
	_ = RegisterConnectorDescriptor(func() Connector { return EnterpriseDMSConnector{} }, ConnectorDescriptor{
		Type:                     TypeEnterpriseDMS,
		DisplayName:              "Enterprise DMS / OA / ECM",
		Description:              "Sync paginated REST feeds from Weaver Ecology OA, Landray EKP, Documentum REST, or custom DMS with native per-item ACL extraction.",
		Builtin:                  true,
		SupportedCredentialTypes: []string{CredNone, CredBearer, CredBasic, CredHeader},
		SupportsSourceACL:        true,
	})
}
