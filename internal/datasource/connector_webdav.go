package datasource

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/formats"
)

const (
	defaultWebDAVMaxDepth = 8
	hardWebDAVMaxDepth    = 32
	hardWebDAVMaxDirs     = 1000

	propfindBody = `<?xml version="1.0" encoding="utf-8"?><D:propfind xmlns:D="DAV:"><D:prop><D:resourcetype/><D:getetag/><D:getlastmodified/><D:getcontentlength/></D:prop></D:propfind>`
)

var (
	webdavMinMaxDirs  = 200
	webdavHardMaxDirs = hardWebDAVMaxDirs
)

// WebDAVConfig configures an RFC 4918 WebDAV connector (Nextcloud, OwnCloud,
// enterprise/Xinchuang network drives, or in-house NAS).
type WebDAVConfig struct {
	BaseURL              string   `json:"baseUrl"`
	RootPath             string   `json:"rootPath,omitempty"`
	MaxDepth             int      `json:"maxDepth,omitempty"`
	IncludeExtensions    []string `json:"includeExtensions,omitempty"`
	ExcludePrefixes      []string `json:"excludePrefixes,omitempty"`
	SkipUnsupportedFiles *bool    `json:"skipUnsupportedFiles,omitempty"`
}

func (c *WebDAVConfig) skipUnsupported() bool {
	if c == nil || c.SkipUnsupportedFiles == nil {
		return true
	}
	return *c.SkipUnsupportedFiles
}

// WebDAVConnector traverses WebDAV directories using bounded iterative BFS
// (O(V + E) = O(n), immune to symlink/redirect loops) via pure Go stdlib.
type WebDAVConnector struct{}

func (WebDAVConnector) Type() string { return TypeWebDAV }

func (WebDAVConnector) NormalizeConfig(input ConnectorConfig, maxItemsPerRun int) (ConnectorConfig, error) {
	if input.WebDAV == nil {
		return ConnectorConfig{}, apperror.Invalidf("webdav configuration is required for webdav connector")
	}
	common, err := normalizeCommonConfig(input, maxItemsPerRun)
	if err != nil {
		return ConnectorConfig{}, err
	}
	baseURL, err := ParseManifestURL(input.WebDAV.BaseURL)
	if err != nil {
		return ConnectorConfig{}, apperror.Invalidf("webdav.baseUrl is invalid")
	}
	rootPath := strings.TrimSpace(input.WebDAV.RootPath)
	if rootPath == "" {
		rootPath = "/"
	}
	if !strings.HasPrefix(rootPath, "/") {
		rootPath = "/" + rootPath
	}
	maxDepth := input.WebDAV.MaxDepth
	if maxDepth <= 0 {
		maxDepth = defaultWebDAVMaxDepth
	}
	if maxDepth > hardWebDAVMaxDepth {
		return ConnectorConfig{}, apperror.Invalidf("webdav.maxDepth must be between 1 and %d", hardWebDAVMaxDepth)
	}
	skipUnsupported := true
	if input.WebDAV.SkipUnsupportedFiles != nil {
		skipUnsupported = *input.WebDAV.SkipUnsupportedFiles
	}
	return ConnectorConfig{
		RequestsPerSecond: common.requestsPerSecond,
		MaxItemsPerRun:    common.maxItemsPerRun,
		ACLMode:           common.aclMode,
		ACLMapping:        common.aclMapping,
		TargetFolderID:    common.targetFolderID,
		TargetTagNames:    common.targetTagNames,
		WebDAV: &WebDAVConfig{
			BaseURL:              strings.TrimRight(baseURL.String(), "/"),
			RootPath:             rootPath,
			MaxDepth:             maxDepth,
			IncludeExtensions:    normalizeExtensions(input.WebDAV.IncludeExtensions),
			ExcludePrefixes:      normalizePrefixes(input.WebDAV.ExcludePrefixes),
			SkipUnsupportedFiles: &skipUnsupported,
		},
	}, nil
}

func (WebDAVConnector) ValidateCredential(credential *Credentials) error {
	return validateHTTPConnectorCredential(TypeWebDAV, credential)
}

type davMultistatus struct {
	Responses []davResponse `xml:"response"`
}

type davResponse struct {
	Href      string        `xml:"href"`
	Propstats []davPropstat `xml:"propstat"`
}

type davPropstat struct {
	Status string  `xml:"status"`
	Prop   davProp `xml:"prop"`
}

type davProp struct {
	ResourceType davResourceType `xml:"resourcetype"`
	ETag         string          `xml:"getetag"`
	LastModified string          `xml:"getlastmodified"`
	ContentLen   string          `xml:"getcontentlength"`
}

type davResourceType struct {
	Collection *struct{} `xml:"collection"`
}

func (c WebDAVConnector) FetchManifest(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, credential *Credentials) (Manifest, string, error) {
	items, truncated, err := c.walk(ctx, fetcher, connectorID, config, credential, config.WebDAV.MaxDepth, config.MaxItemsPerRun)
	if err != nil {
		return Manifest{}, "", err
	}
	manifest := Manifest{Items: items, Truncated: truncated}
	return manifest, manifestHash(manifest), nil
}

func (c WebDAVConnector) walk(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, credential *Credentials, maxDepth, maxItems int) ([]ManifestItem, bool, error) {
	dav := config.WebDAV
	if dav == nil {
		return nil, false, apperror.Invalidf("webdav configuration is required")
	}
	baseURL, err := ParseManifestURL(dav.BaseURL)
	if err != nil {
		return nil, false, err
	}
	startURL, err := resolveWebDAVURL(baseURL, dav.RootPath)
	if err != nil {
		return nil, false, err
	}
	if maxDepth < 0 {
		maxDepth = defaultWebDAVMaxDepth
	}
	if maxItems <= 0 {
		maxItems = defaultMaxItemsPerRun
	}
	extFilter := extensionSet(dav.IncludeExtensions)
	skipUnsupported := dav.skipUnsupported()
	reg := formats.Default()

	type dirNode struct {
		url   *url.URL
		depth int
	}
	rootClean := canonicalWebDAVPath(startURL.Path)
	rootPrefix := strings.TrimSuffix(rootClean, "/")
	maxDirs := maxItems * 2
	if maxDirs < webdavMinMaxDirs {
		maxDirs = webdavMinMaxDirs
	}
	if maxDirs > webdavHardMaxDirs {
		maxDirs = webdavHardMaxDirs
	}
	queue := []dirNode{{url: startURL, depth: 0}}
	visitedDirs := map[string]struct{}{rootClean: {}}
	seenFiles := make(map[string]struct{}, 64)
	items := make([]ManifestItem, 0, min(maxItems, 64))
	truncated := false

	headers := map[string]string{
		"Depth":        "1",
		"Content-Type": "application/xml; charset=utf-8",
		"Accept":       "application/xml, text/xml",
	}

	for head := 0; head < len(queue); head++ {
		node := queue[head]
		body, _, _, err := fetcher.DoRequest(ctx, connectorID, "PROPFIND", node.url.String(), baseURL, credential, headers, []byte(propfindBody), config.RequestsPerSecond, fetcher.MaxManifestBytes(), http.StatusMultiStatus, http.StatusOK)
		if err != nil {
			return nil, false, fmt.Errorf("webdav PROPFIND %s: %w", node.url.Path, err)
		}
		var ms davMultistatus
		if err := xml.Unmarshal(body, &ms); err != nil {
			return nil, false, fmt.Errorf("decode webdav PROPFIND %s: %w", node.url.Path, err)
		}
		currentPath := canonicalWebDAVPath(node.url.Path)
		for _, resp := range ms.Responses {
			entryURL, resolveErr := resolveWebDAVHref(node.url, resp.Href)
			if resolveErr != nil || !sameOrigin(baseURL, entryURL) {
				continue
			}
			entryPath := canonicalWebDAVPath(entryURL.Path)
			if entryPath == currentPath {
				continue // skip self entry
			}
			// Enforce strict rootPath containment to prevent sibling-prefix
			// (/dav vs /dav2) or parent-traversal escapes.
			if rootClean != "/" && entryPath != rootClean && !strings.HasPrefix(entryPath, rootPrefix+"/") {
				continue
			}
			prop, ok := activeDAVProp(resp.Propstats)
			if !ok {
				continue
			}
			isDir := prop.ResourceType.Collection != nil || strings.HasSuffix(resp.Href, "/")
			relPath := strings.TrimPrefix(entryPath, rootPrefix)
			relPath = strings.TrimPrefix(relPath, "/")
			if matchesAnyPrefix(relPath, dav.ExcludePrefixes) || (isDir && matchesAnyPrefix(relPath+"/", dav.ExcludePrefixes)) {
				continue
			}
			if isDir {
				if _, seen := visitedDirs[entryPath]; !seen {
					if node.depth < maxDepth && len(visitedDirs) < maxDirs {
						visitedDirs[entryPath] = struct{}{}
						queue = append(queue, dirNode{url: entryURL, depth: node.depth + 1})
					} else {
						truncated = true
					}
				}
				continue
			}
			if _, dup := seenFiles[entryPath]; dup {
				continue
			}
			base := path.Base(entryPath)
			if len(extFilter) > 0 {
				if _, ok := extFilter[strings.ToLower(path.Ext(base))]; !ok {
					continue
				}
			}
			if skipUnsupported && !reg.ExtensionSupported(base) {
				continue
			}
			seenFiles[entryPath] = struct{}{}
			etag := strings.Trim(strings.TrimSpace(prop.ETag), `"`)
			lastMod := strings.TrimSpace(prop.LastModified)
			version := strings.TrimSpace(etag + "|" + lastMod)
			if version == "|" {
				version = ""
			}
			if len(version) > 255 {
				version = version[:255]
			}
			items = append(items, ManifestItem{
				ExternalID: entryPath,
				URL:        entryURL.String(),
				Path:       relPath,
				Version:    version,
			})
			if len(items) > maxItems {
				return items, true, nil
			}
		}
	}
	return items, truncated, nil
}

func (WebDAVConnector) FetchFile(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, item ManifestItem, credential *Credentials) (RemoteFile, error) {
	if config.WebDAV == nil {
		return RemoteFile{}, apperror.Invalidf("webdav configuration is required")
	}
	baseURL, err := ParseManifestURL(config.WebDAV.BaseURL)
	if err != nil {
		return RemoteFile{}, err
	}
	fileURL, err := resolveItemURL(baseURL, item.URL)
	if err != nil {
		return RemoteFile{}, fmt.Errorf("webdav item %q: %w", item.ExternalID, err)
	}
	body, contentType, _, err := fetcher.DoRequest(ctx, connectorID, http.MethodGet, fileURL, baseURL, credential, map[string]string{"Accept": "*/*"}, nil, config.RequestsPerSecond, fetcher.MaxFileBytes(), http.StatusOK)
	if err != nil {
		return RemoteFile{}, fmt.Errorf("fetch webdav item %q: %w", item.ExternalID, err)
	}
	digest := sha256.Sum256(body)
	return RemoteFile{
		Content:     body,
		ContentHash: hex.EncodeToString(digest[:]),
		ContentType: contentType,
	}, nil
}

func (c WebDAVConnector) TestConnection(ctx context.Context, fetcher *Fetcher, connectorID string, config ConnectorConfig, credential *Credentials) (TestResult, error) {
	started := time.Now()
	items, _, err := c.walk(ctx, fetcher, connectorID, config, credential, 0, 20)
	checkedAt := time.Now().UTC()
	if err != nil {
		return TestResult{OK: false, Message: err.Error(), LatencyMS: time.Since(started).Milliseconds(), CheckedAt: checkedAt}, nil
	}
	return TestResult{
		OK:          true,
		Message:     fmt.Sprintf("webdav reachable (%d root items)", len(items)),
		SampleCount: len(items),
		LatencyMS:   time.Since(started).Milliseconds(),
		CheckedAt:   checkedAt,
	}, nil
}

func activeDAVProp(propstats []davPropstat) (davProp, bool) {
	if len(propstats) == 0 {
		return davProp{}, false
	}
	for _, ps := range propstats {
		if ps.Status == "" || strings.Contains(ps.Status, "200") {
			return ps.Prop, true
		}
	}
	return propstats[0].Prop, true
}

func resolveWebDAVURL(baseURL *url.URL, rootPath string) (*url.URL, error) {
	cleanRoot := strings.TrimPrefix(strings.TrimSpace(rootPath), "/")
	joined := strings.TrimRight(baseURL.Path, "/")
	if cleanRoot != "" {
		joined = joined + "/" + cleanRoot
	}
	if joined == "" {
		joined = "/"
	}
	u := *baseURL
	u.Path = joined
	u.RawQuery = ""
	u.Fragment = ""
	return &u, nil
}

func resolveWebDAVHref(parent *url.URL, rawHref string) (*url.URL, error) {
	rawHref = strings.TrimSpace(rawHref)
	if rawHref == "" {
		return nil, fmt.Errorf("empty webdav href")
	}
	ref, err := url.Parse(rawHref)
	if err != nil {
		return nil, err
	}
	return parent.ResolveReference(ref), nil
}

func canonicalWebDAVPath(p string) string {
	decoded, err := url.PathUnescape(p)
	if err == nil {
		p = decoded
	}
	cleaned := path.Clean("/" + strings.TrimPrefix(p, "/"))
	return cleaned
}

func init() {
	_ = RegisterConnectorDescriptor(func() Connector { return WebDAVConnector{} }, ConnectorDescriptor{
		Type:                     TypeWebDAV,
		DisplayName:              "WebDAV",
		Description:              "Sync files from RFC 4918 WebDAV drives (Nextcloud, OwnCloud, NAS) with optional path-prefix ACL mapping.",
		Builtin:                  true,
		SupportedCredentialTypes: []string{CredNone, CredBearer, CredBasic, CredHeader},
		SupportsSourceACL:        true,
	})
}
