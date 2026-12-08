package s3

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shyim/local-s3/internal/auth"
	"github.com/shyim/local-s3/internal/storage"
)

const (
	maxCompleteMultipartBody = 4 << 20 // 4 MiB
	defaultMaxParts          = 1000
	defaultMaxUploads        = 1000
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

func (h *Handler) handleUploadPartCopy(w http.ResponseWriter, r *http.Request, account *auth.Account, dstBucket, dstKey, uploadID string) {
	if !requireWrite(w, r, account) {
		return
	}

	partNumber, err := strconv.Atoi(r.URL.Query().Get("partNumber"))
	if err != nil || partNumber < 1 || partNumber > 10000 {
		writeError(w, r, http.StatusBadRequest, "InvalidArgument", "Part number must be an integer between 1 and 10000, inclusive")
		return
	}

	srcBucket, srcKey, ok := parseCopySource(r.Header.Get("X-Amz-Copy-Source"))
	if !ok {
		writeError(w, r, http.StatusBadRequest, "InvalidArgument", "Invalid copy source")
		return
	}

	if account != nil && !account.CanAccessBucket(srcBucket) {
		writeError(w, r, http.StatusForbidden, "AccessDenied", "Access Denied")
		return
	}

	srcReader, srcInfo, err := h.store.GetObject(srcBucket, srcKey)
	if err != nil {
		writeStorageError(w, r, err)
		return
	}
	defer func() { _ = srcReader.Close() }()

	if !evalCopyPreconditions(r, srcInfo) {
		writeError(w, r, http.StatusPreconditionFailed, "PreconditionFailed", "At least one of the pre-conditions you specified did not hold")
		return
	}

	var partReader io.Reader = srcReader
	if rawRange := strings.TrimSpace(r.Header.Get("X-Amz-Copy-Source-Range")); rawRange != "" {
		first, length, valid, inBounds := parseCopySourceRange(rawRange, srcInfo.Size)
		if !valid {
			writeError(w, r, http.StatusBadRequest, "InvalidArgument", "The x-amz-copy-source-range value must be of the form bytes=first-last where first and last are the zero-based offsets of the first and last bytes to copy")
			return
		}
		if !inBounds {
			writeError(w, r, http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "The requested copy source range is not satisfiable")
			return
		}
		if _, err := srcReader.Seek(first, io.SeekStart); err != nil {
			slog.Error("failed to seek copy source", "bucket", srcBucket, "key", srcKey, "first", first, "error", err)
			writeError(w, r, http.StatusInternalServerError, "InternalError", err.Error())
			return
		}
		partReader = io.LimitReader(srcReader, length)
	}

	part, err := h.store.UploadPart(dstBucket, dstKey, uploadID, partNumber, partReader)
	if err != nil {
		writeStorageError(w, r, err)
		return
	}

	etag := fmt.Sprintf("\"%s\"", part.ETag)
	w.Header().Set("ETag", etag)
	writeXMLResponse(w, http.StatusOK, xmlCopyPartResult{
		Xmlns:        s3XMLNS,
		ETag:         etag,
		LastModified: part.LastModified.UTC().Format(time.RFC3339),
	})
}

func (h *Handler) handleListMultipartUploads(w http.ResponseWriter, r *http.Request, bucket string) {
	q := r.URL.Query()
	prefix := q.Get("prefix")
	delimiter := q.Get("delimiter")
	keyMarker := q.Get("key-marker")
	uploadIDMarker := q.Get("upload-id-marker")

	maxUploads := defaultMaxUploads
	if raw := q.Get("max-uploads"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			writeError(w, r, http.StatusBadRequest, "InvalidArgument", "Argument max-uploads must be a non-negative integer")
			return
		}
		maxUploads = n
	}

	allUploads, err := h.store.ListMultipartUploads(bucket, prefix)
	if err != nil {
		writeStorageError(w, r, err)
		return
	}

	var uploads []storage.MultipartUploadInfo
	var commonPrefixes []string
	prefixSet := make(map[string]bool)

	for _, u := range allUploads {
		if delimiter != "" {
			afterPrefix := u.Key[len(prefix):]
			if idx := strings.Index(afterPrefix, delimiter); idx >= 0 {
				cp := prefix + afterPrefix[:idx+len(delimiter)]
				if keyMarker != "" && cp <= keyMarker {
					continue
				}
				if !prefixSet[cp] {
					prefixSet[cp] = true
					commonPrefixes = append(commonPrefixes, cp)
				}
				continue
			}
		}

		if keyMarker != "" {
			if uploadIDMarker != "" {
				if u.Key < keyMarker || (u.Key == keyMarker && u.UploadID <= uploadIDMarker) {
					continue
				}
			} else if u.Key <= keyMarker {
				continue
			}
		}
		uploads = append(uploads, u)
	}
	slices.Sort(commonPrefixes)

	var (
		isTruncated        bool
		nextKeyMarker      string
		nextUploadIDMarker string
	)
	if maxUploads == 0 {
		uploads = nil
		commonPrefixes = nil
	} else if len(uploads)+len(commonPrefixes) > maxUploads {
		isTruncated = true
		ui, pi := 0, 0
		for ui+pi < maxUploads {
			switch {
			case ui >= len(uploads):
				nextKeyMarker = commonPrefixes[pi]
				nextUploadIDMarker = ""
				pi++
			case pi >= len(commonPrefixes):
				nextKeyMarker = uploads[ui].Key
				nextUploadIDMarker = uploads[ui].UploadID
				ui++
			case uploads[ui].Key <= commonPrefixes[pi]:
				nextKeyMarker = uploads[ui].Key
				nextUploadIDMarker = uploads[ui].UploadID
				ui++
			default:
				nextKeyMarker = commonPrefixes[pi]
				nextUploadIDMarker = ""
				pi++
			}
		}
		uploads = uploads[:ui]
		commonPrefixes = commonPrefixes[:pi]
	}

	xmlUploads := make([]xmlMultipartUpload, 0, len(uploads))
	for _, u := range uploads {
		xmlUploads = append(xmlUploads, xmlMultipartUpload{
			Key:          u.Key,
			UploadID:     u.UploadID,
			Initiator:    defaultOwner,
			Owner:        defaultOwner,
			StorageClass: "STANDARD",
			Initiated:    u.Initiated.UTC().Format(time.RFC3339),
		})
	}
	xmlPrefixes := make([]xmlCommonPrefix, 0, len(commonPrefixes))
	for _, cp := range commonPrefixes {
		xmlPrefixes = append(xmlPrefixes, xmlCommonPrefix{Prefix: cp})
	}

	writeXMLResponse(w, http.StatusOK, xmlListMultipartUploadsResult{
		Xmlns:              s3XMLNS,
		Bucket:             bucket,
		KeyMarker:          keyMarker,
		UploadIDMarker:     uploadIDMarker,
		NextKeyMarker:      nextKeyMarker,
		NextUploadIDMarker: nextUploadIDMarker,
		Prefix:             prefix,
		Delimiter:          delimiter,
		MaxUploads:         maxUploads,
		IsTruncated:        isTruncated,
		Uploads:            xmlUploads,
		CommonPrefixes:     xmlPrefixes,
	})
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
