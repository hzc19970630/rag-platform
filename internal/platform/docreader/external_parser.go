package docreader

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/contracts/ports"
	"github.com/hzc19970630/rag-platform/internal/platform/egress"
	"github.com/hzc19970630/rag-platform/internal/platform/resilience"
)

const (
	ProviderNone          = "none"
	ProviderMinerU        = "mineru"
	ProviderDocling       = "docling"
	ProviderGenericLayout = "generic_layout"

	defaultExternalParserTimeout          = 120 * time.Second
	defaultExternalParserMaxResponseBytes = int64(32 << 20)  // 32 MiB
	defaultExternalParserMaxFileBytes     = int64(100 << 20) // 100 MiB
	maxExternalParserRedirects            = 3
)

var defaultExternalParserExtensions = []string{
	".pdf", ".png", ".jpg", ".jpeg", ".webp", ".bmp",
}

// ExternalParserOptions configures an optional out-of-process heavy layout
// parser (MinerU, Docling Serve, or a generic JSON layout service such as
// PaddleOCR-VL) fronted by ParserRouter.
type ExternalParserOptions struct {
	Provider         string
	Endpoint         string
	APIKey           string
	AuthHeader       string
	Extensions       []string
	Timeout          time.Duration
	MaxResponseBytes int64
	MaxFileBytes     int64
	FallbackToLocal  bool
	HTTPClient       *http.Client
	Guard            *resilience.Guard
	EgressGuard      *egress.Guard
}

// DefaultExternalParserOptions returns safe production defaults with local
// docreader fallback enabled.
func DefaultExternalParserOptions() ExternalParserOptions {
	return ExternalParserOptions{
		Provider:         ProviderNone,
		Extensions:       append([]string(nil), defaultExternalParserExtensions...),
		Timeout:          defaultExternalParserTimeout,
		MaxResponseBytes: defaultExternalParserMaxResponseBytes,
		MaxFileBytes:     defaultExternalParserMaxFileBytes,
		FallbackToLocal:  true,
	}
}

// ExternalParserClient sends supported document types over HTTP to an external
// heavy layout parser and converts the layout response into ports.ParseResult.
type ExternalParserClient struct {
	provider         string
	endpoint         string
	endpointURL      *url.URL
	apiKey           string
	authHeader       string
	extensions       map[string]struct{}
	timeout          time.Duration
	maxResponseBytes int64
	maxFileBytes     int64
	fallbackToLocal  bool
	httpClient       *http.Client
	guard            *resilience.Guard
	egressGuard      *egress.Guard
}

// NewExternalParserClient validates opts and builds an ExternalParserClient.
// When Provider is empty or "none", the returned client is disabled
// (Enabled() == false) and routes nothing externally.
func NewExternalParserClient(opts ExternalParserOptions) (*ExternalParserClient, error) {
	provider := strings.ToLower(strings.TrimSpace(opts.Provider))
	if provider == "" {
		provider = ProviderNone
	}
	switch provider {
	case ProviderNone, ProviderMinerU, ProviderDocling, ProviderGenericLayout:
	default:
		return nil, fmt.Errorf("unsupported external layout parser provider %q", opts.Provider)
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultExternalParserTimeout
	}
	maxResp := opts.MaxResponseBytes
	if maxResp <= 0 {
		maxResp = defaultExternalParserMaxResponseBytes
	}
	maxFile := opts.MaxFileBytes
	if maxFile <= 0 {
		maxFile = defaultExternalParserMaxFileBytes
	}

	exts := opts.Extensions
	if len(exts) == 0 {
		exts = defaultExternalParserExtensions
	}
	extSet := make(map[string]struct{}, len(exts))
	for _, raw := range exts {
		norm := normalizeExt(raw)
		if norm != "" {
			extSet[norm] = struct{}{}
		}
	}
	if len(extSet) == 0 {
		for _, raw := range defaultExternalParserExtensions {
			extSet[raw] = struct{}{}
		}
	}

	if provider == ProviderNone {
		return &ExternalParserClient{
			provider:         ProviderNone,
			extensions:       extSet,
			timeout:          timeout,
			maxResponseBytes: maxResp,
			maxFileBytes:     maxFile,
			fallbackToLocal:  opts.FallbackToLocal,
		}, nil
	}

	rawEndpoint := strings.TrimSpace(opts.Endpoint)
	if rawEndpoint == "" {
		return nil, fmt.Errorf("external layout parser %q requires an endpoint URL", provider)
	}
	parsedURL, err := url.Parse(rawEndpoint)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" || parsedURL.User != nil {
		return nil, fmt.Errorf("external layout parser endpoint %q must be a valid http or https URL without credentials", opts.Endpoint)
	}
	if parsedURL.RawQuery != "" || parsedURL.Fragment != "" {
		return nil, fmt.Errorf("external layout parser endpoint must not contain query parameters or fragments")
	}

	authHeader := strings.TrimSpace(opts.AuthHeader)
	if authHeader != "" {
		if err := validateExternalHeaderName(authHeader); err != nil {
			return nil, err
		}
	}

	guard := opts.Guard
	if guard == nil {
		guard = resilience.New(resilience.DefaultConfig())
	}

	eg := opts.EgressGuard
	if eg == nil {
		eg = egress.DefaultGuard()
	}

	httpClient := opts.HTTPClient
	if httpClient == nil {
		if eg != nil {
			httpClient = eg.HTTPClient(timeout)
		} else {
			httpClient = newSafeExternalHTTPClient(timeout)
		}
	}

	return &ExternalParserClient{
		provider:         provider,
		endpoint:         strings.TrimRight(parsedURL.String(), "/"),
		endpointURL:      parsedURL,
		apiKey:           strings.TrimSpace(opts.APIKey),
		authHeader:       authHeader,
		extensions:       extSet,
		timeout:          timeout,
		maxResponseBytes: maxResp,
		maxFileBytes:     maxFile,
		fallbackToLocal:  opts.FallbackToLocal,
		httpClient:       httpClient,
		guard:            guard,
		egressGuard:      eg,
	}, nil
}

var externalMetadataPrefixes = []netip.Prefix{
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("100.100.100.200/32"),
	netip.MustParsePrefix("fd00:ec2::254/128"),
}

var externalNAT64Prefix = netip.MustParsePrefix("64:ff9b::/96")

func isExternalMetadataIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	addr = addr.WithZone("").Unmap()
	for _, prefix := range externalMetadataPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	if externalNAT64Prefix.Contains(addr) {
		raw := addr.As16()
		embedded := netip.AddrFrom4([4]byte{raw[12], raw[13], raw[14], raw[15]})
		for _, prefix := range externalMetadataPrefixes {
			if prefix.Contains(embedded) {
				return true
			}
		}
	}
	return false
}

func newSafeExternalHTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("%w: malformed dial target %q", apperror.ErrEgressDenied, addr)
			}
			addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, fmt.Errorf("resolve external parser host %q: %w", host, err)
			}
			if len(addrs) == 0 {
				return nil, fmt.Errorf("external parser host %q resolved to no addresses", host)
			}
			// Validate every resolved IP before dialing any candidate so a
			// dual-record DNS response mixing a valid IP and metadata IP fails closed.
			for _, candidate := range addrs {
				if isExternalMetadataIP(candidate.IP) {
					return nil, fmt.Errorf("%w: cloud metadata endpoint %s is blocked", apperror.ErrEgressDenied, candidate.IP.String())
				}
			}
			var lastErr error
			for _, candidate := range addrs {
				conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(candidate.IP.String(), port))
				if dialErr == nil {
					return conn, nil
				}
				lastErr = dialErr
			}
			return nil, lastErr
		},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: timeout,
		MaxIdleConns:          16,
		IdleConnTimeout:       60 * time.Second,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxExternalParserRedirects {
				return fmt.Errorf("%w: too many redirects", apperror.ErrEgressDenied)
			}
			origin := via[0].URL
			if !strings.EqualFold(origin.Host, req.URL.Host) {
				return fmt.Errorf("%w: cross-host redirect rejected", apperror.ErrEgressDenied)
			}
			if origin.Scheme == "https" && req.URL.Scheme != "https" {
				return fmt.Errorf("%w: cross-scheme redirect rejected", apperror.ErrEgressDenied)
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("%w: unsupported redirect scheme", apperror.ErrEgressDenied)
			}
			return nil
		},
	}
}

func (c *ExternalParserClient) Enabled() bool {
	return c != nil && c.provider != "" && c.provider != ProviderNone
}

func (c *ExternalParserClient) Provider() string {
	if c == nil {
		return ProviderNone
	}
	return c.provider
}

func (c *ExternalParserClient) FallbackToLocal() bool {
	if c == nil {
		return true
	}
	return c.fallbackToLocal
}

func (c *ExternalParserClient) MaxFileBytes() int64 {
	if c == nil || c.maxFileBytes <= 0 {
		return defaultExternalParserMaxFileBytes
	}
	return c.maxFileBytes
}

func (c *ExternalParserClient) Timeout() time.Duration {
	if c == nil || c.timeout <= 0 {
		return defaultExternalParserTimeout
	}
	return c.timeout
}

// Supports reports whether this external parser handles the given filename
// (or fallback MIME type when the filename has no extension).
func (c *ExternalParserClient) Supports(filename, mimeType string) bool {
	if !c.Enabled() {
		return false
	}
	ext := normalizeExt(filepath.Ext(strings.TrimSpace(filename)))
	if ext == "" {
		ext = extensionForMIME(mimeType)
	}
	if ext == "" {
		return false
	}
	_, ok := c.extensions[ext]
	return ok
}

func (c *ExternalParserClient) Close() error {
	if c == nil || c.httpClient == nil {
		return nil
	}
	c.httpClient.CloseIdleConnections()
	return nil
}

// Parse uploads content to the configured external layout parser and normalizes
// the structured response into ports.ParseResult.
func (c *ExternalParserClient) Parse(ctx context.Context, source ports.SourceObject, content []byte) (ports.ParseResult, error) {
	if !c.Enabled() {
		return ports.ParseResult{}, fmt.Errorf("external layout parser is disabled")
	}
	if int64(len(content)) > c.maxFileBytes {
		return ports.ParseResult{}, fmt.Errorf("external layout parser input exceeds max file limit of %d bytes", c.maxFileBytes)
	}
	filename := strings.TrimSpace(source.Filename)
	if filename == "" {
		filename = "document" + extensionForMIME(source.MimeType)
	}
	targetURL := c.targetURL()

	payload, contentType, buildErr := c.buildMultipartPayload(source, filename, content)
	if buildErr != nil {
		return ports.ParseResult{}, fmt.Errorf("build external parser multipart request: %w", buildErr)
	}

	var body []byte
	err := c.guard.Do(ctx, func(callCtx context.Context) error {
		if c.egressGuard != nil {
			if _, egErr := c.egressGuard.ValidateURL(callCtx, targetURL); egErr != nil {
				return egErr
			}
		}
		req, reqErr := http.NewRequestWithContext(callCtx, http.MethodPost, targetURL, bytes.NewReader(payload))
		if reqErr != nil {
			return fmt.Errorf("build external parser http request: %w", reqErr)
		}
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "rag-platform-docreader/1.0")
		if c.apiKey != "" {
			if c.authHeader != "" {
				req.Header.Set(c.authHeader, c.apiKey)
			} else {
				req.Header.Set("Authorization", "Bearer "+c.apiKey)
			}
		}

		resp, doErr := c.httpClient.Do(req)
		if doErr != nil {
			if callCtx.Err() != nil {
				return callCtx.Err()
			}
			if errors.Is(doErr, apperror.ErrEgressDenied) || errors.Is(doErr, context.Canceled) {
				return doErr
			}
			return resilience.Retryable(fmt.Errorf("external parser %s request failed: %w", c.provider, doErr))
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, c.maxResponseBytes+1))
		closeErr := resp.Body.Close()
		if readErr != nil {
			if callCtx.Err() != nil {
				return callCtx.Err()
			}
			return resilience.Retryable(fmt.Errorf("read external parser %s response: %w", c.provider, readErr))
		}
		if closeErr != nil {
			if callCtx.Err() != nil {
				return callCtx.Err()
			}
			return resilience.Retryable(fmt.Errorf("close external parser %s response: %w", c.provider, closeErr))
		}
		if int64(len(raw)) > c.maxResponseBytes {
			return apperror.Invalidf("external parser %s response exceeds max limit of %d bytes", c.provider, c.maxResponseBytes)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return resilience.ProviderStatusError(resp.StatusCode, truncateText(strings.TrimSpace(string(raw)), 512))
		}
		body = raw
		return nil
	})
	if err != nil {
		return ports.ParseResult{}, err
	}

	var result ports.ParseResult
	switch c.provider {
	case ProviderMinerU:
		result, err = parseMinerUResponse(body, source, content)
	case ProviderDocling:
		result, err = parseDoclingResponse(body, source, content)
	case ProviderGenericLayout:
		result, err = parseGenericLayoutResponse(body, source, content)
	default:
		return ports.ParseResult{}, fmt.Errorf("unsupported external layout parser provider %q", c.provider)
	}
	if err != nil {
		return ports.ParseResult{}, err
	}
	if len(result.Blocks) == 0 {
		return ports.ParseResult{}, fmt.Errorf("external parser %s returned no text blocks", c.provider)
	}
	return result, nil
}

func (c *ExternalParserClient) targetURL() string {
	switch c.provider {
	case ProviderMinerU:
		if strings.HasSuffix(c.endpointURL.Path, "/file_parse") {
			return c.endpoint
		}
		return c.endpoint + "/file_parse"
	case ProviderDocling:
		if strings.HasSuffix(c.endpointURL.Path, "/v1/convert/file") {
			return c.endpoint
		}
		return c.endpoint + "/v1/convert/file"
	case ProviderGenericLayout:
		if c.endpointURL.Path == "" || c.endpointURL.Path == "/" {
			return c.endpoint + "/parse"
		}
		return c.endpoint
	default:
		return c.endpoint
	}
}

func (c *ExternalParserClient) buildMultipartPayload(source ports.SourceObject, filename string, content []byte) ([]byte, string, error) {
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)

	fileField := "files"
	if c.provider == ProviderGenericLayout {
		fileField = "file"
	}
	part, err := writer.CreateFormFile(fileField, filepath.Base(filename))
	if err != nil {
		return nil, "", err
	}
	if _, err := part.Write(content); err != nil {
		return nil, "", err
	}

	switch c.provider {
	case ProviderMinerU:
		_ = writer.WriteField("return_content_list", "true")
		_ = writer.WriteField("return_md", "true")
	case ProviderDocling:
		_ = writer.WriteField("to_formats", "json")
		_ = writer.WriteField("to_formats", "md")
	case ProviderGenericLayout:
		_ = writer.WriteField("filename", filepath.Base(filename))
		if source.MimeType != "" {
			_ = writer.WriteField("mime_type", source.MimeType)
		}
		if source.DocumentVersionID != "" {
			_ = writer.WriteField("document_version_id", source.DocumentVersionID)
		}
	}

	if err := writer.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), writer.FormDataContentType(), nil
}

// ---------- MinerU Adapter ----------

type mineruContentItem struct {
	Type          string          `json:"type"`
	Text          string          `json:"text"`
	TextLevel     int             `json:"text_level"`
	TableBody     string          `json:"table_body"`
	TableCaption  json.RawMessage `json:"table_caption"`
	TableFootnote json.RawMessage `json:"table_footnote"`
	ImgCaption    json.RawMessage `json:"img_caption"`
	ImageCaption  json.RawMessage `json:"image_caption"`
	ImgFootnote   json.RawMessage `json:"img_footnote"`
	PageIdx       *int            `json:"page_idx"`
	PageNumber    int             `json:"page_number"`
	BBox          []float64       `json:"bbox"`
	Score         *float64        `json:"score"`
	Confidence    *float64        `json:"confidence"`
}

type mineruDocPayload struct {
	ContentList json.RawMessage `json:"content_list"`
	MDContent   string          `json:"md_content"`
	Markdown    string          `json:"markdown"`
}

type mineruEnvelope struct {
	Results     map[string]mineruDocPayload `json:"results"`
	ContentList json.RawMessage             `json:"content_list"`
	MDContent   string                      `json:"md_content"`
	Markdown    string                      `json:"markdown"`
}

func parseMinerUResponse(raw []byte, source ports.SourceObject, content []byte) (ports.ParseResult, error) {
	var env mineruEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return ports.ParseResult{}, fmt.Errorf("decode mineru response: %w", err)
	}

	var doc mineruDocPayload
	if len(env.Results) > 0 {
		keys := make([]string, 0, len(env.Results))
		for k := range env.Results {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		doc = env.Results[keys[0]]
	} else {
		doc = mineruDocPayload{
			ContentList: env.ContentList,
			MDContent:   env.MDContent,
			Markdown:    env.Markdown,
		}
	}

	result := baseExternalParseResult(ProviderMinerU, source, content)
	items, decodeErr := decodeMinerUContentList(doc.ContentList)
	if decodeErr != nil {
		return ports.ParseResult{}, fmt.Errorf("decode mineru content_list: %w", decodeErr)
	}

	var headings headingStack
	offset := 0
	for _, item := range items {
		kindRaw := strings.ToLower(strings.TrimSpace(item.Type))
		if kindRaw == "discarded" || kindRaw == "header" || kindRaw == "footer" || kindRaw == "page_number" {
			continue
		}
		pageNum := item.PageNumber
		if item.PageIdx != nil {
			pageNum = *item.PageIdx + 1
		}
		conf := item.Confidence
		if conf == nil {
			conf = item.Score
		}

		var kind, text string
		var tableMeta *ports.TableMeta
		switch {
		case kindRaw == "title" || (kindRaw == "text" && item.TextLevel > 0):
			kind = "heading"
			text = strings.TrimSpace(item.Text)
			if text != "" {
				level := item.TextLevel
				if level <= 0 {
					level = 1
				}
				headings.push(level, text)
				if result.Title == "" || result.Title == source.Filename {
					result.Title = text
				}
			}
		case kindRaw == "table":
			kind = "table"
			tableText, meta := formatTableContent(item.TableBody, item.Text)
			caption := joinFlexibleStrings(item.TableCaption)
			footnote := joinFlexibleStrings(item.TableFootnote)
			text = joinNonEmpty("\n\n", caption, tableText, footnote)
			tableMeta = meta
		case kindRaw == "equation" || kindRaw == "interline_equation" || kindRaw == "formula":
			kind = "formula"
			text = strings.TrimSpace(item.Text)
		case kindRaw == "image" || kindRaw == "figure":
			kind = "image"
			caption := joinFlexibleStrings(item.ImgCaption)
			if caption == "" {
				caption = joinFlexibleStrings(item.ImageCaption)
			}
			footnote := joinFlexibleStrings(item.ImgFootnote)
			text = joinNonEmpty("\n", caption, strings.TrimSpace(item.Text), footnote)
			if text == "" {
				result.SkippedImages++
				continue
			}
		default:
			kind = "paragraph"
			text = strings.TrimSpace(item.Text)
		}
		if text == "" {
			continue
		}
		start := offset
		end := start + len(text)
		offset = end + 1
		result.Blocks = append(result.Blocks, ports.DocumentBlock{
			BlockID:     fmt.Sprintf("ext-mineru-%d", len(result.Blocks)+1),
			Kind:        kind,
			Text:        text,
			HeadingPath: headings.path(),
			PageNumber:  pageNum,
			SourcePath:  formatLayoutSourcePath(ProviderMinerU, pageNum, item.BBox, conf),
			StartOffset: start,
			EndOffset:   end,
			Table:       tableMeta,
		})
	}

	if len(result.Blocks) == 0 {
		md := strings.TrimSpace(doc.MDContent)
		if md == "" {
			md = strings.TrimSpace(doc.Markdown)
		}
		if md != "" {
			appendMarkdownBlocks(&result, ProviderMinerU, md)
		}
	}
	return result, nil
}

func decodeMinerUContentList(raw json.RawMessage) ([]mineruContentItem, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	// MinerU occasionally returns content_list as a JSON-encoded string.
	if trimmed[0] == '"' {
		var embedded string
		if err := json.Unmarshal(trimmed, &embedded); err != nil {
			return nil, err
		}
		trimmed = bytes.TrimSpace([]byte(embedded))
		if len(trimmed) == 0 {
			return nil, nil
		}
	}
	var items []mineruContentItem
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, err
	}
	return items, nil
}

// ---------- Docling Serve Adapter ----------

type doclingResponse struct {
	Document *doclingDocumentEnvelope `json:"document"`
	Status   string                   `json:"status"`
	Errors   []any                    `json:"errors"`
}

type doclingDocumentEnvelope struct {
	Filename    string          `json:"filename"`
	MDContent   string          `json:"md_content"`
	TextContent string          `json:"text_content"`
	JSONContent json.RawMessage `json:"json_content"`
}

type doclingJSONDoc struct {
	Name     string           `json:"name"`
	Body     *doclingNode     `json:"body"`
	Texts    []doclingText    `json:"texts"`
	Tables   []doclingTable   `json:"tables"`
	Pictures []doclingPicture `json:"pictures"`
	Groups   []doclingGroup   `json:"groups"`
}

type doclingRef struct {
	Ref string `json:"$ref"`
}

type doclingNode struct {
	Children []doclingRef `json:"children"`
}

type doclingGroup struct {
	SelfRef  string       `json:"self_ref"`
	Label    string       `json:"label"`
	Children []doclingRef `json:"children"`
}

type doclingProv struct {
	PageNo int             `json:"page_no"`
	BBox   json.RawMessage `json:"bbox"`
}

type doclingText struct {
	SelfRef string        `json:"self_ref"`
	Label   string        `json:"label"`
	Text    string        `json:"text"`
	Orig    string        `json:"orig"`
	Level   int           `json:"level"`
	Prov    []doclingProv `json:"prov"`
}

type doclingTableCell struct {
	Text              string `json:"text"`
	StartRowOffsetIdx int    `json:"start_row_offset_idx"`
	StartColOffsetIdx int    `json:"start_col_offset_idx"`
	ColumnHeader      bool   `json:"column_header"`
}

type doclingTableData struct {
	NumRows    int                  `json:"num_rows"`
	NumCols    int                  `json:"num_cols"`
	Grid       [][]doclingTableCell `json:"grid"`
	TableCells []doclingTableCell   `json:"table_cells"`
}

type doclingTable struct {
	SelfRef  string            `json:"self_ref"`
	Label    string            `json:"label"`
	Text     string            `json:"text"`
	Markdown string            `json:"markdown"`
	Captions []doclingRef      `json:"captions"`
	Prov     []doclingProv     `json:"prov"`
	Data     *doclingTableData `json:"data"`
}

type doclingPicture struct {
	SelfRef  string        `json:"self_ref"`
	Text     string        `json:"text"`
	Caption  string        `json:"caption"`
	Captions []doclingRef  `json:"captions"`
	Prov     []doclingProv `json:"prov"`
}

func parseDoclingResponse(raw []byte, source ports.SourceObject, content []byte) (ports.ParseResult, error) {
	var env doclingResponse
	if err := json.Unmarshal(raw, &env); err != nil {
		return ports.ParseResult{}, fmt.Errorf("decode docling response: %w", err)
	}
	statusLower := strings.ToLower(strings.TrimSpace(env.Status))
	if statusLower != "" && statusLower != "success" && statusLower != "partial_success" {
		if detail := formatDoclingErrors(env.Errors); detail != "" {
			return ports.ParseResult{}, fmt.Errorf("docling conversion failed (status=%s): %s", env.Status, detail)
		}
		return ports.ParseResult{}, fmt.Errorf("docling conversion failed (status=%s)", env.Status)
	}
	if env.Document == nil {
		if detail := formatDoclingErrors(env.Errors); detail != "" {
			return ports.ParseResult{}, fmt.Errorf("docling response missing document payload: %s", detail)
		}
		return ports.ParseResult{}, fmt.Errorf("docling response missing document payload")
	}
	result := baseExternalParseResult(ProviderDocling, source, content)

	if jdoc, ok := decodeDoclingJSON(env.Document.JSONContent); ok {
		textByRef := make(map[string]doclingText, len(jdoc.Texts))
		for _, t := range jdoc.Texts {
			if t.SelfRef != "" {
				textByRef[t.SelfRef] = t
			}
		}
		tableByRef := make(map[string]doclingTable, len(jdoc.Tables))
		for _, tbl := range jdoc.Tables {
			if tbl.SelfRef != "" {
				tableByRef[tbl.SelfRef] = tbl
			}
		}
		picByRef := make(map[string]doclingPicture, len(jdoc.Pictures))
		for _, p := range jdoc.Pictures {
			if p.SelfRef != "" {
				picByRef[p.SelfRef] = p
			}
		}
		groupByRef := make(map[string]doclingGroup, len(jdoc.Groups))
		for _, g := range jdoc.Groups {
			if g.SelfRef != "" {
				groupByRef[g.SelfRef] = g
			}
		}

		// Collect caption refs consumed by tables/pictures so we don't duplicate them.
		consumedCaptions := map[string]bool{}
		for _, tbl := range jdoc.Tables {
			for _, ref := range tbl.Captions {
				if ref.Ref != "" {
					consumedCaptions[ref.Ref] = true
				}
			}
		}
		for _, pic := range jdoc.Pictures {
			for _, ref := range pic.Captions {
				if ref.Ref != "" {
					consumedCaptions[ref.Ref] = true
				}
			}
		}

		var headings headingStack
		offset := 0
		emittedRefs := map[string]bool{}

		emitText := func(t doclingText) {
			if t.SelfRef != "" {
				if emittedRefs[t.SelfRef] || consumedCaptions[t.SelfRef] {
					return
				}
				emittedRefs[t.SelfRef] = true
			}
			label := strings.ToLower(strings.TrimSpace(t.Label))
			if label == "page_header" || label == "page_footer" {
				return
			}
			text := strings.TrimSpace(t.Text)
			if text == "" {
				text = strings.TrimSpace(t.Orig)
			}
			if text == "" {
				return
			}
			kind := "paragraph"
			switch label {
			case "title", "section_header":
				kind = "heading"
				level := t.Level
				if level <= 0 {
					if label == "title" {
						level = 1
					} else {
						level = 2
					}
				}
				headings.push(level, text)
				if result.Title == "" || result.Title == source.Filename {
					result.Title = text
				}
			case "formula":
				kind = "formula"
			}
			pageNo, bbox := extractDoclingProv(t.Prov)
			start := offset
			end := start + len(text)
			offset = end + 1
			result.Blocks = append(result.Blocks, ports.DocumentBlock{
				BlockID:     fmt.Sprintf("ext-docling-%d", len(result.Blocks)+1),
				Kind:        kind,
				Text:        text,
				HeadingPath: headings.path(),
				PageNumber:  pageNo,
				SourcePath:  formatLayoutSourcePath(ProviderDocling, pageNo, bbox, nil),
				StartOffset: start,
				EndOffset:   end,
			})
		}

		emitTable := func(tbl doclingTable) {
			if tbl.SelfRef != "" {
				if emittedRefs[tbl.SelfRef] {
					return
				}
				emittedRefs[tbl.SelfRef] = true
			}
			var captionParts []string
			for _, ref := range tbl.Captions {
				if ct, ok := textByRef[ref.Ref]; ok {
					capText := strings.TrimSpace(ct.Text)
					if capText == "" {
						capText = strings.TrimSpace(ct.Orig)
					}
					if capText != "" {
						captionParts = append(captionParts, capText)
					}
				}
			}
			tableText, meta := renderDoclingTable(tbl)
			text := joinNonEmpty("\n\n", strings.Join(captionParts, "\n"), tableText)
			if text == "" {
				return
			}
			pageNo, bbox := extractDoclingProv(tbl.Prov)
			start := offset
			end := start + len(text)
			offset = end + 1
			result.Blocks = append(result.Blocks, ports.DocumentBlock{
				BlockID:     fmt.Sprintf("ext-docling-%d", len(result.Blocks)+1),
				Kind:        "table",
				Text:        text,
				HeadingPath: headings.path(),
				PageNumber:  pageNo,
				SourcePath:  formatLayoutSourcePath(ProviderDocling, pageNo, bbox, nil),
				StartOffset: start,
				EndOffset:   end,
				Table:       meta,
			})
		}

		emitPicture := func(pic doclingPicture) {
			if pic.SelfRef != "" {
				if emittedRefs[pic.SelfRef] {
					return
				}
				emittedRefs[pic.SelfRef] = true
			}
			var parts []string
			if strings.TrimSpace(pic.Caption) != "" {
				parts = append(parts, strings.TrimSpace(pic.Caption))
			}
			if strings.TrimSpace(pic.Text) != "" {
				parts = append(parts, strings.TrimSpace(pic.Text))
			}
			for _, ref := range pic.Captions {
				if ct, ok := textByRef[ref.Ref]; ok {
					capText := strings.TrimSpace(ct.Text)
					if capText == "" {
						capText = strings.TrimSpace(ct.Orig)
					}
					if capText != "" {
						parts = append(parts, capText)
					}
				}
			}
			text := strings.TrimSpace(strings.Join(parts, "\n"))
			if text == "" {
				result.SkippedImages++
				return
			}
			pageNo, bbox := extractDoclingProv(pic.Prov)
			start := offset
			end := start + len(text)
			offset = end + 1
			result.Blocks = append(result.Blocks, ports.DocumentBlock{
				BlockID:     fmt.Sprintf("ext-docling-%d", len(result.Blocks)+1),
				Kind:        "image",
				Text:        text,
				HeadingPath: headings.path(),
				PageNumber:  pageNo,
				SourcePath:  formatLayoutSourcePath(ProviderDocling, pageNo, bbox, nil),
				StartOffset: start,
				EndOffset:   end,
			})
		}

		const maxDoclingGroupDepth = 64
		visitedGroups := map[string]bool{}
		var walkRefs func(refs []doclingRef, depth int)
		walkRefs = func(refs []doclingRef, depth int) {
			if depth > maxDoclingGroupDepth {
				return
			}
			for _, ref := range refs {
				r := strings.TrimSpace(ref.Ref)
				if r == "" {
					continue
				}
				if t, ok := textByRef[r]; ok {
					emitText(t)
				} else if tbl, ok := tableByRef[r]; ok {
					emitTable(tbl)
				} else if pic, ok := picByRef[r]; ok {
					emitPicture(pic)
				} else if grp, ok := groupByRef[r]; ok && !visitedGroups[r] {
					visitedGroups[r] = true
					walkRefs(grp.Children, depth+1)
				}
			}
		}

		if jdoc.Body != nil && len(jdoc.Body.Children) > 0 {
			walkRefs(jdoc.Body.Children, 0)
		}
		// Emit any remaining elements not referenced by body.children (including
		// simplified Docling JSON responses without body tree).
		for _, t := range jdoc.Texts {
			emitText(t)
		}
		for _, tbl := range jdoc.Tables {
			emitTable(tbl)
		}
		for _, pic := range jdoc.Pictures {
			emitPicture(pic)
		}
	}

	if len(result.Blocks) == 0 {
		md := strings.TrimSpace(env.Document.MDContent)
		if md == "" {
			md = strings.TrimSpace(env.Document.TextContent)
		}
		if md != "" {
			appendMarkdownBlocks(&result, ProviderDocling, md)
		}
	}
	if len(result.Blocks) == 0 && len(env.Errors) > 0 {
		return ports.ParseResult{}, fmt.Errorf("docling returned no blocks: %s", formatDoclingErrors(env.Errors))
	}
	return result, nil
}

func formatDoclingErrors(errs []any) string {
	if len(errs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(errs))
	for _, item := range errs {
		switch v := item.(type) {
		case string:
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				parts = append(parts, trimmed)
			}
		default:
			if encoded, err := json.Marshal(v); err == nil {
				if trimmed := strings.TrimSpace(string(encoded)); trimmed != "" && trimmed != "null" {
					parts = append(parts, trimmed)
				}
			}
		}
	}
	return truncateText(strings.Join(parts, "; "), 512)
}

func decodeDoclingJSON(raw json.RawMessage) (doclingJSONDoc, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return doclingJSONDoc{}, false
	}
	if trimmed[0] == '"' {
		var embedded string
		if err := json.Unmarshal(trimmed, &embedded); err != nil {
			return doclingJSONDoc{}, false
		}
		trimmed = bytes.TrimSpace([]byte(embedded))
		if len(trimmed) == 0 {
			return doclingJSONDoc{}, false
		}
	}
	var doc doclingJSONDoc
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return doclingJSONDoc{}, false
	}
	if len(doc.Texts) == 0 && len(doc.Tables) == 0 && len(doc.Pictures) == 0 {
		return doclingJSONDoc{}, false
	}
	return doc, true
}

func extractDoclingProv(provs []doclingProv) (int, []float64) {
	if len(provs) == 0 {
		return 0, nil
	}
	p := provs[0]
	return p.PageNo, parseFlexibleBBox(p.BBox)
}

func parseFlexibleBBox(raw json.RawMessage) []float64 {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '[' {
		var coords []float64
		if err := json.Unmarshal(trimmed, &coords); err == nil && len(coords) >= 4 {
			return coords[:4]
		}
		return nil
	}
	if trimmed[0] == '{' {
		var obj struct {
			L float64 `json:"l"`
			T float64 `json:"t"`
			R float64 `json:"r"`
			B float64 `json:"b"`
		}
		if err := json.Unmarshal(trimmed, &obj); err == nil {
			return []float64{obj.L, obj.T, obj.R, obj.B}
		}
	}
	return nil
}

func renderDoclingTable(tbl doclingTable) (string, *ports.TableMeta) {
	if tbl.Data != nil {
		var rows [][]string
		if len(tbl.Data.Grid) > 0 {
			for _, gridRow := range tbl.Data.Grid {
				row := make([]string, len(gridRow))
				for c, cell := range gridRow {
					row[c] = cleanTableCell(cell.Text)
				}
				rows = append(rows, row)
			}
		} else if len(tbl.Data.TableCells) > 0 {
			numRows := tbl.Data.NumRows
			numCols := tbl.Data.NumCols
			for _, cell := range tbl.Data.TableCells {
				if cell.StartRowOffsetIdx+1 > numRows {
					numRows = cell.StartRowOffsetIdx + 1
				}
				if cell.StartColOffsetIdx+1 > numCols {
					numCols = cell.StartColOffsetIdx + 1
				}
			}
			if numRows > 0 && numCols > 0 && numRows <= 5000 && numCols <= 200 {
				rows = make([][]string, numRows)
				for r := range rows {
					rows[r] = make([]string, numCols)
				}
				for _, cell := range tbl.Data.TableCells {
					if cell.StartRowOffsetIdx >= 0 && cell.StartRowOffsetIdx < numRows &&
						cell.StartColOffsetIdx >= 0 && cell.StartColOffsetIdx < numCols {
						rows[cell.StartRowOffsetIdx][cell.StartColOffsetIdx] = cleanTableCell(cell.Text)
					}
				}
			}
		}
		if len(rows) > 0 {
			return renderMarkdownTable(rows)
		}
	}
	if strings.TrimSpace(tbl.Markdown) != "" {
		return formatTableContent(tbl.Markdown, tbl.Text)
	}
	return formatTableContent(tbl.Text, "")
}

// ---------- Generic Layout Adapter (PaddleOCR-VL / Custom Enterprise OCR) ----------

type genericLayoutBlock struct {
	Kind        string    `json:"kind"`
	Text        string    `json:"text"`
	Page        int       `json:"page"`
	HeadingPath string    `json:"headingPath"`
	BBox        []float64 `json:"bbox"`
	Confidence  *float64  `json:"confidence"`
	TableHTML   string    `json:"tableHtml"`
	LaTeX       string    `json:"latex"`
}

type genericLayoutResponse struct {
	Title         string               `json:"title"`
	Language      string               `json:"language"`
	ParserVersion string               `json:"parserVersion"`
	Blocks        []genericLayoutBlock `json:"blocks"`
}

func parseGenericLayoutResponse(raw []byte, source ports.SourceObject, content []byte) (ports.ParseResult, error) {
	var resp genericLayoutResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return ports.ParseResult{}, fmt.Errorf("decode generic_layout response: %w", err)
	}
	result := baseExternalParseResult(ProviderGenericLayout, source, content)
	if strings.TrimSpace(resp.Title) != "" {
		result.Title = strings.TrimSpace(resp.Title)
	}
	if strings.TrimSpace(resp.Language) != "" {
		result.Language = strings.TrimSpace(resp.Language)
	}
	if strings.TrimSpace(resp.ParserVersion) != "" {
		result.ParserVersion = "external:" + strings.TrimSpace(resp.ParserVersion)
	}

	var headings headingStack
	offset := 0
	for _, b := range resp.Blocks {
		kind := normalizeBlockKind(b.Kind)
		var text string
		var tableMeta *ports.TableMeta

		switch kind {
		case "heading":
			text = strings.TrimSpace(b.Text)
			if text != "" {
				headings.push(1, text)
				if result.Title == "" || result.Title == source.Filename {
					result.Title = text
				}
			}
		case "table":
			text, tableMeta = formatTableContent(b.TableHTML, b.Text)
		case "formula":
			if strings.TrimSpace(b.LaTeX) != "" {
				text = strings.TrimSpace(b.LaTeX)
			} else {
				text = strings.TrimSpace(b.Text)
			}
		case "image":
			text = strings.TrimSpace(b.Text)
			if text == "" {
				result.SkippedImages++
				continue
			}
		default:
			kind = "paragraph"
			text = strings.TrimSpace(b.Text)
		}
		if text == "" {
			continue
		}
		headingPath := strings.TrimSpace(b.HeadingPath)
		if headingPath == "" {
			headingPath = headings.path()
		}
		start := offset
		end := start + len(text)
		offset = end + 1
		result.Blocks = append(result.Blocks, ports.DocumentBlock{
			BlockID:     fmt.Sprintf("ext-generic-%d", len(result.Blocks)+1),
			Kind:        kind,
			Text:        text,
			HeadingPath: headingPath,
			PageNumber:  b.Page,
			SourcePath:  formatLayoutSourcePath(ProviderGenericLayout, b.Page, b.BBox, b.Confidence),
			StartOffset: start,
			EndOffset:   end,
			Table:       tableMeta,
		})
	}
	return result, nil
}

// ---------- Shared Layout Normalization Helpers ----------

func baseExternalParseResult(provider string, source ports.SourceObject, content []byte) ports.ParseResult {
	hash := strings.TrimSpace(source.ContentHash)
	if hash == "" && len(content) > 0 {
		sum := sha256.Sum256(content)
		hash = hex.EncodeToString(sum[:])
	}
	return ports.ParseResult{
		SchemaVersion:     "NormalizedDocumentV1",
		DocumentVersionID: source.DocumentVersionID,
		ContentHash:       hash,
		MimeType:          source.MimeType,
		Title:             strings.TrimSpace(source.Filename),
		ParserVersion:     "external:" + provider,
	}
}

type headingStack struct {
	levels []string
}

func (h *headingStack) push(level int, title string) {
	if level < 1 {
		level = 1
	}
	if level > 6 {
		level = 6
	}
	if len(h.levels) >= level {
		h.levels = h.levels[:level-1]
	}
	h.levels = append(h.levels, strings.TrimSpace(title))
}

func (h *headingStack) path() string {
	return strings.Join(h.levels, " / ")
}

func formatLayoutSourcePath(provider string, page int, bbox []float64, confidence *float64) string {
	var b strings.Builder
	b.WriteString("layout:")
	b.WriteString(provider)
	if page > 0 {
		b.WriteString(":page:")
		b.WriteString(strconv.Itoa(page))
	}
	var meta []string
	if len(bbox) >= 4 {
		meta = append(meta, fmt.Sprintf("bbox=%.2f,%.2f,%.2f,%.2f", bbox[0], bbox[1], bbox[2], bbox[3]))
	}
	if confidence != nil {
		meta = append(meta, fmt.Sprintf("conf=%.4f", *confidence))
	}
	if len(meta) > 0 {
		b.WriteByte('#')
		b.WriteString(strings.Join(meta, ";"))
	}
	return b.String()
}

func normalizeBlockKind(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "heading", "title", "section_header":
		return "heading"
	case "table":
		return "table"
	case "formula", "equation", "interline_equation":
		return "formula"
	case "image", "figure", "picture":
		return "image"
	default:
		return "paragraph"
	}
}

func joinFlexibleStrings(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return strings.TrimSpace(s)
		}
		return ""
	}
	if trimmed[0] == '[' {
		var arr []string
		if err := json.Unmarshal(trimmed, &arr); err == nil {
			parts := make([]string, 0, len(arr))
			for _, item := range arr {
				if t := strings.TrimSpace(item); t != "" {
					parts = append(parts, t)
				}
			}
			return strings.Join(parts, "\n")
		}
	}
	return ""
}

func joinNonEmpty(sep string, values ...string) string {
	parts := make([]string, 0, len(values))
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	return strings.Join(parts, sep)
}

func formatTableContent(primary, fallback string) (string, *ports.TableMeta) {
	candidate := strings.TrimSpace(primary)
	if candidate == "" {
		candidate = strings.TrimSpace(fallback)
	}
	if candidate == "" {
		return "", nil
	}
	lower := strings.ToLower(candidate)
	if strings.Contains(lower, "<tr") && (strings.Contains(lower, "<td") || strings.Contains(lower, "<th")) {
		if rows := parseHTMLTable(candidate); len(rows) > 0 {
			return renderMarkdownTable(rows)
		}
	}
	// If already a Markdown pipe table, extract simple TableMeta.
	if strings.Contains(candidate, "|") {
		if rows := parseMarkdownTableRows(candidate); len(rows) > 0 {
			return candidate, tableMetaFromRows(rows)
		}
	}
	return candidate, nil
}

// asciiLower lowercases ASCII A-Z in-place while preserving exact byte offsets
// for multi-byte UTF-8 sequences (unlike strings.ToLower, which can change byte
// length on runes such as U+0130 'İ' or U+212A 'K' and corrupt slices).
func asciiLower(s string) string {
	b := make([]byte, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b[i] = c
	}
	return string(b)
}

func isHTMLTagBoundary(b byte) bool {
	return b == '>' || b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '/'
}

// indexHTMLOpenTag finds the first occurrence of `<tag` in lower[pos:] where
// the character immediately after tag is a valid HTML tag boundary so `<tr`
// never matches `<track` and `<th` never matches `<thead`.
func indexHTMLOpenTag(lower string, pos int, tag string) int {
	needle := "<" + tag
	for search := pos; search < len(lower); {
		rel := strings.Index(lower[search:], needle)
		if rel < 0 {
			return -1
		}
		abs := search + rel
		after := abs + len(needle)
		if after < len(lower) && isHTMLTagBoundary(lower[after]) {
			return abs
		}
		search = abs + len(needle)
	}
	return -1
}

const (
	maxHTMLCellSpan  = 64
	maxHTMLTableCols = 256
)

type htmlTableCell struct {
	text    string
	colspan int
	rowspan int
}

type htmlRowSpanCarry struct {
	remaining int
	text      string
}

// parseHTMLTable extracts rows/cells from HTML table markup without external
// dependencies. It handles <tr>, <th>, <td> (including unclosed HTML5 tags),
// expands colspan and rowspan so downstream columns never shift, strips inner
// markup, and unescapes HTML entities.
func parseHTMLTable(raw string) [][]string {
	var rows [][]string
	lower := asciiLower(raw)
	pos := 0
	pending := map[int]htmlRowSpanCarry{}
	for pos < len(raw) {
		trAbs := indexHTMLOpenTag(lower, pos, "tr")
		if trAbs < 0 {
			break
		}
		trTagEnd := strings.IndexByte(lower[trAbs:], '>')
		if trTagEnd < 0 {
			break
		}
		rowStart := trAbs + trTagEnd + 1
		trEnd := strings.Index(lower[rowStart:], "</tr>")
		nextTr := indexHTMLOpenTag(lower, rowStart, "tr")
		var rowContent string
		switch {
		case trEnd >= 0 && (nextTr < 0 || rowStart+trEnd < nextTr):
			rowContent = raw[rowStart : rowStart+trEnd]
			pos = rowStart + trEnd + 5
		case nextTr >= 0:
			rowContent = raw[rowStart:nextTr]
			pos = nextTr
		default:
			rowContent = raw[rowStart:]
			pos = len(raw)
		}
		cells := parseHTMLRowCells(rowContent)
		if len(cells) == 0 {
			continue
		}
		row := make([]string, 0, len(cells))
		col := 0
		emitPendingAt := func(c int) bool {
			carry, ok := pending[c]
			if !ok || carry.remaining <= 0 {
				return false
			}
			row = append(row, carry.text)
			carry.remaining--
			if carry.remaining == 0 {
				delete(pending, c)
			} else {
				pending[c] = carry
			}
			return true
		}
		for _, cell := range cells {
			for col < maxHTMLTableCols && emitPendingAt(col) {
				col++
			}
			for spanIdx := 0; spanIdx < cell.colspan && col < maxHTMLTableCols; spanIdx++ {
				if spanIdx > 0 && emitPendingAt(col) {
					col++
					continue
				}
				val := cell.text
				if spanIdx > 0 {
					val = ""
				}
				row = append(row, val)
				if cell.rowspan > 1 {
					pending[col] = htmlRowSpanCarry{remaining: cell.rowspan - 1, text: val}
				}
				col++
			}
		}
		maxPendingCol := -1
		for c, carry := range pending {
			if carry.remaining > 0 && c > maxPendingCol {
				maxPendingCol = c
			}
		}
		for col <= maxPendingCol && col < maxHTMLTableCols {
			if !emitPendingAt(col) {
				row = append(row, "")
			}
			col++
		}
		if len(row) > 0 {
			rows = append(rows, row)
		}
	}
	return rows
}

func parseHTMLRowCells(rowHTML string) []htmlTableCell {
	var cells []htmlTableCell
	lower := asciiLower(rowHTML)
	pos := 0
	for pos < len(rowHTML) {
		tdAbs := indexHTMLOpenTag(lower, pos, "td")
		thAbs := indexHTMLOpenTag(lower, pos, "th")
		nextAbs := -1
		closeTag := ""
		switch {
		case tdAbs >= 0 && (thAbs < 0 || tdAbs < thAbs):
			nextAbs = tdAbs
			closeTag = "</td>"
		case thAbs >= 0:
			nextAbs = thAbs
			closeTag = "</th>"
		}
		if nextAbs < 0 {
			break
		}
		tagEnd := strings.IndexByte(lower[nextAbs:], '>')
		if tagEnd < 0 {
			break
		}
		openTagLower := lower[nextAbs : nextAbs+tagEnd+1]
		colspan := parseHTMLSpanAttr(openTagLower, "colspan")
		rowspan := parseHTMLSpanAttr(openTagLower, "rowspan")
		cellStart := nextAbs + tagEnd + 1
		cellEnd := strings.Index(lower[cellStart:], closeTag)
		// Handle omitted HTML5 closing </td>/</th> before the next sibling cell.
		nextTD := indexHTMLOpenTag(lower, cellStart, "td")
		nextTH := indexHTMLOpenTag(lower, cellStart, "th")
		nextCell := nextTD
		if nextTH >= 0 && (nextCell < 0 || nextTH < nextCell) {
			nextCell = nextTH
		}
		var inner string
		switch {
		case cellEnd >= 0 && (nextCell < 0 || cellStart+cellEnd < nextCell):
			inner = rowHTML[cellStart : cellStart+cellEnd]
			pos = cellStart + cellEnd + len(closeTag)
		case nextCell >= 0:
			inner = rowHTML[cellStart:nextCell]
			pos = nextCell
		default:
			inner = rowHTML[cellStart:]
			pos = len(rowHTML)
		}
		cells = append(cells, htmlTableCell{
			text:    cleanTableCell(stripHTMLTags(inner)),
			colspan: colspan,
			rowspan: rowspan,
		})
	}
	return cells
}

func parseHTMLSpanAttr(openTagLower, attr string) int {
	n := len(openTagLower)
	for i := 0; i+len(attr) < n; i++ {
		if i > 0 && !isHTMLAttrSep(openTagLower[i-1]) {
			continue
		}
		if !strings.HasPrefix(openTagLower[i:], attr) {
			continue
		}
		j := i + len(attr)
		for j < n && isHTMLAttrSep(openTagLower[j]) {
			j++
		}
		if j >= n || openTagLower[j] != '=' {
			continue
		}
		j++
		for j < n && isHTMLAttrSep(openTagLower[j]) {
			j++
		}
		if j < n && (openTagLower[j] == '"' || openTagLower[j] == '\'') {
			j++
		}
		start := j
		for j < n && openTagLower[j] >= '0' && openTagLower[j] <= '9' {
			j++
		}
		if j == start {
			return 1
		}
		v, err := strconv.Atoi(openTagLower[start:j])
		if err != nil || v <= 1 {
			return 1
		}
		if v > maxHTMLCellSpan {
			return maxHTMLCellSpan
		}
		return v
	}
	return 1
}

func isHTMLAttrSep(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func stripHTMLTags(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inTag := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '<':
			inTag = true
		case '>':
			if inTag {
				inTag = false
				b.WriteByte(' ')
			}
		default:
			if !inTag {
				b.WriteByte(s[i])
			}
		}
	}
	return html.UnescapeString(b.String())
}

func cleanTableCell(s string) string {
	fields := strings.Fields(s)
	return strings.Join(fields, " ")
}

func escapeMarkdownTableCell(s string) string {
	return strings.ReplaceAll(s, "|", "\\|")
}

func renderMarkdownTable(rows [][]string) (string, *ports.TableMeta) {
	if len(rows) == 0 {
		return "", nil
	}
	colCount := 0
	for _, r := range rows {
		if len(r) > colCount {
			colCount = len(r)
		}
	}
	if colCount == 0 {
		return "", nil
	}
	padRow := func(r []string) []string {
		out := make([]string, colCount)
		for i := 0; i < len(r) && i < colCount; i++ {
			out[i] = escapeMarkdownTableCell(r[i])
		}
		return out
	}
	var b strings.Builder
	header := padRow(rows[0])
	b.WriteString("| ")
	b.WriteString(strings.Join(header, " | "))
	b.WriteString(" |\n|")
	for i := 0; i < colCount; i++ {
		b.WriteString(" --- |")
	}
	for _, row := range rows[1:] {
		padded := padRow(row)
		b.WriteString("\n| ")
		b.WriteString(strings.Join(padded, " | "))
		b.WriteString(" |")
	}
	return b.String(), tableMetaFromRows(rows)
}

type parsedMarkdownRow struct {
	cells        []string
	hasOuterPipe bool
	pipeCount    int
	isSep        bool
}

// parseMarkdownTableLine splits a single Markdown table line on unescaped '|'
// characters while honoring '\|' escapes (so literal pipes inside cells never
// shift columns). At most one leading and one trailing unescaped '|' are
// trimmed as outer table borders.
func parseMarkdownTableLine(raw string) (parsedMarkdownRow, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return parsedMarkdownRow{}, false
	}
	var pipes []int
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != '|' {
			continue
		}
		bs := 0
		for j := i - 1; j >= 0 && trimmed[j] == '\\'; j-- {
			bs++
		}
		if bs%2 == 0 {
			pipes = append(pipes, i)
		}
	}
	if len(pipes) == 0 {
		return parsedMarkdownRow{}, false
	}
	hasLeading := pipes[0] == 0
	hasTrailing := len(pipes) > 1 && pipes[len(pipes)-1] == len(trimmed)-1
	start := 0
	end := len(trimmed)
	splitStart := 0
	splitEnd := len(pipes)
	if hasLeading {
		start = 1
		splitStart = 1
	}
	if hasTrailing {
		end = len(trimmed) - 1
		splitEnd--
	}
	if splitEnd < splitStart {
		return parsedMarkdownRow{}, false
	}
	innerPipes := pipes[splitStart:splitEnd]
	cells := make([]string, 0, len(innerPipes)+1)
	segStart := start
	for _, p := range innerPipes {
		cells = append(cells, unescapeMarkdownTableCell(trimmed[segStart:p]))
		segStart = p + 1
	}
	cells = append(cells, unescapeMarkdownTableCell(trimmed[segStart:end]))

	isSep := isMarkdownSeparatorCells(cells)
	return parsedMarkdownRow{
		cells:        cells,
		hasOuterPipe: hasLeading && hasTrailing,
		pipeCount:    len(pipes),
		isSep:        isSep,
	}, true
}

func unescapeMarkdownTableCell(segment string) string {
	trimmed := strings.TrimSpace(segment)
	if !strings.Contains(trimmed, `\|`) {
		return trimmed
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] == '\\' && i+1 < len(trimmed) && trimmed[i+1] == '|' {
			b.WriteByte('|')
			i++
			continue
		}
		b.WriteByte(trimmed[i])
	}
	return b.String()
}

func isMarkdownSeparatorCells(cells []string) bool {
	if len(cells) == 0 {
		return false
	}
	hasDash := false
	for _, cell := range cells {
		if cell == "" {
			continue
		}
		if strings.Trim(cell, "-:") != "" {
			return false
		}
		if !strings.Contains(cell, "-") {
			return false
		}
		hasDash = true
	}
	return hasDash
}

func parseMarkdownTableRows(md string) [][]string {
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	parsed := make([]parsedMarkdownRow, len(lines))
	valid := make([]bool, len(lines))
	for i, line := range lines {
		if row, ok := parseMarkdownTableLine(line); ok {
			parsed[i] = row
			valid[i] = true
		}
	}

	// Prefer anchoring on the first valid Markdown separator row (e.g.
	// "| --- | --- |") so any preceding caption lines (even captions containing
	// '|') are skipped and any trailing footnote lines after the table stops
	// are excluded.
	for sepIdx := 1; sepIdx < len(lines); sepIdx++ {
		if !valid[sepIdx] || !parsed[sepIdx].isSep {
			continue
		}
		headerIdx := sepIdx - 1
		if !valid[headerIdx] || parsed[headerIdx].isSep {
			continue
		}
		header := parsed[headerIdx]
		rows := [][]string{header.cells}
		for j := sepIdx + 1; j < len(lines); j++ {
			if !valid[j] {
				break
			}
			if header.hasOuterPipe && !parsed[j].hasOuterPipe {
				break
			}
			if parsed[j].isSep {
				continue
			}
			rows = append(rows, parsed[j].cells)
		}
		return rows
	}

	// Fallback for separator-less Markdown tables: collect the first contiguous
	// run of outer-pipe-framed rows ("| a | b |"), skipping non-table caption
	// or footnote lines that merely contain a '|'.
	var framedRows [][]string
	inFramed := false
	for i := range lines {
		if valid[i] && parsed[i].hasOuterPipe && !parsed[i].isSep {
			framedRows = append(framedRows, parsed[i].cells)
			inFramed = true
			continue
		}
		if inFramed {
			break
		}
	}
	if len(framedRows) > 0 {
		return framedRows
	}

	// Last-resort fallback for unframed pipe tables without a separator row:
	// require at least 2 contiguous lines with the same column count (>1) so a
	// single caption/prose line containing '|' is never mistaken for a table.
	var best [][]string
	var cur [][]string
	curCols := 0
	flush := func() {
		if len(cur) >= 2 && len(best) == 0 {
			best = append([][]string(nil), cur...)
		}
		cur = cur[:0]
		curCols = 0
	}
	for i := range lines {
		if valid[i] && !parsed[i].isSep && len(parsed[i].cells) >= 2 {
			if curCols == 0 || len(parsed[i].cells) == curCols {
				curCols = len(parsed[i].cells)
				cur = append(cur, parsed[i].cells)
				continue
			}
		}
		flush()
		if valid[i] && !parsed[i].isSep && len(parsed[i].cells) >= 2 {
			curCols = len(parsed[i].cells)
			cur = append(cur, parsed[i].cells)
		}
	}
	flush()
	return best
}

func tableMetaFromRows(rows [][]string) *ports.TableMeta {
	if len(rows) == 0 {
		return nil
	}
	colCount := 0
	for _, r := range rows {
		if len(r) > colCount {
			colCount = len(r)
		}
	}
	dataRows := len(rows) - 1
	if dataRows < 1 {
		dataRows = len(rows)
	}
	return &ports.TableMeta{
		Header:      append([]string(nil), rows[0]...),
		RowStart:    1,
		RowEnd:      dataRows,
		ColumnCount: colCount,
	}
}

// appendMarkdownBlocks converts Markdown fallback output into structured
// heading/paragraph/table/formula DocumentBlocks.
func appendMarkdownBlocks(result *ports.ParseResult, provider, md string) {
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	var headings headingStack
	offset := 0
	titleAssigned := false
	emit := func(kind, text string, meta *ports.TableMeta) {
		text = strings.TrimSpace(text)
		if text == "" {
			return
		}
		start := offset
		end := start + len(text)
		offset = end + 1
		result.Blocks = append(result.Blocks, ports.DocumentBlock{
			BlockID:     fmt.Sprintf("ext-%s-%d", provider, len(result.Blocks)+1),
			Kind:        kind,
			Text:        text,
			HeadingPath: headings.path(),
			PageNumber:  1,
			SourcePath:  formatLayoutSourcePath(provider, 1, nil, nil),
			StartOffset: start,
			EndOffset:   end,
			Table:       meta,
		})
	}

	var paraBuf []string
	flushPara := func() {
		if len(paraBuf) > 0 {
			emit("paragraph", strings.Join(paraBuf, "\n"), nil)
			paraBuf = paraBuf[:0]
		}
	}

	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" {
			flushPara()
			continue
		}
		// Heading line: # .. ######
		if strings.HasPrefix(trimmed, "#") {
			level := 0
			for level < len(trimmed) && level < 6 && trimmed[level] == '#' {
				level++
			}
			if level > 0 && level < len(trimmed) && trimmed[level] == ' ' {
				flushPara()
				title := strings.TrimSpace(trimmed[level+1:])
				if title != "" {
					headings.push(level, title)
					if !titleAssigned {
						result.Title = title
						titleAssigned = true
					}
					emit("heading", title, nil)
				}
				continue
			}
		}
		// Block formula: $$ ... $$
		if strings.HasPrefix(trimmed, "$$") {
			flushPara()
			if len(trimmed) > 4 && strings.HasSuffix(trimmed, "$$") {
				emit("formula", trimmed, nil)
				continue
			}
			formulaLines := []string{trimmed}
			for i+1 < len(lines) {
				i++
				next := strings.TrimSpace(lines[i])
				formulaLines = append(formulaLines, next)
				if strings.HasSuffix(next, "$$") {
					break
				}
			}
			emit("formula", strings.Join(formulaLines, "\n"), nil)
			continue
		}
		// Markdown table block
		if strings.HasPrefix(trimmed, "|") && strings.Contains(trimmed[1:], "|") {
			flushPara()
			tableLines := []string{trimmed}
			for i+1 < len(lines) {
				next := strings.TrimSpace(lines[i+1])
				if !strings.HasPrefix(next, "|") {
					break
				}
				i++
				tableLines = append(tableLines, next)
			}
			tableText := strings.Join(tableLines, "\n")
			_, meta := formatTableContent(tableText, "")
			emit("table", tableText, meta)
			continue
		}
		paraBuf = append(paraBuf, trimmed)
	}
	flushPara()
}

func normalizeExt(raw string) string {
	ext := strings.ToLower(strings.TrimSpace(raw))
	if ext == "" {
		return ""
	}
	if !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}
	return ext
}

func extensionForMIME(mimeType string) string {
	mime := strings.ToLower(strings.TrimSpace(strings.Split(mimeType, ";")[0]))
	switch mime {
	case "application/pdf":
		return ".pdf"
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	case "image/bmp", "image/x-ms-bmp":
		return ".bmp"
	default:
		return ""
	}
}

func validateExternalHeaderName(name string) error {
	if name == "" || len(name) > 128 {
		return fmt.Errorf("external parser authHeader must be 1-128 characters")
	}
	switch strings.ToLower(name) {
	case "host", "content-length", "transfer-encoding", "connection", "upgrade":
		return fmt.Errorf("external parser authHeader %q is reserved", name)
	}
	for i := 0; i < len(name); i++ {
		ch := name[i]
		isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
		if !isAlphaNum && ch != '-' && ch != '_' {
			return fmt.Errorf("external parser authHeader %q contains invalid characters", name)
		}
	}
	return nil
}

func truncateText(value string, limit int) string {
	if limit <= 0 || len(value) <= limit {
		return value
	}
	cut := 0
	for cut < len(value) {
		_, size := utf8.DecodeRuneInString(value[cut:])
		if size <= 0 || cut+size > limit {
			break
		}
		cut += size
	}
	return value[:cut]
}

// enrichExternalTableSheets assigns stable sheet names and SheetMeta entries to
// structured table blocks produced by an external layout parser and builds
// corresponding TableRowBatch payloads so Tablehouse materialization keeps
// working when MinerU/Docling/generic_layout is enabled.
func enrichExternalTableSheets(result *ports.ParseResult) []ports.TableRowBatch {
	if result == nil || len(result.Blocks) == 0 {
		return nil
	}
	existingSheets := make(map[string]struct{}, len(result.Sheets))
	for _, s := range result.Sheets {
		if s.Name != "" {
			existingSheets[s.Name] = struct{}{}
		}
	}
	var batches []ports.TableRowBatch
	tableIdx := 0
	for i := range result.Blocks {
		block := &result.Blocks[i]
		if block.Kind != "table" || block.Table == nil {
			continue
		}
		rows := parseMarkdownTableRows(block.Text)
		if len(rows) == 0 {
			continue
		}
		tableIdx++
		sheet := strings.TrimSpace(block.Table.Sheet)
		if sheet == "" {
			sheet = fmt.Sprintf("table_%d", tableIdx)
			block.Table.Sheet = sheet
		}
		colCount := block.Table.ColumnCount
		for _, r := range rows {
			if len(r) > colCount {
				colCount = len(r)
			}
		}
		if colCount == 0 {
			continue
		}
		pad := func(r []string) []string {
			out := make([]string, colCount)
			copy(out, r)
			return out
		}
		header := pad(rows[0])
		dataRows := make([][]string, 0, max(len(rows)-1, 0))
		for _, r := range rows[1:] {
			dataRows = append(dataRows, pad(r))
		}
		if _, exists := existingSheets[sheet]; !exists {
			existingSheets[sheet] = struct{}{}
			sampleLimit := min(len(dataRows), 20)
			samples := make([]string, 0, sampleLimit)
			for _, r := range dataRows[:sampleLimit] {
				samples = append(samples, strings.Join(r, " | "))
			}
			result.Sheets = append(result.Sheets, ports.SheetMeta{
				Name:        sheet,
				Header:      append([]string(nil), header...),
				TotalRows:   int64(len(dataRows)),
				ParsedRows:  int64(len(dataRows)),
				ColumnCount: colCount,
				HeaderRow:   1,
				ParseStatus: "parsed",
				SampleRows:  samples,
				SourcePath:  block.SourcePath,
			})
			result.TotalSheets++
			result.IndexedSheets++
			result.TotalRows += int64(len(dataRows))
			result.IndexedRows += int64(len(dataRows))
			if result.StorageMode == "" {
				result.StorageMode = "full"
			}
		}
		if len(dataRows) > 0 {
			batches = append(batches, ports.TableRowBatch{
				Sheet:       sheet,
				Header:      header,
				RowStart:    2,
				Rows:        dataRows,
				ParsedRows:  int64(len(dataRows)),
				SheetDone:   true,
				ContentHash: hashExternalTableRows(header, dataRows),
			})
		}
	}
	return batches
}

func hashExternalTableRows(header []string, rows [][]string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(strings.Join(header, "\x1f")))
	for _, r := range rows {
		_, _ = h.Write([]byte{'\n'})
		_, _ = h.Write([]byte(strings.Join(r, "\x1f")))
	}
	return hex.EncodeToString(h.Sum(nil))
}
