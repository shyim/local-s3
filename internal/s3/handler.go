package s3

import (
	"net/http"
	"strings"

	"github.com/shyim/local-s3/internal/auth"
	"github.com/shyim/local-s3/internal/storage"
)

// Option configures an S3 Handler.
type Option func(*Handler)

// WithCORS enables Cross-Origin Resource Sharing on the S3 API handler.
func WithCORS(cfg CORSConfig) Option {
	return func(h *Handler) {
		h.cors = newCORSPolicy(cfg)
	}
}

// Handler serves S3-compatible path-style HTTP requests.
type Handler struct {
	store storage.Store
	auth  *auth.Authenticator
	cors  *corsPolicy
}

// NewHandler creates an S3 HTTP handler backed by store and authenticator.
func NewHandler(store storage.Store, authenticator *auth.Authenticator, opts ...Option) *Handler {
	h := &Handler{store: store, auth: authenticator}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.cors.apply(w, r) {
		return
	}

	account, ok := h.auth.Authenticate(r)
	if !ok {
		writeError(w, r, http.StatusForbidden, "AccessDenied", "Access Denied")
		return
	}

	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")

	// Service-level operation: ListBuckets
	if bucket == "" {
		if r.Method != http.MethodGet {
			writeError(w, r, http.StatusMethodNotAllowed, "MethodNotAllowed", "Method not allowed")
			return
		}
		h.handleListBuckets(w, r, account)
		return
	}

	// Bucket access check
	if account != nil && !account.CanAccessBucket(bucket) {
		writeError(w, r, http.StatusForbidden, "AccessDenied", "Access Denied")
		return
	}

	// Bucket-level operations
	if key == "" {
		h.serveBucket(w, r, account, bucket)
		return
	}

	// Object-level operations
	h.serveObject(w, r, account, bucket, key)
}

func (h *Handler) serveBucket(w http.ResponseWriter, r *http.Request, account *auth.Account, bucket string) {
	switch r.Method {
	case http.MethodGet:
		if r.URL.Query().Has("uploads") {
			h.handleListMultipartUploads(w, r, bucket)
			return
		}
		if r.URL.Query().Has("list-type") {
			if r.URL.Query().Get("list-type") != "2" {
				writeError(w, r, http.StatusBadRequest, "InvalidArgument", "Invalid list-type")
				return
			}
			h.handleListObjects(w, r, bucket, true)
		} else {
			h.handleListObjects(w, r, bucket, false)
		}
	case http.MethodHead:
		h.handleHeadBucket(w, r, bucket)
	case http.MethodPut:
		h.handleCreateBucket(w, r, account, bucket)
	case http.MethodDelete:
		h.handleDeleteBucket(w, r, account, bucket)
	case http.MethodPost:
		if r.URL.Query().Has("delete") {
			h.handleDeleteObjects(w, r, account, bucket)
			return
		}
		writeError(w, r, http.StatusMethodNotAllowed, "MethodNotAllowed", "Method not allowed")
	default:
		writeError(w, r, http.StatusMethodNotAllowed, "MethodNotAllowed", "Method not allowed")
	}
}

func (h *Handler) serveObject(w http.ResponseWriter, r *http.Request, account *auth.Account, bucket, key string) {
	q := r.URL.Query()
	uploadID := q.Get("uploadId")

	switch r.Method {
	case http.MethodGet:
		if uploadID != "" {
			h.handleListParts(w, r, bucket, key, uploadID)
			return
		}
		h.handleGetObject(w, r, bucket, key)
	case http.MethodPut:
		if uploadID != "" {
			if r.Header.Get("X-Amz-Copy-Source") != "" {
				h.handleUploadPartCopy(w, r, account, bucket, key, uploadID)
				return
			}
			h.handleUploadPart(w, r, account, bucket, key, uploadID)
			return
		}
		if r.Header.Get("X-Amz-Copy-Source") != "" {
			h.handleCopyObject(w, r, account, bucket, key)
			return
		}
		h.handlePutObject(w, r, account, bucket, key)
	case http.MethodPost:
		if q.Has("uploads") {
			h.handleCreateMultipartUpload(w, r, account, bucket, key)
			return
		}
		if uploadID != "" {
			h.handleCompleteMultipartUpload(w, r, account, bucket, key, uploadID)
			return
		}
		writeError(w, r, http.StatusMethodNotAllowed, "MethodNotAllowed", "Method not allowed")
	case http.MethodDelete:
		if uploadID != "" {
			h.handleAbortMultipartUpload(w, r, account, bucket, key, uploadID)
			return
		}
		h.handleDeleteObject(w, r, account, bucket, key)
	case http.MethodHead:
		h.handleHeadObject(w, r, bucket, key)
	default:
		writeError(w, r, http.StatusMethodNotAllowed, "MethodNotAllowed", "Method not allowed")
	}
}

func requireWrite(w http.ResponseWriter, r *http.Request, account *auth.Account) bool {
	if account != nil && !account.CanWrite() {
		writeError(w, r, http.StatusForbidden, "AccessDenied", "Write access denied")
		return false
	}
	return true
}
