package s3

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/shyim/local-s3/internal/auth"
	"github.com/shyim/local-s3/internal/storage"
)

const (
	maxCompleteMultipartBody = 4 << 20 // 4 MiB
	defaultMaxParts          = 1000
)

func (h *Handler) handleCreateMultipartUpload(w http.ResponseWriter, r *http.Request, account *auth.Account, bucket, key string) {
	if !requireWrite(w, r, account) {
		return
	}

	uploadID, err := h.store.CreateMultipartUpload(bucket, key)
	if err != nil {
		writeStorageError(w, r, err)
		return
	}

	writeXMLResponse(w, http.StatusOK, xmlInitiateMultipartUploadResult{
		Xmlns:    s3XMLNS,
		Bucket:   bucket,
		Key:      key,
		UploadID: uploadID,
	})
}

func (h *Handler) handleUploadPart(w http.ResponseWriter, r *http.Request, account *auth.Account, bucket, key, uploadID string) {
	if !requireWrite(w, r, account) {
		return
	}

	partNumber, err := strconv.Atoi(r.URL.Query().Get("partNumber"))
	if err != nil || partNumber < 1 || partNumber > 10000 {
		writeError(w, r, http.StatusBadRequest, "InvalidArgument", "Part number must be an integer between 1 and 10000, inclusive")
		return
	}

	body := newPayloadReader(r)
	part, err := h.store.UploadPart(bucket, key, uploadID, partNumber, body)
	if err != nil {
		switch {
		case errors.Is(err, ErrBadDigest):
			writeError(w, r, http.StatusBadRequest, "BadDigest", err.Error())
		case errors.Is(err, ErrContentSHA256Mismatch):
			writeError(w, r, http.StatusBadRequest, "XAmzContentSHA256Mismatch", "The provided 'x-amz-content-sha256' header does not match what was computed.")
		case errors.Is(err, ErrIncompleteBody):
			writeError(w, r, http.StatusBadRequest, "IncompleteBody", err.Error())
		case errors.Is(err, storage.ErrInvalidBucket),
			errors.Is(err, storage.ErrInvalidKey),
			errors.Is(err, storage.ErrInvalidPartNumber),
			errors.Is(err, storage.ErrUploadNotFound):
			writeStorageError(w, r, err)
		default:
			slog.Error("failed to upload part", "bucket", bucket, "key", key, "upload_id", uploadID, "part", partNumber, "error", err)
			writeError(w, r, http.StatusInternalServerError, "InternalError", err.Error())
		}
		return
	}

	if algo, sum := body.ChecksumHeader(); algo != "" {
		w.Header().Set("X-Amz-Checksum-"+algo, sum)
	}
	w.Header().Set("ETag", fmt.Sprintf("\"%s\"", part.ETag))
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleCompleteMultipartUpload(w http.ResponseWriter, r *http.Request, account *auth.Account, bucket, key, uploadID string) {
	if !requireWrite(w, r, account) {
		return
	}

	parts, err := parseCompleteMultipartRequest(http.MaxBytesReader(w, r.Body, maxCompleteMultipartBody))
	if err != nil {
		if errors.Is(err, errBodyTooLarge) {
			writeError(w, r, http.StatusBadRequest, "MaxMessageLengthExceeded", "Your request was too big")
			return
		}
		writeError(w, r, http.StatusBadRequest, "MalformedXML", "The XML you provided was not well-formed or did not validate against our published schema")
		return
	}

	info, err := h.store.CompleteMultipartUpload(bucket, key, uploadID, parts)
	if err != nil {
		writeStorageError(w, r, err)
		return
	}

	etag := fmt.Sprintf("\"%s\"", info.ETag)
	w.Header().Set("ETag", etag)
	writeXMLResponse(w, http.StatusOK, xmlCompleteMultipartUploadResult{
		Xmlns:    s3XMLNS,
		Location: fmt.Sprintf("/%s/%s", bucket, key),
		Bucket:   bucket,
		Key:      key,
		ETag:     etag,
	})
}

func (h *Handler) handleAbortMultipartUpload(w http.ResponseWriter, r *http.Request, account *auth.Account, bucket, key, uploadID string) {
	if !requireWrite(w, r, account) {
		return
	}

	if err := h.store.AbortMultipartUpload(bucket, key, uploadID); err != nil {
		writeStorageError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleListParts(w http.ResponseWriter, r *http.Request, bucket, key, uploadID string) {
	q := r.URL.Query()
	maxParts := defaultMaxParts
	if raw := q.Get("max-parts"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			writeError(w, r, http.StatusBadRequest, "InvalidArgument", "Argument max-parts must be a non-negative integer")
			return
		}
		maxParts = n
	}

	marker := 0
	if raw := q.Get("part-number-marker"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			writeError(w, r, http.StatusBadRequest, "InvalidArgument", "Argument part-number-marker must be a non-negative integer")
			return
		}
		marker = n
	}

	allParts, err := h.store.ListParts(bucket, key, uploadID)
	if err != nil {
		writeStorageError(w, r, err)
		return
	}

	filtered := make([]storage.MultipartPart, 0, len(allParts))
	for _, p := range allParts {
		if p.PartNumber > marker {
			filtered = append(filtered, p)
		}
	}

	isTruncated := false
	if len(filtered) > maxParts {
		isTruncated = true
		filtered = filtered[:maxParts]
	}

	nextMarker := 0
	xmlParts := make([]xmlPart, 0, len(filtered))
	for _, p := range filtered {
		nextMarker = p.PartNumber
		xmlParts = append(xmlParts, xmlPart{
			PartNumber:   p.PartNumber,
			LastModified: p.LastModified.UTC().Format(time.RFC3339),
			ETag:         fmt.Sprintf("\"%s\"", p.ETag),
			Size:         p.Size,
		})
	}

	writeXMLResponse(w, http.StatusOK, xmlListPartsResult{
		Xmlns:                s3XMLNS,
		Bucket:               bucket,
		Key:                  key,
		UploadID:             uploadID,
		StorageClass:         "STANDARD",
		PartNumberMarker:     marker,
		NextPartNumberMarker: nextMarker,
		MaxParts:             maxParts,
		IsTruncated:          isTruncated,
		Parts:                xmlParts,
	})
}

func parseCompleteMultipartRequest(r io.Reader) ([]storage.CompletedPart, error) {
	type xmlCompletedPart struct {
		PartNumber int    `xml:"PartNumber"`
		ETag       string `xml:"ETag"`
	}

	decoder := xml.NewDecoder(r)
	var root xml.StartElement
	for {
		token, err := decoder.Token()
		if err != nil {
			return nil, classifyXMLReadError(err)
		}
		if start, ok := token.(xml.StartElement); ok {
			root = start
			break
		}
	}
	if root.Name.Local != "CompleteMultipartUpload" {
		return nil, errMalformedXML
	}

	var parts []storage.CompletedPart
	for {
		token, err := decoder.Token()
		if err != nil {
			return nil, classifyXMLReadError(err)
		}
		switch tok := token.(type) {
		case xml.StartElement:
			if tok.Name.Local == "Part" {
				var p xmlCompletedPart
				if err := decoder.DecodeElement(&p, &tok); err != nil {
					return nil, classifyXMLReadError(err)
				}
				if p.PartNumber <= 0 || p.ETag == "" {
					return nil, errMalformedXML
				}
				parts = append(parts, storage.CompletedPart{
					PartNumber: p.PartNumber,
					ETag:       p.ETag,
				})
			} else {
				if err := decoder.Skip(); err != nil {
					return nil, classifyXMLReadError(err)
				}
			}
		case xml.EndElement:
			if tok.Name == root.Name {
				if len(parts) == 0 {
					return nil, errMalformedXML
				}
				return parts, nil
			}
		}
	}
}
