// Package formats is the storage-neutral contract for accepted upload formats.
// The engine asks a Registry instead of importing a static table, so a future
// docreader- or tenant-provided format set can replace the default without
// touching ingestion or connector code.
package formats

import (
	"path"
	"strings"
)

// Spec is one accepted document format.
type Spec struct {
	// Name is the value exposed by /readyz and configuration.
	Name string
	// MIME is the canonical type stored on document versions.
	MIME string
	// Extensions are matched case-insensitively.
	Extensions []string
	// Accepts reports whether an upload's declared MIME is compatible. The
	// value arrives lowercased and without parameters; an empty value is
	// accepted because browsers often omit it.
	Accepts func(string) bool
}

// Registry resolves filenames and upload MIME types.
type Registry interface {
	Names() []string
	Lookup(filename string) (Spec, bool)
	Canonicalize(filename, mimeType string) (string, bool)
	MIMEForFilename(filename string) string
	ExtensionSupported(filename string) bool
}

// Static is the built-in format set shipped with the deployment.
type Static struct{}

var _ Registry = Static{}

func exact(mime string) func(string) bool {
	return func(value string) bool { return value == "" || value == mime }
}

func textPrefix(value string) bool {
	return value == "" || strings.HasPrefix(value, "text/")
}

var specs = []Spec{
	{Name: "pdf-text", MIME: "application/pdf", Extensions: []string{".pdf"}, Accepts: exact("application/pdf")},
	{Name: "docx", MIME: "application/vnd.openxmlformats-officedocument.wordprocessingml.document", Extensions: []string{".docx"}, Accepts: exact("application/vnd.openxmlformats-officedocument.wordprocessingml.document")},
	{Name: "xlsx", MIME: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", Extensions: []string{".xlsx"}, Accepts: exact("application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")},
	{Name: "csv", MIME: "text/csv", Extensions: []string{".csv"}, Accepts: func(value string) bool {
		return value == "" || value == "text/csv" || value == "application/csv" || value == "text/plain"
	}},
	{Name: "pptx", MIME: "application/vnd.openxmlformats-officedocument.presentationml.presentation", Extensions: []string{".pptx"}, Accepts: exact("application/vnd.openxmlformats-officedocument.presentationml.presentation")},
	// B42 domestic Kingsoft WPS Office formats (.wps / .et / .dps). Browsers
	// often report application/octet-stream, application/zip, or legacy Office
	// MIMEs for WPS extensions, so accept those alongside canonical WPS MIMEs.
	{Name: "wps", MIME: "application/kswps", Extensions: []string{".wps"}, Accepts: func(value string) bool {
		return value == "" || value == "application/kswps" || value == "application/vnd.ms-works" || value == "application/wps-office.wps" || value == "application/octet-stream" || value == "application/zip" || value == "application/msword" || value == "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	}},
	{Name: "et", MIME: "application/kset", Extensions: []string{".et"}, Accepts: func(value string) bool {
		return value == "" || value == "application/kset" || value == "application/et" || value == "application/wps-office.et" || value == "application/octet-stream" || value == "application/zip" || value == "application/vnd.ms-excel" || value == "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	}},
	{Name: "dps", MIME: "application/ksdps", Extensions: []string{".dps"}, Accepts: func(value string) bool {
		return value == "" || value == "application/ksdps" || value == "application/dps" || value == "application/wps-office.dps" || value == "application/octet-stream" || value == "application/zip" || value == "application/vnd.ms-powerpoint" || value == "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	}},
	{Name: "html", MIME: "text/html", Extensions: []string{".html", ".htm"}, Accepts: func(value string) bool {
		return value == "" || value == "text/html" || value == "application/xhtml+xml" || strings.HasPrefix(value, "text/")
	}},
	{Name: "markdown", MIME: "text/markdown", Extensions: []string{".md"}, Accepts: func(value string) bool {
		return value == "" || value == "text/markdown" || value == "text/x-markdown" || value == "text/plain"
	}},
	{Name: "txt", MIME: "text/plain", Extensions: []string{".txt"}, Accepts: textPrefix},
	// B7a/B7b: single images go straight to vision recognition (no text layer).
	{Name: "image-png", MIME: "image/png", Extensions: []string{".png"}, Accepts: exact("image/png")},
	{Name: "image-jpeg", MIME: "image/jpeg", Extensions: []string{".jpg", ".jpeg"}, Accepts: exact("image/jpeg")},
	{Name: "image-webp", MIME: "image/webp", Extensions: []string{".webp"}, Accepts: exact("image/webp")},
	{Name: "image-bmp", MIME: "image/bmp", Extensions: []string{".bmp"}, Accepts: func(value string) bool {
		return value == "" || value == "image/bmp" || value == "image/x-ms-bmp"
	}},
}

// Default returns the built-in registry. Callers that need a deployment- or
// tenant-specific set inject another Registry instead.
func Default() Registry { return Static{} }

// Names returns the supported-format names in their published order.
func (Static) Names() []string {
	names := make([]string, 0, len(specs))
	for _, spec := range specs {
		names = append(names, spec.Name)
	}
	return names
}

// Lookup finds the spec for a filename by extension.
func (Static) Lookup(filename string) (Spec, bool) {
	ext := strings.ToLower(path.Ext(filename))
	for _, spec := range specs {
		for _, candidate := range spec.Extensions {
			if ext == candidate {
				return spec, true
			}
		}
	}
	return Spec{}, false
}

// Canonicalize validates an upload and returns the MIME type to store. The
// declared type is lowercased and stripped of parameters first.
func (s Static) Canonicalize(filename, mimeType string) (string, bool) {
	spec, ok := s.Lookup(filename)
	if !ok {
		return "", false
	}
	value := strings.ToLower(strings.TrimSpace(strings.Split(mimeType, ";")[0]))
	if !spec.Accepts(value) {
		return "", false
	}
	return spec.MIME, true
}

// MIMEForFilename returns the canonical MIME for a known extension, or
// text/plain for an unknown one. Recovered object keys have no declared type.
func (s Static) MIMEForFilename(filename string) string {
	if spec, ok := s.Lookup(filename); ok {
		return spec.MIME
	}
	return "text/plain"
}

// ExtensionSupported reports whether the filename has an accepted extension.
func (s Static) ExtensionSupported(filename string) bool {
	_, ok := s.Lookup(filename)
	return ok
}

// Names is the convenience form for the built-in registry, used by the
// configuration loader before the composition root exists.
func Names() []string { return Static{}.Names() }
