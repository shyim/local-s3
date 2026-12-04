package s3

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shyim/local-s3/internal/auth"
	"github.com/shyim/local-s3/internal/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandlerMultipartChunkedPartAndErrors(t *testing.T) {
	store := newTestStore(t)
	require.NoError(t, store.EnsureBucket("test-bucket"))
	h := NewHandler(store, nil)

	// Create multipart upload
	createResp := httptest.NewRecorder()
	h.ServeHTTP(createResp, httptest.NewRequest(http.MethodPost, "/test-bucket/chunked.txt?uploads", nil))
	require.Equal(t, http.StatusOK, createResp.Code)
	body := createResp.Body.String()
	start := strings.Index(body, "<UploadId>") + len("<UploadId>")
	end := strings.Index(body, "</UploadId>")
	require.Greater(t, end, start)
	uploadID := body[start:end]

	// UploadPart using aws-chunked + CRC64NVME trailer (matching AWS CLI behavior)
	partContent := "hi\n"
	checksum := crc64NVMeBase64(t, partContent)
	chunked := awsChunkedBody([]string{partContent}, "x-amz-checksum-crc64nvme:"+checksum)
	upReq := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/test-bucket/chunked.txt?partNumber=1&uploadId=%s", uploadID), strings.NewReader(chunked))
	upReq.Header.Set("Content-Encoding", "aws-chunked")
	upReq.Header.Set("X-Amz-Decoded-Content-Length", "3")
	upReq.Header.Set("X-Amz-Trailer", "x-amz-checksum-crc64nvme")
	upResp := httptest.NewRecorder()
	h.ServeHTTP(upResp, upReq)
	require.Equal(t, http.StatusOK, upResp.Code, "body: %s", upResp.Body.String())
	assert.Equal(t, checksum, upResp.Header().Get("X-Amz-Checksum-Crc64nvme"))
	etag1 := upResp.Header().Get("ETag")
	require.NotEmpty(t, etag1)

	// Bad checksum on UploadPart returns 400 BadDigest
	badChunked := awsChunkedBody([]string{partContent}, "x-amz-checksum-crc64nvme:Ym9ndXMh")
	badReq := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/test-bucket/chunked.txt?partNumber=2&uploadId=%s", uploadID), strings.NewReader(badChunked))
	badReq.Header.Set("Content-Encoding", "aws-chunked")
	badReq.Header.Set("X-Amz-Decoded-Content-Length", "3")
	badReq.Header.Set("X-Amz-Trailer", "x-amz-checksum-crc64nvme")
	badResp := httptest.NewRecorder()
	h.ServeHTTP(badResp, badReq)
	assert.Equal(t, http.StatusBadRequest, badResp.Code)
	assert.Contains(t, badResp.Body.String(), "<Code>BadDigest</Code>")

	// Invalid partNumber query parameter returns 400 InvalidArgument
	badPartNum := httptest.NewRecorder()
	h.ServeHTTP(badPartNum, httptest.NewRequest(http.MethodPut, fmt.Sprintf("/test-bucket/chunked.txt?partNumber=abc&uploadId=%s", uploadID), strings.NewReader("x")))
	assert.Equal(t, http.StatusBadRequest, badPartNum.Code)
	assert.Contains(t, badPartNum.Body.String(), "<Code>InvalidArgument</Code>")

	// Malformed CompleteMultipartUpload XML returns 400 MalformedXML
	malformed := httptest.NewRecorder()
	h.ServeHTTP(malformed, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/test-bucket/chunked.txt?uploadId=%s", uploadID), strings.NewReader(`<Wrong/>`)))
	assert.Equal(t, http.StatusBadRequest, malformed.Code)
	assert.Contains(t, malformed.Body.String(), "<Code>MalformedXML</Code>")

	// Complete with valid XML (including extra SDK checksum element inside <Part>)
	completeXML := fmt.Sprintf(`<CompleteMultipartUpload xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Part><PartNumber>1</PartNumber><ETag>%s</ETag><ChecksumCRC64NVME>%s</ChecksumCRC64NVME></Part></CompleteMultipartUpload>`, etag1, checksum)
	compResp := httptest.NewRecorder()
	h.ServeHTTP(compResp, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/test-bucket/chunked.txt?uploadId=%s", uploadID), strings.NewReader(completeXML)))
	require.Equal(t, http.StatusOK, compResp.Code, "body: %s", compResp.Body.String())
	assert.Contains(t, compResp.Body.String(), "<CompleteMultipartUploadResult")

	// Downloaded object must be the exact decoded bytes ("hi\n")
	getResp := httptest.NewRecorder()
	h.ServeHTTP(getResp, httptest.NewRequest(http.MethodGet, "/test-bucket/chunked.txt", nil))
	require.Equal(t, http.StatusOK, getResp.Code)
	assert.Equal(t, partContent, getResp.Body.String())
}

func TestHandlerMultipartReadOnlyBlocked(t *testing.T) {
	store := newTestStore(t)
	require.NoError(t, store.EnsureBucket("test-bucket"))
	h := NewHandler(store, nil)
	ro := &auth.Account{Name: "reader", ReadOnly: true}

	t.Run("CreateMultipartUpload", func(t *testing.T) {
		resp := httptest.NewRecorder()
		h.handleCreateMultipartUpload(resp, httptest.NewRequest(http.MethodPost, "/test-bucket/a?uploads", nil), ro, "test-bucket", "a")
		assert.Equal(t, http.StatusForbidden, resp.Code)
	})
	t.Run("UploadPart", func(t *testing.T) {
		resp := httptest.NewRecorder()
		h.handleUploadPart(resp, httptest.NewRequest(http.MethodPut, "/test-bucket/a?partNumber=1&uploadId=id", nil), ro, "test-bucket", "a", "id")
		assert.Equal(t, http.StatusForbidden, resp.Code)
	})
	t.Run("CompleteMultipartUpload", func(t *testing.T) {
		resp := httptest.NewRecorder()
		h.handleCompleteMultipartUpload(resp, httptest.NewRequest(http.MethodPost, "/test-bucket/a?uploadId=id", nil), ro, "test-bucket", "a", "id")
		assert.Equal(t, http.StatusForbidden, resp.Code)
	})
	t.Run("AbortMultipartUpload", func(t *testing.T) {
		resp := httptest.NewRecorder()
		h.handleAbortMultipartUpload(resp, httptest.NewRequest(http.MethodDelete, "/test-bucket/a?uploadId=id", nil), ro, "test-bucket", "a", "id")
		assert.Equal(t, http.StatusForbidden, resp.Code)
	})
}

func TestParseCompleteMultipartRequest(t *testing.T) {
	parts, err := parseCompleteMultipartRequest(strings.NewReader(`<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>"abc"</ETag></Part><Ignored/></CompleteMultipartUpload>`))
	require.NoError(t, err)
	assert.Equal(t, []storage.CompletedPart{{PartNumber: 1, ETag: `"abc"`}}, parts)

	for _, bad := range []string{
		"",
		"<CompleteMultipartUpload/>",
		"<CompleteMultipartUpload><Part><PartNumber>0</PartNumber><ETag>a</ETag></Part></CompleteMultipartUpload>",
		"<CompleteMultipartUpload><Part><PartNumber>1</PartNumber></Part></CompleteMultipartUpload>",
		"<Other/>",
	} {
		_, err := parseCompleteMultipartRequest(strings.NewReader(bad))
		assert.ErrorIs(t, err, errMalformedXML, "bad=%q", bad)
	}
}
