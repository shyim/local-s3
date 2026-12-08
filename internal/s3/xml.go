package s3

import (
	"bytes"
	"encoding/xml"
	"errors"
	"log/slog"
	"net/http"

	"github.com/shyim/local-s3/internal/storage"
)

const s3XMLNS = "http://s3.amazonaws.com/doc/2006-03-01/"

var defaultOwner = xmlOwner{
	ID:          "local-s3",
	DisplayName: "Local S3",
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

type xmlBucket struct {
	Name         string `xml:"Name"`
	CreationDate string `xml:"CreationDate"`
}

type xmlListBucketsResult struct {
	XMLName xml.Name    `xml:"ListAllMyBucketsResult"`
	Xmlns   string      `xml:"xmlns,attr"`
	Owner   xmlOwner    `xml:"Owner"`
	Buckets []xmlBucket `xml:"Buckets>Bucket"`
}

type xmlObjectContent struct {
	Key          string    `xml:"Key"`
	LastModified string    `xml:"LastModified"`
	ETag         string    `xml:"ETag"`
	Size         int64     `xml:"Size"`
	StorageClass string    `xml:"StorageClass"`
	Owner        *xmlOwner `xml:"Owner,omitempty"`
}

type xmlCommonPrefix struct {
	Prefix string `xml:"Prefix"`
}

type xmlListBucketResult struct {
	XMLName               xml.Name           `xml:"ListBucketResult"`
	Xmlns                 string             `xml:"xmlns,attr"`
	Name                  string             `xml:"Name"`
	Prefix                string             `xml:"Prefix"`
	Delimiter             string             `xml:"Delimiter,omitempty"`
	Marker                *string            `xml:"Marker,omitempty"`
	NextMarker            string             `xml:"NextMarker,omitempty"`
	StartAfter            string             `xml:"StartAfter,omitempty"`
	ContinuationToken     string             `xml:"ContinuationToken,omitempty"`
	NextContinuationToken string             `xml:"NextContinuationToken,omitempty"`
	MaxKeys               int                `xml:"MaxKeys"`
	KeyCount              *int               `xml:"KeyCount,omitempty"`
	IsTruncated           bool               `xml:"IsTruncated"`
	Contents              []xmlObjectContent `xml:"Contents"`
	CommonPrefixes        []xmlCommonPrefix  `xml:"CommonPrefixes,omitempty"`
}

type xmlDeletedObject struct {
	Key string `xml:"Key"`
}

type xmlDeleteError struct {
	Key     string `xml:"Key"`
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

type xmlDeleteResult struct {
	XMLName xml.Name           `xml:"DeleteResult"`
	Xmlns   string             `xml:"xmlns,attr"`
	Deleted []xmlDeletedObject `xml:"Deleted,omitempty"`
	Errors  []xmlDeleteError   `xml:"Error,omitempty"`
}

type xmlCopyObjectResult struct {
	XMLName      xml.Name `xml:"CopyObjectResult"`
	Xmlns        string   `xml:"xmlns,attr"`
	ETag         string   `xml:"ETag"`
	LastModified string   `xml:"LastModified"`
}

type xmlInitiateMultipartUploadResult struct {
	XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
	Xmlns    string   `xml:"xmlns,attr"`
	Bucket   string   `xml:"Bucket"`
	Key      string   `xml:"Key"`
	UploadID string   `xml:"UploadId"`
}

type xmlCompleteMultipartUploadResult struct {
	XMLName  xml.Name `xml:"CompleteMultipartUploadResult"`
	Xmlns    string   `xml:"xmlns,attr"`
	Location string   `xml:"Location"`
	Bucket   string   `xml:"Bucket"`
	Key      string   `xml:"Key"`
	ETag     string   `xml:"ETag"`
}

type xmlPart struct {
	PartNumber   int    `xml:"PartNumber"`
	LastModified string `xml:"LastModified"`
	ETag         string `xml:"ETag"`
	Size         int64  `xml:"Size"`
}

type xmlListPartsResult struct {
	XMLName              xml.Name  `xml:"ListPartsResult"`
	Xmlns                string    `xml:"xmlns,attr"`
	Bucket               string    `xml:"Bucket"`
	Key                  string    `xml:"Key"`
	UploadID             string    `xml:"UploadId"`
	StorageClass         string    `xml:"StorageClass"`
	PartNumberMarker     int       `xml:"PartNumberMarker"`
	NextPartNumberMarker int       `xml:"NextPartNumberMarker"`
	MaxParts             int       `xml:"MaxParts"`
	IsTruncated          bool      `xml:"IsTruncated"`
	Parts                []xmlPart `xml:"Part"`
}

type xmlMultipartUpload struct {
	Key          string   `xml:"Key"`
	UploadID     string   `xml:"UploadId"`
	Initiator    xmlOwner `xml:"Initiator"`
	Owner        xmlOwner `xml:"Owner"`
	StorageClass string   `xml:"StorageClass"`
	Initiated    string   `xml:"Initiated"`
}

type xmlListMultipartUploadsResult struct {
	XMLName            xml.Name             `xml:"ListMultipartUploadsResult"`
	Xmlns              string               `xml:"xmlns,attr"`
	Bucket             string               `xml:"Bucket"`
	KeyMarker          string               `xml:"KeyMarker"`
	UploadIDMarker     string               `xml:"UploadIdMarker"`
	NextKeyMarker      string               `xml:"NextKeyMarker,omitempty"`
	NextUploadIDMarker string               `xml:"NextUploadIdMarker,omitempty"`
	Prefix             string               `xml:"Prefix"`
	Delimiter          string               `xml:"Delimiter,omitempty"`
	MaxUploads         int                  `xml:"MaxUploads"`
	IsTruncated        bool                 `xml:"IsTruncated"`
	Uploads            []xmlMultipartUpload `xml:"Upload"`
	CommonPrefixes     []xmlCommonPrefix    `xml:"CommonPrefixes,omitempty"`
}

type xmlCopyPartResult struct {
	XMLName      xml.Name `xml:"CopyPartResult"`
	Xmlns        string   `xml:"xmlns,attr"`
	ETag         string   `xml:"ETag"`
	LastModified string   `xml:"LastModified"`
}

func writeXMLResponse(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	enc := xml.NewEncoder(&buf)
	enc.Indent("", "  ")
	if err := enc.Encode(v); err != nil {
		slog.Error("failed to encode XML response", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	if _, err := w.Write(buf.Bytes()); err != nil {
		slog.Error("failed to write XML response", "error", err)
	}
}

func writeError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	if r.Method == http.MethodHead {
		w.WriteHeader(status)
		return
	}
	writeXMLResponse(w, status, xmlErrorResponse{Code: code, Message: message})
}

func writeStorageError(w http.ResponseWriter, r *http.Request, err error) {
	status, code, msg := mapStorageError(err)
	writeError(w, r, status, code, msg)
}

func mapStorageError(err error) (status int, code, message string) {
	switch {
	case errors.Is(err, storage.ErrInvalidBucket):
		return http.StatusBadRequest, "InvalidBucketName", "The specified bucket is not valid"
	case errors.Is(err, storage.ErrInvalidKey):
		return http.StatusBadRequest, "InvalidArgument", "The specified key is not valid"
	case errors.Is(err, storage.ErrBucketNotFound):
		return http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist"
	case errors.Is(err, storage.ErrBucketNotEmpty):
		return http.StatusConflict, "BucketNotEmpty", "The bucket you tried to delete is not empty"
	case errors.Is(err, storage.ErrObjectNotFound):
		return http.StatusNotFound, "NoSuchKey", "The specified key does not exist"
	case errors.Is(err, storage.ErrUploadNotFound):
		return http.StatusNotFound, "NoSuchUpload", "The specified upload does not exist"
	case errors.Is(err, storage.ErrInvalidPartNumber):
		return http.StatusBadRequest, "InvalidArgument", "Part number must be an integer between 1 and 10000, inclusive"
	case errors.Is(err, storage.ErrInvalidPart):
		return http.StatusBadRequest, "InvalidPart", "One or more of the specified parts could not be found or did not match the ETag"
	case errors.Is(err, storage.ErrInvalidPartOrder):
		return http.StatusBadRequest, "InvalidPartOrder", "The list of parts was not in ascending order"
	default:
		return http.StatusInternalServerError, "InternalError", err.Error()
	}
}
