package abs

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// EbookReader is shared with the native reader; ABS only translates its file
// identifiers, credential and progress payload.
type EbookReader interface {
	ResolveReaderFile(context.Context, string, int, catalog.AccessFilter) (*models.MediaFile, error)
	ServeOriginalReaderFile(http.ResponseWriter, *http.Request, *models.MediaFile) error
	ReaderProgress(context.Context, int, string, string, catalog.AccessFilter) (*models.EbookReaderProgress, error)
	PatchReaderProgress(context.Context, models.EbookReaderProgress, models.EbookProgressPatch, catalog.AccessFilter) error
	DeleteReaderProgress(context.Context, int, string, string, int, catalog.AccessFilter) error
}

func ebookProgressRow(p *models.EbookReaderProgress) *ProgressRow {
	if p == nil {
		return nil
	}
	return &ProgressRow{
		UserID: strconv.Itoa(p.UserID), ProfileID: p.ProfileID, ContentID: p.ContentID,
		EbookFileID: p.FileID, EbookLocation: p.Location, ProgressPct: p.Progress, UpdatedAt: p.UpdatedAt,
		IsFinished:       p.Progress >= models.EbookFinishedProgressThreshold,
		HideFromContinue: p.HideFromContinue,
	}
}

func (h *Handler) readEbookProgress(ctx context.Context, a ctxAuth, id string, files []*models.MediaFile, access catalog.AccessFilter) (*ProgressRow, error) {
	if h.deps.EbookReader == nil {
		return nil, nil
	}
	uid, err := strconv.Atoi(a.UserID)
	if err != nil {
		return nil, err
	}
	p, err := h.deps.EbookReader.ReaderProgress(ctx, uid, a.ProfileID, id, access)
	if err != nil || p == nil {
		return nil, err
	}
	for _, file := range files {
		if file != nil && file.ID == p.FileID {
			return ebookProgressRow(p), nil
		}
	}
	return nil, nil
}

func (h *Handler) applyEbookProgress(ctx context.Context, a ctxAuth, b progressBody, updatedAt time.Time, access catalog.AccessFilter) (*ProgressRow, error) {
	files, err := h.deps.MediaStore.GetMediaFiles(ctx, b.LibraryItemID, access)
	if err != nil {
		return nil, err
	}
	file := models.PreferredEbookFile(files)
	if file == nil || h.deps.EbookReader == nil {
		return nil, ErrNotFound
	}
	if b.EbookProgress != nil && (*b.EbookProgress < 0 || *b.EbookProgress > 1) {
		return nil, errInvalidEbookProgress
	}
	uid, err := strconv.Atoi(a.UserID)
	if err != nil {
		return nil, err
	}
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	p := models.EbookReaderProgress{UserID: uid, ProfileID: a.ProfileID, ContentID: b.LibraryItemID, FileID: file.ID, UpdatedAt: updatedAt}
	changes := models.EbookProgressPatch{Location: b.EbookLocation, Fraction: b.EbookProgress, Finished: b.IsFinished, HideFromContinue: b.HideFromContinueListening}
	if changes != (models.EbookProgressPatch{}) {
		if err := h.deps.EbookReader.PatchReaderProgress(ctx, p, changes, access); err != nil {
			return nil, err
		}
	}
	return h.readEbookProgress(ctx, a, b.LibraryItemID, files, access)
}

// Silo indexes each ebook file. ABS treats a file directly under the library
// root as loose and a nested file as part of its enclosing book folder.
func ebookItemPath(lib AudiobookLibrary, file string) string {
	if rel, _, ok := libraryRelPath(lib, file); ok && strings.Contains(rel, "/") {
		return filepath.Dir(file)
	}
	return file
}

func setEbookFiles(item *LibraryItem, root string, files []*models.MediaFile) {
	primary := models.PreferredEbookFile(files)
	item.Size = 0
	for _, f := range files {
		format := f.EbookFormat()
		if format == "" {
			continue
		}
		lf := catalogLibraryFile(root, f, models.MediaTypeEbook)
		if f.ID == primary.ID {
			item.Media.EbookFormat = &format
			item.Media.EbookFile = &EbookFile{LibraryFile: lf, EbookFormat: format}
		}
		lf.IsSupplementary = new(f.ID != primary.ID)
		item.LibraryFiles = append(item.LibraryFiles, lf)
		item.Size += f.FileSize
	}
	item.Media.Size = item.Size
	item.NumFiles = len(item.LibraryFiles)
	item.IsMissing = primary == nil
}

func (h *Handler) handleEbookFile(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return
	}
	id := chi.URLParam(r, "id")
	item, err := h.libraryItemByID(r.Context(), id, access)
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "lookup ebook", err)
		return
	}
	if item == nil || item.Type != models.MediaTypeEbook {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	files, err := h.deps.MediaStore.GetMediaFiles(r.Context(), id, access)
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "load ebook files", err)
		return
	}
	f := models.PreferredEbookFile(files)
	if ino := chi.URLParam(r, "fileid"); ino != "" {
		f = nil
		for _, candidate := range files {
			if candidate.EbookFormat() != "" && inoForPath(candidate.FilePath) == ino {
				f = candidate
				break
			}
		}
		if f == nil {
			writeABSText(w, http.StatusBadRequest, "Invalid ebook file id")
			return
		}
	}
	if f == nil {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	h.serveReaderFile(w, r, a, access, id, f.ID)
}

func (h *Handler) serveReaderFile(w http.ResponseWriter, r *http.Request, a ctxAuth, access catalog.AccessFilter, id string, fileID int) {
	reader := h.deps.EbookReader
	if reader == nil {
		writeABSStatus(w, http.StatusServiceUnavailable)
		return
	}
	f, err := reader.ResolveReaderFile(r.Context(), id, fileID, access)
	if err != nil || f == nil {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("Cache-Control", "private, no-cache")
	attachABSTransfer(r.Context(), a.UserID, a.ProfileID, f.ID)
	if err := reader.ServeOriginalReaderFile(w, r, f); errors.Is(err, catalog.ErrItemNotFound) {
		writeABSStatus(w, http.StatusNotFound)
	} else if err != nil {
		absError(w, r, http.StatusInternalServerError, "serve ebook", err)
	}
}
