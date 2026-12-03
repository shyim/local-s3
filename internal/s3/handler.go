package s3

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/shyim/local-s3/internal/auth"
	"github.com/shyim/local-s3/internal/storage"
)

type Handler struct {
	store    storage.Store
	accounts []auth.Account
}

func NewHandler(store storage.Store, accounts []auth.Account) *Handler {
	return &Handler{store: store, accounts: accounts}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Authenticate
	account := auth.VerifyRequest(h.accounts, r)
	if account == nil && r.URL.Query().Has("X-Amz-Algorithm") {
		account = auth.VerifyPresignedRequest(h.accounts, r)
	}
	if account == nil && len(h.accounts) > 0 {
		writeErrorResponse(w, http.StatusForbidden, "AccessDenied", "Access Denied")
		return
	}

	path := strings.TrimPrefix(r.URL.Path, "/")
	parts := strings.SplitN(path, "/", 2)

	bucket := ""
	key := ""
	if len(parts) >= 1 {
		bucket = parts[0]
	}
	if len(parts) >= 2 {
		key = parts[1]
	}

	// Root request = ListBuckets
	if bucket == "" {
		h.handleListBuckets(w, r, account)
		return
	}

	// Check bucket access
	if account != nil && !account.CanAccessBucket(bucket) {
		writeErrorResponse(w, http.StatusForbidden, "AccessDenied", "Access Denied")
		return
	}

	// Bucket-level operations
	if key == "" {
		switch r.Method {
		case http.MethodGet:
			if r.URL.Query().Has("list-type") {
				h.handleListObjectsV2(w, r, bucket)
			} else {
				h.handleListObjects(w, r, bucket)
			}
		case http.MethodHead:
			h.handleHeadBucket(w, r, bucket)
		case http.MethodPut:
			h.handleCreateBucket(w, r, account, bucket)
		case http.MethodPost:
			if r.URL.Query().Has("delete") {
				h.handleDeleteObjects(w, r, account, bucket)
				return
			}
			// Reuse the default method-not-allowed response.
			fallthrough
		default:
			writeErrorResponse(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "Method not allowed")
		}
		return
	}

	// Object-level operations
	switch r.Method {
	case http.MethodGet:
		h.handleGetObject(w, r, bucket, key)
	case http.MethodPut:
		h.handlePutObject(w, r, account, bucket, key)
	case http.MethodDelete:
		h.handleDeleteObject(w, r, account, bucket, key)
	case http.MethodHead:
		h.handleHeadObject(w, r, bucket, key)
	default:
		writeErrorResponse(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "Method not allowed")
	}
}

func (h *Handler) handleListBuckets(w http.ResponseWriter, _ *http.Request, account *auth.Account) {
	buckets, err := h.store.ListBuckets()
	if err != nil {
		writeErrorResponse(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}

	// Filter by account access
	if account != nil && len(account.Buckets) > 0 {
		var filtered []storage.BucketInfo
		for _, b := range buckets {
			if account.CanAccessBucket(b.Name) {
				filtered = append(filtered, b)
			}
		}
		buckets = filtered
	}

	type xmlBucket struct {
		Name         string `xml:"Name"`
		CreationDate string `xml:"CreationDate"`
	}
	type xmlListBuckets struct {
		XMLName xml.Name    `xml:"ListAllMyBucketsResult"`
		Xmlns   string      `xml:"xmlns,attr"`
		Owner   xmlOwner    `xml:"Owner"`
		Buckets []xmlBucket `xml:"Buckets>Bucket"`
	}

	var xBuckets []xmlBucket
	for _, b := range buckets {
		xBuckets = append(xBuckets, xmlBucket{
			Name:         b.Name,
			CreationDate: b.CreationDate.UTC().Format(time.RFC3339),
		})
	}

	resp := xmlListBuckets{
		Xmlns:   "http://s3.amazonaws.com/doc/2006-03-01/",
		Owner:   xmlOwner{ID: "local-s3", DisplayName: "Local S3"},
		Buckets: xBuckets,
	}

	writeXMLResponse(w, http.StatusOK, resp)
}

func (h *Handler) handleListObjects(w http.ResponseWriter, r *http.Request, bucket string) {
	prefix, delimiter, maxKeys, result, ok := h.listBucketObjects(w, r, bucket)
	if !ok {
		return
	}

	type xmlContent struct {
		Key          string   `xml:"Key"`
		LastModified string   `xml:"LastModified"`
		ETag         string   `xml:"ETag"`
		Size         int64    `xml:"Size"`
		StorageClass string   `xml:"StorageClass"`
		Owner        xmlOwner `xml:"Owner"`
	}
	type xmlCommonPrefix struct {
		Prefix string `xml:"Prefix"`
	}
	type xmlListBucket struct {
		XMLName        xml.Name          `xml:"ListBucketResult"`
		Xmlns          string            `xml:"xmlns,attr"`
		Name           string            `xml:"Name"`
		Prefix         string            `xml:"Prefix"`
		Delimiter      string            `xml:"Delimiter,omitempty"`
		MaxKeys        int               `xml:"MaxKeys"`
		IsTruncated    bool              `xml:"IsTruncated"`
		Contents       []xmlContent      `xml:"Contents"`
		CommonPrefixes []xmlCommonPrefix `xml:"CommonPrefixes,omitempty"`
	}

	var contents []xmlContent
	for _, o := range result.Objects {
		contents = append(contents, xmlContent{
			Key:          o.Key,
			LastModified: o.LastModified.UTC().Format(time.RFC3339),
			ETag:         fmt.Sprintf("\"%s\"", o.ETag),
			Size:         o.Size,
			StorageClass: "STANDARD",
			Owner:        xmlOwner{ID: "local-s3", DisplayName: "Local S3"},
		})
	}

	var cps []xmlCommonPrefix
	for _, cp := range result.CommonPrefixes {
		cps = append(cps, xmlCommonPrefix{Prefix: cp})
	}

	resp := xmlListBucket{
		Xmlns:          "http://s3.amazonaws.com/doc/2006-03-01/",
		Name:           bucket,
		Prefix:         prefix,
		Delimiter:      delimiter,
		MaxKeys:        maxKeys,
		IsTruncated:    result.IsTruncated,
		Contents:       contents,
		CommonPrefixes: cps,
	}

	writeXMLResponse(w, http.StatusOK, resp)
}

func (h *Handler) handleListObjectsV2(w http.ResponseWriter, r *http.Request, bucket string) {
	prefix, delimiter, maxKeys, result, ok := h.listBucketObjects(w, r, bucket)
	if !ok {
		return
	}

	type xmlContent struct {
		Key          string `xml:"Key"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag"`
		Size         int64  `xml:"Size"`
		StorageClass string `xml:"StorageClass"`
	}
	type xmlCommonPrefix struct {
		Prefix string `xml:"Prefix"`
	}
	type xmlListBucketV2 struct {
		XMLName        xml.Name          `xml:"ListBucketResult"`
		Xmlns          string            `xml:"xmlns,attr"`
		Name           string            `xml:"Name"`
		Prefix         string            `xml:"Prefix"`
		Delimiter      string            `xml:"Delimiter,omitempty"`
		MaxKeys        int               `xml:"MaxKeys"`
		KeyCount       int               `xml:"KeyCount"`
		IsTruncated    bool              `xml:"IsTruncated"`
		Contents       []xmlContent      `xml:"Contents"`
		CommonPrefixes []xmlCommonPrefix `xml:"CommonPrefixes,omitempty"`
	}

	var contents []xmlContent
	for _, o := range result.Objects {
		contents = append(contents, xmlContent{
			Key:          o.Key,
			LastModified: o.LastModified.UTC().Format(time.RFC3339),
			ETag:         fmt.Sprintf("\"%s\"", o.ETag),
			Size:         o.Size,
			StorageClass: "STANDARD",
		})
	}

	var cps []xmlCommonPrefix
	for _, cp := range result.CommonPrefixes {
		cps = append(cps, xmlCommonPrefix{Prefix: cp})
	}

	resp := xmlListBucketV2{
		Xmlns:          "http://s3.amazonaws.com/doc/2006-03-01/",
		Name:           bucket,
		Prefix:         prefix,
		Delimiter:      delimiter,
		MaxKeys:        maxKeys,
		KeyCount:       len(contents) + len(cps),
		IsTruncated:    result.IsTruncated,
		Contents:       contents,
		CommonPrefixes: cps,
	}

	writeXMLResponse(w, http.StatusOK, resp)
}

func (h *Handler) listBucketObjects(w http.ResponseWriter, r *http.Request, bucket string) (prefix, delimiter string, maxKeys int, result *storage.ListResult, ok bool) {
	q := r.URL.Query()
	prefix = q.Get("prefix")
	delimiter = q.Get("delimiter")
	maxKeys = 1000
	if maxKeysStr := q.Get("max-keys"); maxKeysStr != "" {
		mk, err := strconv.Atoi(maxKeysStr)
		if err != nil || mk < 0 {
			writeErrorResponse(w, http.StatusBadRequest, "InvalidArgument", "Argument max-keys must be a non-negative integer")
			return "", "", 0, nil, false
		}
		maxKeys = mk
	}

	if maxKeys == 0 {
		if _, err := h.store.HeadBucket(bucket); err != nil {
			writeStorageError(w, r, err)
			return "", "", 0, nil, false
		}
		return prefix, delimiter, 0, &storage.ListResult{}, true
	}

	result, err := h.store.ListObjects(bucket, storage.ListOptions{
		Prefix:    prefix,
		Delimiter: delimiter,
		MaxKeys:   maxKeys,
	})
	if err != nil {
		writeStorageError(w, r, err)
		return "", "", 0, nil, false
	}

	return prefix, delimiter, maxKeys, result, true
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
	if account != nil && !account.CanWrite() {
		writeErrorResponse(w, http.StatusForbidden, "AccessDenied", "Write access denied")
		return
	}

	if err := h.store.EnsureBucket(bucket); err != nil {
		writeStorageError(w, r, err)
		return
	}
	w.Header().Set("Location", "/"+bucket)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleGetObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	reader, info, err := h.store.GetObject(bucket, key)
	if err != nil {
		writeStorageError(w, r, err)
		return
	}
	defer func() { _ = reader.Close() }()

	w.Header().Set("Content-Type", info.ContentType)
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size, 10))
	w.Header().Set("ETag", fmt.Sprintf("\"%s\"", info.ETag))
	w.Header().Set("Last-Modified", info.LastModified.UTC().Format(http.TimeFormat))
	w.WriteHeader(http.StatusOK)

	if _, err := io.Copy(w, reader); err != nil {
		log.Printf("Error streaming object %s/%s: %v", bucket, key, err)
	}
}

func (h *Handler) handlePutObject(w http.ResponseWriter, r *http.Request, account *auth.Account, bucket, key string) {
	if account != nil && !account.CanWrite() {
		writeErrorResponse(w, http.StatusForbidden, "AccessDenied", "Write access denied")
		return
	}

	// Decode aws-chunked bodies (used by the AWS CLI and SDKs when sending
	// checksums) and validate any declared checksums before storing.
	body := newPayloadReader(r)
	info, err := h.store.PutObject(bucket, key, body)
	if err != nil {
		switch {
		case errors.Is(err, ErrBadDigest):
			writeErrorResponse(w, http.StatusBadRequest, "BadDigest", err.Error())
		case errors.Is(err, ErrIncompleteBody):
			writeErrorResponse(w, http.StatusBadRequest, "IncompleteBody", err.Error())
		case errors.Is(err, storage.ErrInvalidBucket),
			errors.Is(err, storage.ErrInvalidKey),
			errors.Is(err, storage.ErrBucketNotFound):
			writeStorageError(w, r, err)
		default:
			log.Printf("Error storing object %s/%s: %v", bucket, key, err)
			writeErrorResponse(w, http.StatusInternalServerError, "InternalError", err.Error())
		}
		return
	}

	if algo, sum := body.ChecksumHeader(); algo != "" {
		w.Header().Set("X-Amz-Checksum-"+algo, sum)
	}
	w.Header().Set("ETag", fmt.Sprintf("\"%s\"", info.ETag))
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleDeleteObject(w http.ResponseWriter, r *http.Request, account *auth.Account, bucket, key string) {
	if account != nil && !account.CanWrite() {
		writeErrorResponse(w, http.StatusForbidden, "AccessDenied", "Write access denied")
		return
	}

	if err := h.store.DeleteObject(bucket, key); err != nil {
		writeStorageError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleDeleteObjects(w http.ResponseWriter, r *http.Request, account *auth.Account, bucket string) {
	if account != nil && !account.CanWrite() {
		writeErrorResponse(w, http.StatusForbidden, "AccessDenied", "Write access denied")
		return
	}

	if _, err := h.store.HeadBucket(bucket); err != nil {
		writeStorageError(w, r, err)
		return
	}

	type deleteObject struct {
		Key string `xml:"Key"`
	}
	malformedXML := func() {
		writeErrorResponse(w, http.StatusBadRequest, "MalformedXML", "The XML you provided was not well-formed or did not validate against our published schema")
	}
	var objects []deleteObject
	quiet := false
	decoder := xml.NewDecoder(r.Body)
	var root xml.StartElement
	for {
		token, err := decoder.Token()
		if err != nil {
			malformedXML()
			return
		}
		if start, ok := token.(xml.StartElement); ok {
			root = start
			break
		}
	}
	if root.Name.Local != "Delete" {
		malformedXML()
		return
	}

parse:
	for {
		token, err := decoder.Token()
		if err != nil {
			malformedXML()
			return
		}
		switch token := token.(type) {
		case xml.StartElement:
			switch token.Name.Local {
			case "Object":
				if len(objects) >= 1000 {
					writeErrorResponse(w, http.StatusBadRequest, "InvalidRequest", "You can't delete more than 1000 objects in a single request")
					return
				}
				var object deleteObject
				if err := decoder.DecodeElement(&object, &token); err != nil {
					malformedXML()
					return
				}
				if object.Key == "" {
					malformedXML()
					return
				}
				objects = append(objects, object)
			case "Quiet":
				if err := decoder.DecodeElement(&quiet, &token); err != nil {
					malformedXML()
					return
				}
			default:
				if err := decoder.Skip(); err != nil {
					malformedXML()
					return
				}
			}
		case xml.EndElement:
			if token.Name == root.Name {
				break parse
			}
		}
	}
	if len(objects) == 0 {
		malformedXML()
		return
	}

	type deletedObject struct {
		Key string `xml:"Key"`
	}
	type deleteError struct {
		Key     string `xml:"Key"`
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	var response struct {
		XMLName xml.Name        `xml:"DeleteResult"`
		Xmlns   string          `xml:"xmlns,attr"`
		Deleted []deletedObject `xml:"Deleted,omitempty"`
		Errors  []deleteError   `xml:"Error,omitempty"`
	}
	response.Xmlns = "http://s3.amazonaws.com/doc/2006-03-01/"

	for _, object := range objects {
		if err := h.store.DeleteObject(bucket, object.Key); err != nil {
			code, msg := "InternalError", err.Error()
			if errors.Is(err, storage.ErrInvalidKey) {
				code, msg = "InvalidArgument", "The object key is not valid"
			}
			response.Errors = append(response.Errors, deleteError{Key: object.Key, Code: code, Message: msg})
		} else if !quiet {
			response.Deleted = append(response.Deleted, deletedObject(object))
		}
	}

	writeXMLResponse(w, http.StatusOK, response)
}

func (h *Handler) handleHeadObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	info, err := h.store.HeadObject(bucket, key)
	if err != nil {
		writeStorageError(w, r, err)
		return
	}

	w.Header().Set("Content-Type", info.ContentType)
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size, 10))
	w.Header().Set("ETag", fmt.Sprintf("\"%s\"", info.ETag))
	w.Header().Set("Last-Modified", info.LastModified.UTC().Format(http.TimeFormat))
	w.WriteHeader(http.StatusOK)
}

func writeStorageError(w http.ResponseWriter, r *http.Request, err error) {
	status, code, msg := mapStorageError(err)
	if r.Method == http.MethodHead {
		w.WriteHeader(status)
		return
	}
	writeErrorResponse(w, status, code, msg)
}

func mapStorageError(err error) (status int, code, message string) {
	switch {
	case errors.Is(err, storage.ErrInvalidBucket):
		return http.StatusBadRequest, "InvalidBucketName", "The specified bucket is not valid"
	case errors.Is(err, storage.ErrInvalidKey):
		return http.StatusBadRequest, "InvalidArgument", "The specified key is not valid"
	case errors.Is(err, storage.ErrBucketNotFound):
		return http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist"
	case errors.Is(err, storage.ErrObjectNotFound):
		return http.StatusNotFound, "NoSuchKey", "The specified key does not exist"
	default:
		return http.StatusInternalServerError, "InternalError", err.Error()
	}
}

type xmlOwner struct {
	ID          string `xml:"ID"`
	DisplayName string `xml:"DisplayName"`
}

type xmlErrorResponse struct {
	XMLName xml.Name `xml:"Error"`
	Code    string   `xml:"Code"`
	Message string   `xml:"Message"`
}

func writeXMLResponse(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	w.Write([]byte(xml.Header))
	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")
	enc.Encode(v)
}

func writeErrorResponse(w http.ResponseWriter, status int, code, message string) {
	writeXMLResponse(w, status, xmlErrorResponse{Code: code, Message: message})
}
