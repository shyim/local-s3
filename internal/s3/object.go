package s3

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/shyim/local-s3/internal/auth"
	"github.com/shyim/local-s3/internal/storage"
)

const (
	maxDeleteObjects     = 1000
	maxDeleteObjectsBody = 2 << 20 // 2 MiB
)

var (
	errMalformedXML   = errors.New("malformed XML")
	errTooManyObjects = errors.New("too many objects")
	errBodyTooLarge   = errors.New("request body too large")
)

func (h *Handler) handleGetObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	reader, info, err := h.store.GetObject(bucket, key)
	if err != nil {
		writeStorageError(w, r, err)
		return
	}
	defer func() { _ = reader.Close() }()

	serveObjectRead(w, r, bucket, key, info, reader)
}

func (h *Handler) handleHeadObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	info, err := h.store.HeadObject(bucket, key)
	if err != nil {
		writeStorageError(w, r, err)
		return
	}

	serveObjectRead(w, r, bucket, key, info, nil)
}

func serveObjectRead(w http.ResponseWriter, r *http.Request, bucket, key string, info *storage.ObjectInfo, reader io.ReadSeeker) {
	switch evalPreconditions(r, info) {
	case http.StatusNotModified:
		w.Header().Set("ETag", fmt.Sprintf("\"%s\"", info.ETag))
		w.Header().Set("Last-Modified", info.LastModified.UTC().Format(http.TimeFormat))
		w.WriteHeader(http.StatusNotModified)
		return
	case http.StatusPreconditionFailed:
		writeError(w, r, http.StatusPreconditionFailed, "PreconditionFailed", "At least one of the pre-conditions you specified did not hold")
		return
	}

	if rangeHeader := strings.TrimSpace(r.Header.Get("Range")); rangeHeader != "" && checkIfRange(r, info) {
		start, length, valid, satisfiable := parseByteRange(rangeHeader, info.Size)
		if valid && !satisfiable {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", info.Size))
			writeError(w, r, http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "The requested range is not satisfiable")
			return
		}
		if valid && satisfiable {
			if reader != nil {
				if _, err := reader.Seek(start, io.SeekStart); err != nil {
					slog.Error("failed to seek object", "bucket", bucket, "key", key, "start", start, "error", err)
					writeError(w, r, http.StatusInternalServerError, "InternalError", err.Error())
					return
				}
			}
			writeObjectHeaders(w, info, length)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+length-1, info.Size))
			w.WriteHeader(http.StatusPartialContent)
			if reader != nil {
				if _, err := io.CopyN(w, reader, length); err != nil {
					slog.Error("failed to stream object range", "bucket", bucket, "key", key, "error", err)
				}
			}
			return
		}
	}

	writeObjectHeaders(w, info, info.Size)
	w.WriteHeader(http.StatusOK)

	if reader != nil {
		if _, err := io.Copy(w, reader); err != nil {
			slog.Error("failed to stream object", "bucket", bucket, "key", key, "error", err)
		}
	}
}

func writeObjectHeaders(w http.ResponseWriter, info *storage.ObjectInfo, contentLength int64) {
	w.Header().Set("Content-Type", info.ContentType)
	w.Header().Set("Content-Length", strconv.FormatInt(contentLength, 10))
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("ETag", fmt.Sprintf("\"%s\"", info.ETag))
	w.Header().Set("Last-Modified", info.LastModified.UTC().Format(http.TimeFormat))
}

func (h *Handler) handlePutObject(w http.ResponseWriter, r *http.Request, account *auth.Account, bucket, key string) {
	if !requireWrite(w, r, account) {
		return
	}

	// Decode aws-chunked bodies (used by the AWS CLI and SDKs when sending
	// checksums) and validate any declared checksums before storing.
	body := newPayloadReader(r)
	info, err := h.store.PutObject(bucket, key, body)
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
			errors.Is(err, storage.ErrBucketNotFound):
			writeStorageError(w, r, err)
		default:
			slog.Error("failed to store object", "bucket", bucket, "key", key, "error", err)
			writeError(w, r, http.StatusInternalServerError, "InternalError", err.Error())
		}
		return
	}

	if algo, sum := body.ChecksumHeader(); algo != "" {
		w.Header().Set("X-Amz-Checksum-"+algo, sum)
	}
	w.Header().Set("ETag", fmt.Sprintf("\"%s\"", info.ETag))
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleCopyObject(w http.ResponseWriter, r *http.Request, account *auth.Account, dstBucket, dstKey string) {
	if !requireWrite(w, r, account) {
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

	if _, err := h.store.HeadBucket(dstBucket); err != nil {
		writeStorageError(w, r, err)
		return
	}
	if err := storage.ValidateKey(dstKey); err != nil {
		writeStorageError(w, r, err)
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

	dstInfo, err := h.store.PutObject(dstBucket, dstKey, srcReader)
	if err != nil {
		writeStorageError(w, r, err)
		return
	}

	writeXMLResponse(w, http.StatusOK, xmlCopyObjectResult{
		Xmlns:        s3XMLNS,
		ETag:         fmt.Sprintf("\"%s\"", dstInfo.ETag),
		LastModified: dstInfo.LastModified.UTC().Format(time.RFC3339),
	})
}

func parseCopySource(raw string) (bucket, key string, ok bool) {
	raw = strings.TrimSpace(raw)
	// Strip optional query string (e.g. ?versionId=...) before unescaping so
	// percent-encoded '?' (%3F) inside object keys is preserved.
	raw, _, _ = strings.Cut(raw, "?")
	raw = strings.TrimPrefix(raw, "/")

	rawBucket, rawKey, found := strings.Cut(raw, "/")
	if !found || rawBucket == "" || rawKey == "" {
		return "", "", false
	}

	bucket, err := url.PathUnescape(rawBucket)
	if err != nil || bucket == "" {
		return "", "", false
	}
	key, err = url.PathUnescape(rawKey)
	if err != nil || key == "" {
		return "", "", false
	}
	return bucket, key, true
}

func (h *Handler) handleDeleteObject(w http.ResponseWriter, r *http.Request, account *auth.Account, bucket, key string) {
	if !requireWrite(w, r, account) {
		return
	}

	if err := h.store.DeleteObject(bucket, key); err != nil {
		writeStorageError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleDeleteObjects(w http.ResponseWriter, r *http.Request, account *auth.Account, bucket string) {
	if !requireWrite(w, r, account) {
		return
	}

	if _, err := h.store.HeadBucket(bucket); err != nil {
		writeStorageError(w, r, err)
		return
	}

	keys, quiet, err := parseDeleteObjectsRequest(http.MaxBytesReader(w, r.Body, maxDeleteObjectsBody))
	if err != nil {
		switch {
		case errors.Is(err, errBodyTooLarge):
			writeError(w, r, http.StatusBadRequest, "MaxMessageLengthExceeded", "Your request was too big")
		case errors.Is(err, errTooManyObjects):
			writeError(w, r, http.StatusBadRequest, "InvalidRequest", "You can't delete more than 1000 objects in a single request")
		default:
			writeError(w, r, http.StatusBadRequest, "MalformedXML", "The XML you provided was not well-formed or did not validate against our published schema")
		}
		return
	}

	resp := xmlDeleteResult{Xmlns: s3XMLNS}
	for _, key := range keys {
		if err := h.store.DeleteObject(bucket, key); err != nil {
			code, msg := "InternalError", err.Error()
			if errors.Is(err, storage.ErrInvalidKey) {
				code, msg = "InvalidArgument", "The object key is not valid"
			}
			resp.Errors = append(resp.Errors, xmlDeleteError{Key: key, Code: code, Message: msg})
		} else if !quiet {
			resp.Deleted = append(resp.Deleted, xmlDeletedObject{Key: key})
		}
	}

	writeXMLResponse(w, http.StatusOK, resp)
}

func parseDeleteObjectsRequest(r io.Reader) (keys []string, quiet bool, err error) {
	type deleteObject struct {
		Key string `xml:"Key"`
	}

	decoder := xml.NewDecoder(r)
	var root xml.StartElement
	for {
		token, err := decoder.Token()
		if err != nil {
			return nil, false, classifyXMLReadError(err)
		}
		if start, ok := token.(xml.StartElement); ok {
			root = start
			break
		}
	}
	if root.Name.Local != "Delete" {
		return nil, false, errMalformedXML
	}

	for {
		token, err := decoder.Token()
		if err != nil {
			return nil, false, classifyXMLReadError(err)
		}
		switch tok := token.(type) {
		case xml.StartElement:
			switch tok.Name.Local {
			case "Object":
				if len(keys) >= maxDeleteObjects {
					return nil, false, errTooManyObjects
				}
				var obj deleteObject
				if err := decoder.DecodeElement(&obj, &tok); err != nil {
					return nil, false, classifyXMLReadError(err)
				}
				if obj.Key == "" {
					return nil, false, errMalformedXML
				}
				keys = append(keys, obj.Key)
			case "Quiet":
				if err := decoder.DecodeElement(&quiet, &tok); err != nil {
					return nil, false, classifyXMLReadError(err)
				}
			default:
				if err := decoder.Skip(); err != nil {
					return nil, false, classifyXMLReadError(err)
				}
			}
		case xml.EndElement:
			if tok.Name == root.Name {
				if len(keys) == 0 {
					return nil, false, errMalformedXML
				}
				return keys, quiet, nil
			}
		}
	}
}

func classifyXMLReadError(err error) error {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		return errBodyTooLarge
	}
	return errMalformedXML
}
