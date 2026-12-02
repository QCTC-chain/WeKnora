package utils

import (
	"sort"
	"strings"
)

// supportedImportFileExtensions is the single source of truth for extensions
// accepted by every knowledge import path: direct upload, file-URL download,
// the worker's post-download re-check and data source connectors. Keeping one
// set avoids the drift that let direct upload accept xlsx while URL import
// rejected it (#2447). Locally registered parser formats are checked against
// this set by docparser's contract test to prevent advertised-but-rejected
// formats (#4598).
var supportedImportFileExtensions = map[string]struct{}{
	"pdf": {}, "txt": {}, "docx": {}, "doc": {}, "wps": {}, "epub": {},
	"docm": {}, "odt": {}, "rtf": {},
	"html": {}, "htm": {}, "mhtml": {}, "md": {}, "markdown": {},
	"xmind": {},
	"png":   {}, "jpg": {}, "jpeg": {}, "gif": {},
	"bmp": {}, "tiff": {}, "webp": {},
	"csv": {}, "xlsx": {}, "xls": {}, "et": {}, "pptx": {}, "ppt": {}, "dps": {}, "json": {},
	"xlsm": {}, "ods": {}, "pptm": {}, "odp": {},
	"mp3": {}, "wav": {}, "m4a": {}, "flac": {}, "ogg": {},
}

// NormalizeImportExtension lowercases an extension and strips surrounding
// whitespace and one leading dot, so callers can pass "xlsx", ".XLSX" or a
// raw user-supplied file_type.
func NormalizeImportExtension(ext string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(ext), "."))
}

// IsZipArchiveExtension reports whether a filename carries a .zip extension.
// Zip archives are expanded by the direct-upload path into one knowledge entry
// per Markdown document (see the archive import service); the shared
// supportedImportFileExtensions set is deliberately NOT extended, so URL
// import and data-source connectors keep rejecting archives until a
// worker-side expansion exists for them too.
func IsZipArchiveExtension(ext string) bool {
	return NormalizeImportExtension(ext) == "zip"
}

// IsSupportedImportExtension reports whether a bare extension can be imported.
func IsSupportedImportExtension(ext string) bool {
	ext = NormalizeImportExtension(ext)
	if ext == "" {
		return false
	}
	_, ok := supportedImportFileExtensions[ext]
	return ok
}

// SupportedImportExtensions returns a sorted copy of the supported extensions.
func SupportedImportExtensions() []string {
	out := make([]string, 0, len(supportedImportFileExtensions))
	for ext := range supportedImportFileExtensions {
		out = append(out, ext)
	}
	sort.Strings(out)
	return out
}
