package s3

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/shyim/local-s3/internal/auth"
	"github.com/shyim/local-s3/internal/storage"
)

const defaultMaxKeys = 1000

func (h *Handler) handleListBuckets(w http.ResponseWriter, r *http.Request, account *auth.Account) {
	buckets, err := h.store.ListBuckets()
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}

	xBuckets := make([]xmlBucket, 0, len(buckets))
	for _, b := range buckets {
		if account != nil && !account.CanAccessBucket(b.Name) {
			continue
		}
		xBuckets = append(xBuckets, xmlBucket{
			Name:         b.Name,
			CreationDate: b.CreationDate.UTC().Format(time.RFC3339),
		})
	}

	writeXMLResponse(w, http.StatusOK, xmlListBucketsResult{
		Xmlns:   s3XMLNS,
		Owner:   defaultOwner,
		Buckets: xBuckets,
	})
}

func (h *Handler) handleListObjects(w http.ResponseWriter, r *http.Request, bucket string, v2 bool) {
	q := r.URL.Query()
	prefix := q.Get("prefix")
	delimiter := q.Get("delimiter")
	maxKeys := defaultMaxKeys
	if raw := q.Get("max-keys"); raw != "" {
		mk, err := strconv.Atoi(raw)
		if err != nil || mk < 0 {
			writeError(w, r, http.StatusBadRequest, "InvalidArgument", "Argument max-keys must be a non-negative integer")
			return
		}
		maxKeys = mk
	}

	var (
		marker            string
		startAfter        string
		continuationToken string
		cursor            string
	)
	if v2 {
		startAfter = q.Get("start-after")
		continuationToken = q.Get("continuation-token")
		if continuationToken != "" {
			decoded, ok := decodeContinuationToken(continuationToken)
			if !ok {
				writeError(w, r, http.StatusBadRequest, "InvalidArgument", "The continuation token provided is incorrect")
				return
			}
			cursor = decoded
		} else {
			cursor = startAfter
		}
	} else {
		marker = q.Get("marker")
		cursor = marker
	}

	var result *storage.ListResult
	if maxKeys == 0 {
		if _, err := h.store.HeadBucket(bucket); err != nil {
			writeStorageError(w, r, err)
			return
		}
		result = &storage.ListResult{}
	} else {
		var err error
		result, err = h.store.ListObjects(bucket, storage.ListOptions{
			Prefix:     prefix,
			Delimiter:  delimiter,
			StartAfter: cursor,
			MaxKeys:    maxKeys,
		})
		if err != nil {
			writeStorageError(w, r, err)
			return
		}
	}

	contents := make([]xmlObjectContent, 0, len(result.Objects))
	for _, o := range result.Objects {
		item := xmlObjectContent{
			Key:          o.Key,
			LastModified: o.LastModified.UTC().Format(time.RFC3339),
			ETag:         fmt.Sprintf("\"%s\"", o.ETag),
			Size:         o.Size,
			StorageClass: "STANDARD",
		}
		if !v2 {
			owner := defaultOwner
			item.Owner = &owner
		}
		contents = append(contents, item)
	}

	cps := make([]xmlCommonPrefix, 0, len(result.CommonPrefixes))
	for _, cp := range result.CommonPrefixes {
		cps = append(cps, xmlCommonPrefix{Prefix: cp})
	}

	resp := xmlListBucketResult{
		Xmlns:          s3XMLNS,
		Name:           bucket,
		Prefix:         prefix,
		Delimiter:      delimiter,
		MaxKeys:        maxKeys,
		IsTruncated:    result.IsTruncated,
		Contents:       contents,
		CommonPrefixes: cps,
	}
	if v2 {
		kc := len(contents) + len(cps)
		resp.KeyCount = &kc
		resp.StartAfter = startAfter
		resp.ContinuationToken = continuationToken
		if result.IsTruncated && result.LastKey != "" {
			resp.NextContinuationToken = encodeContinuationToken(result.LastKey)
		}
	} else {
		resp.Marker = &marker
		if result.IsTruncated && result.LastKey != "" {
			resp.NextMarker = result.LastKey
		}
	}

	writeXMLResponse(w, http.StatusOK, resp)
}

func encodeContinuationToken(lastKey string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(lastKey))
}

func decodeContinuationToken(token string) (string, bool) {
	b, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(b) == 0 {
		return "", false
	}
	return string(b), true
}

func (h *Handler) handleHeadBucket(w http.ResponseWriter, r *http.Request, bucket string) {
	if _, err := h.store.HeadBucket(bucket); err != nil {
		writeStorageError(w, r, err)
		return
	}
	w.Header().Set("X-Amz-Bucket-Region", "us-east-1")
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleCreateBucket(w http.ResponseWriter, r *http.Request, account *auth.Account, bucket string) {
	if !requireWrite(w, r, account) {
		return
	}

	if err := h.store.EnsureBucket(bucket); err != nil {
		writeStorageError(w, r, err)
		return
	}
	w.Header().Set("Location", "/"+bucket)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleDeleteBucket(w http.ResponseWriter, r *http.Request, account *auth.Account, bucket string) {
	if !requireWrite(w, r, account) {
		return
	}

	if err := h.store.DeleteEmptyBucket(bucket); err != nil {
		writeStorageError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
