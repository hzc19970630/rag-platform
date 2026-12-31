package httpapi

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/hzc19970630/rag-platform/internal/ingestion"
)

// writeSourcePreview streams the original file without ever exposing the object
// storage location. Active content types are never served inline.
func writeSourcePreview(c *gin.Context, source ingestion.SourceDocument) {
	if source.Body == nil {
		c.Status(http.StatusInternalServerError)
		return
	}
	defer source.Body.Close()
	disposition := "attachment"
	switch source.MimeType {
	case "application/pdf", "text/markdown", "text/plain":
		disposition = "inline"
	}
	c.Header("Content-Type", source.MimeType)
	c.Header("Content-Disposition", contentDisposition(disposition, source.Filename))
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Cache-Control", "private, no-store")
	if source.Size > 0 {
		c.Header("Content-Length", strconv.FormatInt(source.Size, 10))
	}
	c.Status(http.StatusOK)
	if _, err := io.Copy(c.Writer, source.Body); err != nil {
		// Headers are already sent, so a mid-stream failure can only truncate
		// the response and be logged; the client can retry the preview.
		slog.Warn("preview_stream_failed", "filename", source.Filename, "error", err)
	}
}

func writeOCRPageImage(c *gin.Context, image ingestion.OCRPageImage) {
	mimeType := strings.TrimSpace(image.MimeType)
	if mimeType == "" {
		mimeType = "image/jpeg"
	}
	c.Header("Content-Disposition", contentDisposition("inline", image.Filename))
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Cache-Control", "private, no-store")
	c.Header("Content-Length", strconv.Itoa(len(image.Content)))
	c.Data(http.StatusOK, mimeType, image.Content)
}

// contentDisposition formats a Content-Disposition header with both an ASCII
// fallback filename and an RFC 5987 UTF-8 filename* parameter so CJK and other
// Unicode filenames download cleanly across modern browsers.
func contentDisposition(disposition, name string) string {
	asciiFallback := sanitizeFilename(name)
	utf8Name := sanitizeUTF8Filename(name)
	if utf8Name == "" {
		utf8Name = asciiFallback
	}
	return fmt.Sprintf("%s; filename=%q; filename*=UTF-8''%s", disposition, asciiFallback, encodeRFC5987(utf8Name))
}

func sanitizeUTF8Filename(name string) string {
	cleaned := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' || r == '"' || r == ';' {
			return '_'
		}
		return r
	}, strings.TrimSpace(name))
	if strings.Trim(cleaned, "._ ") == "" {
		return "document"
	}
	return cleaned
}

// encodeRFC5987 percent-encodes UTF-8 bytes outside RFC 5987 attr-char.
func encodeRFC5987(value string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(value) * 3)
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '!' || c == '#' || c == '$' || c == '&' || c == '+' || c == '-' || c == '.' ||
			c == '^' || c == '_' || c == '`' || c == '|' || c == '~' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexDigits[c>>4])
		b.WriteByte(hexDigits[c&0x0f])
	}
	return b.String()
}

func sanitizeFilename(name string) string {
	cleaned := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			return r
		default:
			return '_'
		}
	}, name)
	if strings.TrimSpace(cleaned) == "" {
		return "document"
	}
	return cleaned
}
