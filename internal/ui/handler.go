package ui

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/a-h/templ"
	"github.com/shyim/local-s3/internal/auth"
	"github.com/shyim/local-s3/internal/static"
	"github.com/shyim/local-s3/internal/storage"
)

const (
	maxUploadMemory = 32 << 20 // 32 MiB
	defaultPageSize = 1000
)

func Register(mux *http.ServeMux, store storage.Store, accounts []auth.Account) {
	registerHandler(mux, &uiHandler{
		store:    store,
		accounts: accounts,
		pageSize: defaultPageSize,
	})
}

func registerHandler(mux *http.ServeMux, h *uiHandler) {
	mux.HandleFunc("GET /_ui", h.handleIndex)
	mux.HandleFunc("GET /_ui/bucket/{bucket}", h.handleBucket)
	mux.HandleFunc("GET /_ui/bucket/{bucket}/browse/{path...}", h.handleBrowse)
	mux.HandleFunc("GET /_ui/bucket/{bucket}/object/{key...}", h.handleDownload)
	mux.HandleFunc("POST /_ui/bucket/{bucket}/upload", h.handleUpload)
	mux.HandleFunc("POST /_ui/bucket/{bucket}/delete", h.handleDelete)
	mux.HandleFunc("POST /_ui/bucket/{bucket}/create-folder", h.handleCreateFolder)
	mux.HandleFunc("POST /_ui/create-bucket", h.handleCreateBucket)
	mux.HandleFunc("POST /_ui/bucket/{bucket}/delete-bucket", h.handleDeleteBucket)
	mux.Handle("GET /_ui/static/", http.StripPrefix("/_ui/static/", http.FileServerFS(static.FS)))
}

type uiHandler struct {
	store    storage.Store
	accounts []auth.Account
	pageSize int
}

func (h *uiHandler) handleIndex(w http.ResponseWriter, r *http.Request) {
	buckets, err := h.store.ListBuckets()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	renderComponent(w, r, indexPage(buckets, h.accounts))
}

func (h *uiHandler) handleBucket(w http.ResponseWriter, r *http.Request) {
	bucket := r.PathValue("bucket")
	h.renderBrowse(w, r, bucket, "")
}

func (h *uiHandler) handleBrowse(w http.ResponseWriter, r *http.Request) {
	bucket := r.PathValue("bucket")
	prefix := r.PathValue("path")

	// Ensure prefix ends with / for directory browsing
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}

	h.renderBrowse(w, r, bucket, prefix)
}

func (h *uiHandler) renderBrowse(w http.ResponseWriter, r *http.Request, bucket, prefix string) {
	after := r.URL.Query().Get("after")
	rawPrev := r.URL.Query().Get("prev")
	pageSize := h.pageSize
	if pageSize <= 0 {
		pageSize = defaultPageSize
	}

	result, err := h.store.ListObjects(bucket, storage.ListOptions{
		Prefix:     prefix,
		Delimiter:  "/",
		StartAfter: after,
		MaxKeys:    pageSize,
		SkipETag:   true,
	})
	if err != nil {
		writeStorageError(w, err)
		return
	}

	pagination := buildPagination(bucket, prefix, after, rawPrev, result.IsTruncated, result.LastKey)
	renderComponent(w, r, browsePage(bucket, prefix, result.Objects, result.CommonPrefixes, pagination))
}

func (h *uiHandler) handleDownload(w http.ResponseWriter, r *http.Request) {
	bucket := r.PathValue("bucket")
	key := r.PathValue("key")

	reader, info, err := h.store.GetObject(bucket, key)
	if err != nil {
		writeStorageError(w, err)
		return
	}
	defer func() { _ = reader.Close() }()

	w.Header().Set("Content-Type", info.ContentType)
	w.Header().Set("ETag", fmt.Sprintf("\"%s\"", info.ETag))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox")
	http.ServeContent(w, r, "", info.LastModified, reader)
}

func (h *uiHandler) handleUpload(w http.ResponseWriter, r *http.Request) {
	bucket := r.PathValue("bucket")

	if err := r.ParseMultipartForm(maxUploadMemory); err != nil {
		http.Error(w, "Failed to parse form", http.StatusBadRequest)
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}

	prefix, ok := normalizePrefix(r.FormValue("prefix"))
	if !ok {
		http.Error(w, "Invalid prefix", http.StatusBadRequest)
		return
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "Failed to get file", http.StatusBadRequest)
		return
	}
	defer func() { _ = file.Close() }()

	filename := header.Filename
	if !isSingleSegment(filename) {
		http.Error(w, "Invalid filename", http.StatusBadRequest)
		return
	}

	key := prefix + filename
	if _, err := h.store.PutObject(bucket, key, file); err != nil {
		writeStorageError(w, err)
		return
	}

	http.Redirect(w, r, browseURL(bucket, prefix), http.StatusSeeOther)
}

func (h *uiHandler) handleDelete(w http.ResponseWriter, r *http.Request) {
	bucket := r.PathValue("bucket")
	key := r.FormValue("key")

	if err := h.store.DeleteObject(bucket, key); err != nil {
		writeStorageError(w, err)
		return
	}

	prefix := ""
	if idx := strings.LastIndex(key, "/"); idx >= 0 {
		prefix = key[:idx]
	}

	http.Redirect(w, r, browseURL(bucket, prefix), http.StatusSeeOther)
}

func (h *uiHandler) handleCreateFolder(w http.ResponseWriter, r *http.Request) {
	bucket := r.PathValue("bucket")
	prefix, ok := normalizePrefix(r.FormValue("prefix"))
	if !ok {
		http.Error(w, "Invalid prefix", http.StatusBadRequest)
		return
	}

	folderName := strings.TrimSpace(r.FormValue("folder"))
	if !isSingleSegment(folderName) {
		http.Error(w, "Invalid folder name", http.StatusBadRequest)
		return
	}

	key := prefix + folderName + "/.keep"
	if _, err := h.store.PutObject(bucket, key, strings.NewReader("")); err != nil {
		writeStorageError(w, err)
		return
	}

	http.Redirect(w, r, browseURL(bucket, prefix), http.StatusSeeOther)
}

func (h *uiHandler) handleCreateBucket(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		http.Error(w, "Bucket name required", http.StatusBadRequest)
		return
	}

	if err := h.store.EnsureBucket(name); err != nil {
		writeStorageError(w, err)
		return
	}

	http.Redirect(w, r, "/_ui", http.StatusSeeOther)
}

func (h *uiHandler) handleDeleteBucket(w http.ResponseWriter, r *http.Request) {
	bucket := r.PathValue("bucket")

	if err := h.store.DeleteBucket(bucket); err != nil {
		writeStorageError(w, err)
		return
	}

	http.Redirect(w, r, "/_ui", http.StatusSeeOther)
}

func renderComponent(w http.ResponseWriter, r *http.Request, c templ.Component) {
	var buf bytes.Buffer
	if err := c.Render(r.Context(), &buf); err != nil {
		slog.Error("failed to render UI template", "path", r.URL.Path, "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if _, err := w.Write(buf.Bytes()); err != nil {
		slog.Error("failed to write UI response", "path", r.URL.Path, "error", err)
	}
}

func writeStorageError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, storage.ErrInvalidBucket), errors.Is(err, storage.ErrInvalidKey):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, storage.ErrBucketNotFound), errors.Is(err, storage.ErrObjectNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// normalizePrefix validates an optional folder prefix from form input and
// ensures a non-empty prefix ends with a single trailing slash.
func normalizePrefix(prefix string) (string, bool) {
	if prefix == "" {
		return "", true
	}
	trimmed := strings.TrimSuffix(prefix, "/")
	if err := storage.ValidateKey(trimmed); err != nil {
		return "", false
	}
	return trimmed + "/", true
}

func isSingleSegment(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00")
}
