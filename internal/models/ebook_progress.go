package models

import (
	"path/filepath"
	"strings"
	"time"
)

// EbookReaderProgress is the persisted reader position for one profile and ebook.
type EbookReaderProgress struct {
	UserID           int       `json:"-"`
	ProfileID        string    `json:"-"`
	ContentID        string    `json:"content_id"`
	FileID           int       `json:"file_id"`
	Location         string    `json:"location"`
	Progress         float64   `json:"progress"`
	UpdatedAt        time.Time `json:"updated_at"`
	HideFromContinue bool      `json:"-"`
}

// EbookProgressPatch preserves fields omitted by clients that save a passage,
// a percentage or an explicit read state separately.
type EbookProgressPatch struct {
	Location         *string
	Fraction         *float64
	Finished         *bool
	HideFromContinue *bool
}

var ebookMediaTypes = map[string]string{
	"epub": "application/epub+zip",
	"pdf":  "application/pdf",
	"mobi": "application/x-mobipocket-ebook",
	"azw":  "application/vnd.amazon.ebook",
	"azw3": "application/vnd.amazon.mobi8-ebook",
	"cbz":  "application/vnd.comicbook+zip",
	"cbr":  "application/vnd.comicbook-rar",
	"fb2":  "application/x-fictionbook+xml",
	"fbz":  "application/x-zip-compressed-fb2",
}

// EbookMIMEType returns the media type of a reader format, or "" for an unsupported format.
func EbookMIMEType(format string) string { return ebookMediaTypes[format] }

// EbookReaderFormat resolves a reader-supported format from the filename,
// falling back to the catalog container for older files.
func EbookReaderFormat(path, container string) string {
	if strings.HasSuffix(strings.ToLower(path), ".fb2.zip") {
		return "fbz"
	}
	for _, v := range []string{filepath.Ext(path), container} {
		format := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(v)), ".")
		if EbookMIMEType(format) != "" {
			return format
		}
	}
	return ""
}

func (f *MediaFile) EbookFormat() string {
	if f == nil || !strings.EqualFold(f.BaseType, MediaTypeEbook) {
		return ""
	}
	return EbookReaderFormat(f.FilePath, f.Container)
}

// PreferredEbookFile chooses EPUB first, then the first supported file.
// The native reader and compatibility adapter receive files in catalog order.
func PreferredEbookFile(files []*MediaFile) *MediaFile {
	var first *MediaFile
	for _, f := range files {
		format := f.EbookFormat()
		if format == "epub" {
			return f
		}
		if first == nil && format != "" {
			first = f
		}
	}
	return first
}

// EbookFinishedProgressThreshold is the reading-progress ratio (0..1) at or
// above which an ebook counts as finished/read. Progress strictly between 0
// and this threshold counts as in progress. Shared by the reader API,
// catalog query builder, sections, and recommendation signals so the
// definition of "finished" cannot drift between subsystems.
const EbookFinishedProgressThreshold = 0.9
