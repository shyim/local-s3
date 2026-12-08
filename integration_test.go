package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/shyim/local-s3/internal/auth"
	s3handler "github.com/shyim/local-s3/internal/s3"
	"github.com/shyim/local-s3/internal/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testAccessKey = "testaccesskey"
	testSecretKey = "testsecretkey"
)

func setupTestServerWithAccount(t *testing.T, account auth.Account, buckets ...string) *s3.Client {
	t.Helper()

	store, err := storage.New(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, store.Close())
	})

	for _, b := range buckets {
		require.NoError(t, store.EnsureBucket(b))
	}

	srv := httptest.NewServer(newMux(store, []auth.Account{account}))
	t.Cleanup(srv.Close)

	cfg, err := config.LoadDefaultConfig(t.Context(),
		config.WithRegion("us-east-1"),
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(account.AccessKeyID, account.SecretAccessKey, "")),
	)
	require.NoError(t, err)

	return s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(srv.URL)
		o.UsePathStyle = true
	})
}

func setupTestServer(t *testing.T) *s3.Client {
	t.Helper()
	return setupTestServerWithAccount(t, auth.Account{
		Name:            "test",
		AccessKeyID:     testAccessKey,
		SecretAccessKey: testSecretKey,
	})
}

func setupHandlerTest(t *testing.T, buckets ...string) (*s3handler.Handler, *storage.Storage, string) {
	t.Helper()

	dataDir := t.TempDir()
	store, err := storage.New(dataDir)
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, store.Close())
	})

	for _, b := range buckets {
		require.NoError(t, store.EnsureBucket(b))
	}

	return s3handler.NewHandler(store, nil), store, dataDir
}

func assertAPIErrorCode(t *testing.T, err error, code string) {
	t.Helper()

	require.Error(t, err)

	var apiErr smithy.APIError
	require.True(t, errors.As(err, &apiErr), "expected smithy API error, got %T", err)
	assert.Equal(t, code, apiErr.ErrorCode())
}

func TestCreateBucket(t *testing.T) {
	client := setupTestServer(t)
	ctx := t.Context()

	_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{
		Bucket: aws.String("test-bucket"),
	})
	require.NoError(t, err)

	result, err := client.ListBuckets(ctx, &s3.ListBucketsInput{})
	require.NoError(t, err)

	require.Len(t, result.Buckets, 1)
	assert.Equal(t, "test-bucket", *result.Buckets[0].Name)
}

func TestHeadBucket(t *testing.T) {
	client := setupTestServer(t)
	ctx := t.Context()

	_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{
		Bucket: aws.String("test-bucket"),
	})
	require.NoError(t, err)

	_, err = client.HeadBucket(ctx, &s3.HeadBucketInput{
		Bucket: aws.String("test-bucket"),
	})
	require.NoError(t, err)

	_, err = client.HeadBucket(ctx, &s3.HeadBucketInput{
		Bucket: aws.String("nonexistent"),
	})
	assert.Error(t, err)
}

func TestPutGetObject(t *testing.T) {
	client := setupTestServer(t)
	ctx := t.Context()

	_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{
		Bucket: aws.String("test-bucket"),
	})
	require.NoError(t, err)

	content := []byte("hello world")

	_, err = client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String("test.txt"),
		Body:   bytes.NewReader(content),
	})
	require.NoError(t, err)

	result, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String("test.txt"),
	})
	require.NoError(t, err)
	defer func() { _ = result.Body.Close() }()

	body, err := io.ReadAll(result.Body)
	require.NoError(t, err)

	assert.Equal(t, content, body)
}

// TestPutObjectAwsChunkedUpload reproduces the GitHub issue where the AWS CLI
// (which sends uploads as aws-chunked with a checksum trailer) produced files
// containing the raw chunk framing. The stored object must contain exactly the
// uploaded bytes.
func TestPutObjectAwsChunkedUpload(t *testing.T) {
	handler, _, _ := setupHandlerTest(t, "test-bucket")

	content := "hi\n"               // echo "hi" > test.txt
	const checksum = "JYwwIoi0PuE=" // CRC64NVME from issue #9

	// Build the aws-chunked body the way the AWS CLI does:
	// <hex-len>\r\n<data>\r\n0\r\n<checksum trailer>\r\n\r\n
	var body strings.Builder
	fmt.Fprintf(&body, "%x\r\n%s\r\n", len(content), content)
	body.WriteString("0\r\n")
	body.WriteString("x-amz-checksum-crc64nvme:" + checksum + "\r\n")
	body.WriteString("\r\n")

	req := httptest.NewRequest(http.MethodPut, "/test-bucket/test.txt", strings.NewReader(body.String()))
	req.Header.Set("Content-Encoding", "aws-chunked")
	req.Header.Set("X-Amz-Content-Sha256", "STREAMING-UNSIGNED-PAYLOAD-TRAILER")
	req.Header.Set("X-Amz-Decoded-Content-Length", strconv.Itoa(len(content)))
	req.Header.Set("X-Amz-Trailer", "x-amz-checksum-crc64nvme")

	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	require.Equal(t, http.StatusOK, resp.Code, "response: %s", resp.Body.String())
	assert.Equal(t, checksum, resp.Header().Get("X-Amz-Checksum-Crc64nvme"))

	// The downloaded object must be exactly "hi\n" — no chunk framing, no trailer.
	getResp := httptest.NewRecorder()
	handler.ServeHTTP(getResp, httptest.NewRequest(http.MethodGet, "/test-bucket/test.txt", nil))
	require.Equal(t, http.StatusOK, getResp.Code)
	assert.Equal(t, content, getResp.Body.String())
	assert.Equal(t, strconv.Itoa(len(content)), getResp.Header().Get("Content-Length"))
}

func TestPutObjectAwsChunkedMultiChunk(t *testing.T) {
	handler, _, _ := setupHandlerTest(t, "test-bucket")

	chunks := []string{"hello", " ", "wor", "ld!"}
	content := strings.Join(chunks, "")
	sum := sha256.Sum256([]byte(content))

	var body strings.Builder
	for _, c := range chunks {
		fmt.Fprintf(&body, "%x\r\n%s\r\n", len(c), c)
	}
	body.WriteString("0\r\nx-amz-checksum-sha256:" + base64.StdEncoding.EncodeToString(sum[:]) + "\r\n\r\n")

	req := httptest.NewRequest(http.MethodPut, "/test-bucket/multi.txt", strings.NewReader(body.String()))
	req.Header.Set("Content-Encoding", "aws-chunked")
	req.Header.Set("X-Amz-Decoded-Content-Length", strconv.Itoa(len(content)))

	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	require.Equal(t, http.StatusOK, resp.Code, "response: %s", resp.Body.String())

	getResp := httptest.NewRecorder()
	handler.ServeHTTP(getResp, httptest.NewRequest(http.MethodGet, "/test-bucket/multi.txt", nil))
	require.Equal(t, http.StatusOK, getResp.Code)
	assert.Equal(t, content, getResp.Body.String())
}

func TestPutObjectAwsChunkedBadChecksum(t *testing.T) {
	handler, store, _ := setupHandlerTest(t, "test-bucket")

	content := "hi\n"
	var body strings.Builder
	fmt.Fprintf(&body, "%x\r\n%s\r\n", len(content), content)
	body.WriteString("0\r\nx-amz-checksum-sha256:" + base64.StdEncoding.EncodeToString([]byte("bogus!!")) + "\r\n\r\n")

	req := httptest.NewRequest(http.MethodPut, "/test-bucket/bad.txt", strings.NewReader(body.String()))
	req.Header.Set("Content-Encoding", "aws-chunked")
	req.Header.Set("X-Amz-Decoded-Content-Length", strconv.Itoa(len(content)))

	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	assert.Equal(t, http.StatusBadRequest, resp.Code)
	assert.Contains(t, resp.Body.String(), "BadDigest")

	// The corrupt object must not have been stored.
	getResp := httptest.NewRecorder()
	handler.ServeHTTP(getResp, httptest.NewRequest(http.MethodGet, "/test-bucket/bad.txt", nil))
	assert.Equal(t, http.StatusNotFound, getResp.Code)

	const original = "original contents"
	_, err := store.PutObject("test-bucket", "bad.txt", strings.NewReader(original))
	require.NoError(t, err)
	resp = httptest.NewRecorder()
	retry := httptest.NewRequest(http.MethodPut, req.URL.Path, strings.NewReader(body.String()))
	retry.Header = req.Header.Clone()
	handler.ServeHTTP(resp, retry)
	require.Equal(t, http.StatusBadRequest, resp.Code)

	getResp = httptest.NewRecorder()
	handler.ServeHTTP(getResp, httptest.NewRequest(http.MethodGet, req.URL.Path, nil))
	require.Equal(t, http.StatusOK, getResp.Code)
	assert.Equal(t, original, getResp.Body.String())
}

func TestPutObjectAwsChunkedRejectsInvalidDeclarations(t *testing.T) {
	handler, _, _ := setupHandlerTest(t, "test-bucket")

	const checksum = "JYwwIoi0PuE="
	const payload = "3\r\nhi\n\r\n0\r\n"
	const checksumName = "x-amz-checksum-crc64nvme"
	for _, tc := range []struct {
		name, length, trailer, checksumHeader, code string
	}{
		{"missing trailer despite checksum header", "3", "", checksum, "BadDigest"},
		{"conflicting header and trailer", "3", checksumName + ":" + checksum + "\r\n", "bogus", "BadDigest"},
		{"conflicting duplicate trailers", "3", checksumName + ":" + checksum + "\r\n" + checksumName + ":bogus\r\n", "", "BadDigest"},
		{"empty length", "", "", "", "IncompleteBody"},
		{"malformed length", "abc", "", "", "IncompleteBody"},
		{"negative length", "-1", "", "", "IncompleteBody"},
		{"overflowing length", "9223372036854775808", "", "", "IncompleteBody"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, "/test-bucket/test.txt", strings.NewReader(payload+tc.trailer+"\r\n"))
			req.Header.Set("Content-Encoding", "aws-chunked")
			req.Header.Set("X-Amz-Decoded-Content-Length", tc.length)
			req.Header.Set("X-Amz-Trailer", checksumName)
			if tc.checksumHeader != "" {
				req.Header.Set(checksumName, tc.checksumHeader)
			}
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, req)
			assert.Equal(t, http.StatusBadRequest, resp.Code)
			assert.Contains(t, resp.Body.String(), "<Code>"+tc.code+"</Code>")
		})
	}
}

func TestGetObjectMissingKey(t *testing.T) {
	client := setupTestServer(t)
	ctx := t.Context()

	_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{
		Bucket: aws.String("test-bucket"),
	})
	require.NoError(t, err)

	_, err = client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String("missing.txt"),
	})
	assertAPIErrorCode(t, err, "NoSuchKey")
}

func TestGetObjectMissingBucket(t *testing.T) {
	client := setupTestServer(t)
	ctx := t.Context()

	_, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String("missing-bucket"),
		Key:    aws.String("test.txt"),
	})
	assertAPIErrorCode(t, err, "NoSuchBucket")
}

func TestHeadObject(t *testing.T) {
	client := setupTestServer(t)
	ctx := t.Context()

	_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{
		Bucket: aws.String("test-bucket"),
	})
	require.NoError(t, err)

	content := []byte("hello")
	_, err = client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String("test.txt"),
		Body:   bytes.NewReader(content),
	})
	require.NoError(t, err)

	head, err := client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String("test.txt"),
	})
	require.NoError(t, err)

	assert.Equal(t, int64(len(content)), *head.ContentLength)
}

func TestDeleteObject(t *testing.T) {
	client := setupTestServer(t)
	ctx := t.Context()

	_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{
		Bucket: aws.String("test-bucket"),
	})
	require.NoError(t, err)

	_, err = client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String("test.txt"),
		Body:   bytes.NewReader([]byte("hello")),
	})
	require.NoError(t, err)

	_, err = client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String("test.txt"),
	})
	require.NoError(t, err)

	_, err = client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String("test.txt"),
	})
	assert.Error(t, err)
}

func TestDeleteObjects(t *testing.T) {
	client := setupTestServer(t)
	ctx := t.Context()

	_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("test-bucket")})
	require.NoError(t, err)

	for _, key := range []string{"first.txt", "second.txt", "keep.txt"} {
		_, err := client.PutObject(ctx, &s3.PutObjectInput{
			Bucket: aws.String("test-bucket"),
			Key:    aws.String(key),
			Body:   bytes.NewReader([]byte("hello")),
		})
		require.NoError(t, err)
	}

	result, err := client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
		Bucket: aws.String("test-bucket"),
		Delete: &types.Delete{Objects: []types.ObjectIdentifier{
			{Key: aws.String("first.txt")},
			{Key: aws.String("second.txt")},
			{Key: aws.String("missing.txt")},
		}},
	})
	require.NoError(t, err)
	require.Len(t, result.Deleted, 3)
	assert.ElementsMatch(t, []string{"first.txt", "second.txt", "missing.txt"}, []string{
		aws.ToString(result.Deleted[0].Key),
		aws.ToString(result.Deleted[1].Key),
		aws.ToString(result.Deleted[2].Key),
	})
	assert.Empty(t, result.Errors)

	for _, key := range []string{"first.txt", "second.txt"} {
		_, err := client.GetObject(ctx, &s3.GetObjectInput{
			Bucket: aws.String("test-bucket"),
			Key:    aws.String(key),
		})
		assert.Error(t, err)
	}
	object, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String("keep.txt"),
	})
	require.NoError(t, err)
	assert.NoError(t, object.Body.Close())
}

func TestDeleteObjectsQuiet(t *testing.T) {
	client := setupTestServer(t)
	ctx := t.Context()

	_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("test-bucket")})
	require.NoError(t, err)
	_, err = client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String("test.txt"),
		Body:   bytes.NewReader([]byte("hello")),
	})
	require.NoError(t, err)

	result, err := client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
		Bucket: aws.String("test-bucket"),
		Delete: &types.Delete{Quiet: aws.Bool(true), Objects: []types.ObjectIdentifier{
			{Key: aws.String("test.txt")},
		}},
	})
	require.NoError(t, err)
	assert.Empty(t, result.Deleted)
	assert.Empty(t, result.Errors)

	_, err = client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String("test.txt"),
	})
	assert.Error(t, err)
}

func TestDeleteObjectsMissingBucket(t *testing.T) {
	client := setupTestServer(t)

	_, err := client.DeleteObjects(t.Context(), &s3.DeleteObjectsInput{
		Bucket: aws.String("missing-bucket"),
		Delete: &types.Delete{Objects: []types.ObjectIdentifier{{Key: aws.String("test.txt")}}},
	})
	assertAPIErrorCode(t, err, "NoSuchBucket")
}

func TestDeleteObjectsRejectsMalformedAndUnsafeKeys(t *testing.T) {
	handler, store, dataDir := setupHandlerTest(t, "test-bucket", "empty-bucket")
	_, err := store.PutObject("test-bucket", "keep.txt", bytes.NewReader([]byte("keep")))
	require.NoError(t, err)
	outsidePath := filepath.Join(dataDir, "outside.txt")
	require.NoError(t, os.WriteFile(outsidePath, []byte("outside"), 0o600))

	tooManyKeys := `<Delete><Object><Key>keep.txt</Key></Object>` +
		strings.Repeat(`<Object><Key>extra.txt</Key></Object>`, 1000) + `</Delete>`
	for _, tc := range []struct {
		path   string
		body   string
		code   string
		status int
	}{
		{"/test-bucket?delete", `<Wrong><Object><Key>keep.txt</Key></Object></Wrong>`, "MalformedXML", http.StatusBadRequest},
		{"/empty-bucket?delete", `<Delete><Object/></Delete>`, "MalformedXML", http.StatusBadRequest},
		{"/test-bucket?delete", `<Delete/>`, "MalformedXML", http.StatusBadRequest},
		{"/test-bucket?delete", tooManyKeys, "InvalidRequest", http.StatusBadRequest},
		{"/test-bucket?delete", `<Delete><Object><Key>../outside.txt</Key></Object></Delete>`, "InvalidArgument", http.StatusOK},
	} {
		request := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)

		assert.Equal(t, tc.status, response.Code)
		assert.Contains(t, response.Body.String(), tc.code)
	}
	_, err = store.HeadObject("test-bucket", "keep.txt")
	assert.NoError(t, err)
	assert.True(t, store.BucketExists("empty-bucket"))
	content, err := os.ReadFile(outsidePath)
	require.NoError(t, err)
	assert.Equal(t, "outside", string(content))
}

func TestListObjectsV2(t *testing.T) {
	client := setupTestServer(t)
	ctx := t.Context()

	_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{
		Bucket: aws.String("test-bucket"),
	})
	require.NoError(t, err)

	files := map[string]string{
		"docs/readme.txt":  "readme",
		"docs/guide.txt":   "guide",
		"images/photo.jpg": "photo",
		"root.txt":         "root",
	}

	for key, content := range files {
		_, err := client.PutObject(ctx, &s3.PutObjectInput{
			Bucket: aws.String("test-bucket"),
			Key:    aws.String(key),
			Body:   bytes.NewReader([]byte(content)),
		})
		require.NoError(t, err)
	}

	// List all objects
	result, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: aws.String("test-bucket"),
	})
	require.NoError(t, err)
	assert.Equal(t, int32(len(files)), *result.KeyCount)

	// List with delimiter to get "folders"
	result, err = client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket:    aws.String("test-bucket"),
		Delimiter: aws.String("/"),
	})
	require.NoError(t, err)
	assert.Len(t, result.CommonPrefixes, 2)
	require.Len(t, result.Contents, 1)
	assert.Equal(t, "root.txt", *result.Contents[0].Key)

	// List with prefix
	result, err = client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: aws.String("test-bucket"),
		Prefix: aws.String("docs/"),
	})
	require.NoError(t, err)
	assert.Equal(t, int32(2), *result.KeyCount)
}

func TestNestedObjects(t *testing.T) {
	client := setupTestServer(t)
	ctx := t.Context()

	_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{
		Bucket: aws.String("test-bucket"),
	})
	require.NoError(t, err)

	content := []byte("deeply nested content")
	key := "a/b/c/d/deep.txt"

	_, err = client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String(key),
		Body:   bytes.NewReader(content),
	})
	require.NoError(t, err)

	result, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String(key),
	})
	require.NoError(t, err)
	defer func() { _ = result.Body.Close() }()

	body, err := io.ReadAll(result.Body)
	require.NoError(t, err)
	assert.Equal(t, content, body)

	// Delete should clean up empty parent dirs
	_, err = client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String(key),
	})
	require.NoError(t, err)

	list, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: aws.String("test-bucket"),
	})
	require.NoError(t, err)
	assert.Equal(t, int32(0), *list.KeyCount)
}

func TestReadOnlyAccount(t *testing.T) {
	client := setupTestServerWithAccount(t, auth.Account{
		Name:            "readonly",
		AccessKeyID:     "rokey",
		SecretAccessKey: "rosecret",
		ReadOnly:        true,
	}, "test-bucket")

	_, err := client.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String("test.txt"),
		Body:   bytes.NewReader([]byte("hello")),
	})
	assert.Error(t, err)
}

func TestPresignedGetObject(t *testing.T) {
	client := setupTestServer(t)
	ctx := t.Context()

	_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{
		Bucket: aws.String("test-bucket"),
	})
	require.NoError(t, err)

	content := []byte("presigned download content")
	_, err = client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String("presigned-test.txt"),
		Body:   bytes.NewReader(content),
	})
	require.NoError(t, err)

	presignClient := s3.NewPresignClient(client)
	presignResult, err := presignClient.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String("presigned-test.txt"),
	})
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, presignResult.URL, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	assert.Equal(t, http.StatusOK, resp.StatusCode)

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, content, body)
}

func TestPresignedPutObject(t *testing.T) {
	client := setupTestServer(t)
	ctx := t.Context()

	_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{
		Bucket: aws.String("test-bucket"),
	})
	require.NoError(t, err)

	presignClient := s3.NewPresignClient(client)
	presignResult, err := presignClient.PresignPutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String("presigned-upload.txt"),
	})
	require.NoError(t, err)

	content := []byte("presigned upload content")
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, presignResult.URL, bytes.NewReader(content))
	require.NoError(t, err)

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	assert.Equal(t, http.StatusOK, resp.StatusCode)

	result, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String("presigned-upload.txt"),
	})
	require.NoError(t, err)
	defer func() { _ = result.Body.Close() }()

	body, err := io.ReadAll(result.Body)
	require.NoError(t, err)
	assert.Equal(t, content, body)
}

func TestBucketRestriction(t *testing.T) {
	client := setupTestServerWithAccount(t, auth.Account{
		Name:            "restricted",
		AccessKeyID:     "rkey",
		SecretAccessKey: "rsecret",
		Buckets:         []string{"allowed-bucket"},
	}, "allowed-bucket", "forbidden-bucket")

	ctx := t.Context()

	// Allowed bucket should work
	_, err := client.HeadBucket(ctx, &s3.HeadBucketInput{
		Bucket: aws.String("allowed-bucket"),
	})
	require.NoError(t, err)

	// Forbidden bucket should fail
	_, err = client.HeadBucket(ctx, &s3.HeadBucketInput{
		Bucket: aws.String("forbidden-bucket"),
	})
	assert.Error(t, err)

	// ListBuckets should only return allowed bucket
	result, err := client.ListBuckets(ctx, &s3.ListBucketsInput{})
	require.NoError(t, err)

	require.Len(t, result.Buckets, 1)
	assert.Equal(t, "allowed-bucket", *result.Buckets[0].Name)
}

func TestS3StorageHardeningAndListing(t *testing.T) {
	handler, store, dataDir := setupHandlerTest(t, "test-bucket")

	_, err := store.PutObject("test-bucket", "a.txt", strings.NewReader("a"))
	require.NoError(t, err)
	_, err = store.PutObject("test-bucket", "docs/readme.txt", strings.NewReader("readme"))
	require.NoError(t, err)
	_, err = store.PutObject("test-bucket", "z.txt", strings.NewReader("z"))
	require.NoError(t, err)

	outsidePath := filepath.Join(dataDir, "outside.txt")
	require.NoError(t, os.WriteFile(outsidePath, []byte("secret"), 0o600))

	t.Run("rejects invalid bucket names", func(t *testing.T) {
		for _, tc := range []struct {
			method string
			target string
		}{
			{http.MethodPut, "/.uploads"},
			{http.MethodGet, "/.uploads"},
			{http.MethodHead, "/.uploads"},
			{http.MethodGet, "/UPPER/key.txt"},
			{http.MethodPut, "/UPPER/key.txt"},
			{http.MethodDelete, "/UPPER/key.txt"},
		} {
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, httptest.NewRequest(tc.method, tc.target, nil))
			assert.Equal(t, http.StatusBadRequest, resp.Code, "%s %s", tc.method, tc.target)
			if tc.method == http.MethodHead {
				assert.Empty(t, resp.Body.String())
			} else {
				assert.Contains(t, resp.Body.String(), "<Code>InvalidBucketName</Code>")
			}
		}
	})

	t.Run("rejects traversal keys on object operations", func(t *testing.T) {
		for _, tc := range []struct {
			method string
			target string
		}{
			{http.MethodGet, "/test-bucket/../outside.txt"},
			{http.MethodHead, "/test-bucket/../outside.txt"},
			{http.MethodPut, "/test-bucket/../pwn.txt"},
			{http.MethodDelete, "/test-bucket/../outside.txt"},
			{http.MethodGet, "/test-bucket/docs/../../outside.txt"},
		} {
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, httptest.NewRequest(tc.method, tc.target, strings.NewReader("x")))
			assert.Equal(t, http.StatusBadRequest, resp.Code, "%s %s", tc.method, tc.target)
			if tc.method == http.MethodHead {
				assert.Empty(t, resp.Body.String())
			} else {
				assert.Contains(t, resp.Body.String(), "<Code>InvalidArgument</Code>")
			}
		}

		content, err := os.ReadFile(outsidePath)
		require.NoError(t, err)
		assert.Equal(t, "secret", string(content))
		_, err = os.Stat(filepath.Join(dataDir, "pwn.txt"))
		assert.True(t, os.IsNotExist(err))
	})

	t.Run("directory paths behave as missing keys not objects", func(t *testing.T) {
		getResp := httptest.NewRecorder()
		handler.ServeHTTP(getResp, httptest.NewRequest(http.MethodGet, "/test-bucket/docs", nil))
		assert.Equal(t, http.StatusNotFound, getResp.Code)
		assert.Contains(t, getResp.Body.String(), "<Code>NoSuchKey</Code>")

		headResp := httptest.NewRecorder()
		handler.ServeHTTP(headResp, httptest.NewRequest(http.MethodHead, "/test-bucket/docs", nil))
		assert.Equal(t, http.StatusNotFound, headResp.Code)
		assert.Empty(t, headResp.Body.String())

		delResp := httptest.NewRecorder()
		handler.ServeHTTP(delResp, httptest.NewRequest(http.MethodDelete, "/test-bucket/docs", nil))
		assert.Equal(t, http.StatusNoContent, delResp.Code)

		// Underlying file inside docs/ must remain untouched.
		_, err := store.HeadObject("test-bucket", "docs/readme.txt")
		assert.NoError(t, err)
	})

	t.Run("delete object on missing bucket returns NoSuchBucket", func(t *testing.T) {
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, httptest.NewRequest(http.MethodDelete, "/missing-bucket/file.txt", nil))
		assert.Equal(t, http.StatusNotFound, resp.Code)
		assert.Contains(t, resp.Body.String(), "<Code>NoSuchBucket</Code>")
	})

	t.Run("list objects v2 max-keys edge cases", func(t *testing.T) {
		// max-keys=0 returns empty result with IsTruncated=false.
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/test-bucket?list-type=2&max-keys=0", nil))
		require.Equal(t, http.StatusOK, resp.Code)
		assert.Contains(t, resp.Body.String(), "<KeyCount>0</KeyCount>")
		assert.Contains(t, resp.Body.String(), "<IsTruncated>false</IsTruncated>")

		// Invalid/negative max-keys returns 400 InvalidArgument.
		for _, q := range []string{"-1", "abc"} {
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/test-bucket?list-type=2&max-keys="+q, nil))
			assert.Equal(t, http.StatusBadRequest, resp.Code)
			assert.Contains(t, resp.Body.String(), "<Code>InvalidArgument</Code>")
		}

		// Combined objects + common prefixes truncated by max-keys=2 ("a.txt", "docs/").
		resp = httptest.NewRecorder()
		handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/test-bucket?list-type=2&delimiter=/&max-keys=2", nil))
		require.Equal(t, http.StatusOK, resp.Code)
		body := resp.Body.String()
		assert.Contains(t, body, "<KeyCount>2</KeyCount>")
		assert.Contains(t, body, "<IsTruncated>true</IsTruncated>")
		assert.Contains(t, body, "<Key>a.txt</Key>")
		assert.Contains(t, body, "<Prefix>docs/</Prefix>")
		assert.NotContains(t, body, "<Key>z.txt</Key>")
	})
}

func TestSpecialCharObjectKeySigV4(t *testing.T) {
	client := setupTestServer(t)
	ctx := t.Context()

	_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{
		Bucket: aws.String("test-bucket"),
	})
	require.NoError(t, err)

	key := "dir/my file+1 (café) 100%.txt"
	content := []byte("special chars content")

	_, err = client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String(key),
		Body:   bytes.NewReader(content),
	})
	require.NoError(t, err)

	got, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String(key),
	})
	require.NoError(t, err)
	defer func() { _ = got.Body.Close() }()

	body, err := io.ReadAll(got.Body)
	require.NoError(t, err)
	assert.Equal(t, content, body)

	presignClient := s3.NewPresignClient(client)
	presigned, err := presignClient.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String(key),
	})
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, presigned.URL, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	presignedBody, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, content, presignedBody)
}

func TestListObjectsPaginationSDK(t *testing.T) {
	client := setupTestServer(t)
	ctx := t.Context()

	_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{
		Bucket: aws.String("test-bucket"),
	})
	require.NoError(t, err)

	keys := []string{
		"a.txt",
		"docs/1.txt",
		"docs/2.txt",
		"images/1.png",
		"m.txt",
		"z.txt",
	}
	for _, k := range keys {
		_, err := client.PutObject(ctx, &s3.PutObjectInput{
			Bucket: aws.String("test-bucket"),
			Key:    aws.String(k),
			Body:   bytes.NewReader([]byte(k)),
		})
		require.NoError(t, err)
	}

	t.Run("ListObjectsV2Paginator flat with StartAfter", func(t *testing.T) {
		paginator := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{
			Bucket:     aws.String("test-bucket"),
			StartAfter: aws.String("a.txt"),
			MaxKeys:    aws.Int32(2),
		})
		var got []string
		pages := 0
		for paginator.HasMorePages() {
			pages++
			page, err := paginator.NextPage(ctx)
			require.NoError(t, err)
			for _, obj := range page.Contents {
				got = append(got, aws.ToString(obj.Key))
			}
		}
		assert.Equal(t, 3, pages)
		assert.Equal(t, keys[1:], got)
	})

	t.Run("ListObjectsV2Paginator with Delimiter", func(t *testing.T) {
		paginator := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{
			Bucket:    aws.String("test-bucket"),
			Delimiter: aws.String("/"),
			MaxKeys:   aws.Int32(2),
		})
		var gotKeys, gotPrefixes []string
		for paginator.HasMorePages() {
			page, err := paginator.NextPage(ctx)
			require.NoError(t, err)
			for _, obj := range page.Contents {
				gotKeys = append(gotKeys, aws.ToString(obj.Key))
			}
			for _, cp := range page.CommonPrefixes {
				gotPrefixes = append(gotPrefixes, aws.ToString(cp.Prefix))
			}
		}
		assert.Equal(t, []string{"a.txt", "m.txt", "z.txt"}, gotKeys)
		assert.Equal(t, []string{"docs/", "images/"}, gotPrefixes)
	})

	t.Run("ListObjects v1 pagination with Marker and NextMarker", func(t *testing.T) {
		var gotKeys, gotPrefixes []string
		var marker *string
		for {
			page, err := client.ListObjects(ctx, &s3.ListObjectsInput{
				Bucket:    aws.String("test-bucket"),
				Delimiter: aws.String("/"),
				MaxKeys:   aws.Int32(2),
				Marker:    marker,
			})
			require.NoError(t, err)
			for _, obj := range page.Contents {
				gotKeys = append(gotKeys, aws.ToString(obj.Key))
			}
			for _, cp := range page.CommonPrefixes {
				gotPrefixes = append(gotPrefixes, aws.ToString(cp.Prefix))
			}
			if !aws.ToBool(page.IsTruncated) {
				break
			}
			require.NotNil(t, page.NextMarker)
			marker = page.NextMarker
		}
		assert.Equal(t, []string{"a.txt", "m.txt", "z.txt"}, gotKeys)
		assert.Equal(t, []string{"docs/", "images/"}, gotPrefixes)
	})
}

func TestGetObjectRangeAndConditionalsSDK(t *testing.T) {
	client := setupTestServer(t)
	ctx := t.Context()

	_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{
		Bucket: aws.String("test-bucket"),
	})
	require.NoError(t, err)

	putOut, err := client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String("sample.txt"),
		Body:   bytes.NewReader([]byte("0123456789abcdef")),
	})
	require.NoError(t, err)

	// Partial range GET
	rangeOut, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String("sample.txt"),
		Range:  aws.String("bytes=4-9"),
	})
	require.NoError(t, err)
	defer func() { _ = rangeOut.Body.Close() }()
	rangeBody, err := io.ReadAll(rangeOut.Body)
	require.NoError(t, err)
	assert.Equal(t, "456789", string(rangeBody))
	assert.Equal(t, "bytes 4-9/16", aws.ToString(rangeOut.ContentRange))
	assert.Equal(t, int64(6), aws.ToInt64(rangeOut.ContentLength))

	// Unsatisfiable range returns InvalidRange
	_, err = client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String("sample.txt"),
		Range:  aws.String("bytes=100-200"),
	})
	assertAPIErrorCode(t, err, "InvalidRange")

	// IfMatch mismatch returns PreconditionFailed
	_, err = client.GetObject(ctx, &s3.GetObjectInput{
		Bucket:  aws.String("test-bucket"),
		Key:     aws.String("sample.txt"),
		IfMatch: aws.String(`"wrong-etag"`),
	})
	assertAPIErrorCode(t, err, "PreconditionFailed")

	// IfNoneMatch matching returns 304 Not Modified error in SDK
	_, err = client.GetObject(ctx, &s3.GetObjectInput{
		Bucket:      aws.String("test-bucket"),
		Key:         aws.String("sample.txt"),
		IfNoneMatch: putOut.ETag,
	})
	assert.Error(t, err)

	// IfModifiedSince in the future returns 304
	_, err = client.GetObject(ctx, &s3.GetObjectInput{
		Bucket:          aws.String("test-bucket"),
		Key:             aws.String("sample.txt"),
		IfModifiedSince: aws.Time(time.Now().UTC().Add(time.Hour)),
	})
	assert.Error(t, err)
}

func TestDeleteBucketSDK(t *testing.T) {
	client := setupTestServer(t)
	ctx := t.Context()

	_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{
		Bucket: aws.String("temp-bucket"),
	})
	require.NoError(t, err)

	_, err = client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("temp-bucket"),
		Key:    aws.String("dir/file.txt"),
		Body:   bytes.NewReader([]byte("hello")),
	})
	require.NoError(t, err)

	// Deleting a non-empty bucket must return BucketNotEmpty (409).
	_, err = client.DeleteBucket(ctx, &s3.DeleteBucketInput{
		Bucket: aws.String("temp-bucket"),
	})
	assertAPIErrorCode(t, err, "BucketNotEmpty")

	// Empty the bucket, then DeleteBucket succeeds.
	_, err = client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String("temp-bucket"),
		Key:    aws.String("dir/file.txt"),
	})
	require.NoError(t, err)

	_, err = client.DeleteBucket(ctx, &s3.DeleteBucketInput{
		Bucket: aws.String("temp-bucket"),
	})
	require.NoError(t, err)

	// Deleting again returns NoSuchBucket.
	_, err = client.DeleteBucket(ctx, &s3.DeleteBucketInput{
		Bucket: aws.String("temp-bucket"),
	})
	assertAPIErrorCode(t, err, "NoSuchBucket")
}

func TestCopyObjectSDK(t *testing.T) {
	client := setupTestServer(t)
	ctx := t.Context()

	for _, b := range []string{"src-bucket", "dst-bucket"} {
		_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(b)})
		require.NoError(t, err)
	}

	const srcKey = "folder/my file+1 (café).txt"
	content := []byte("copyable payload")
	putOut, err := client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("src-bucket"),
		Key:    aws.String(srcKey),
		Body:   bytes.NewReader(content),
	})
	require.NoError(t, err)

	// Cross-bucket copy with URL-encoded special characters in CopySource.
	copyOut, err := client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket:     aws.String("dst-bucket"),
		Key:        aws.String("copied/dest.txt"),
		CopySource: aws.String("src-bucket/folder/my%20file%2B1%20%28caf%C3%A9%29.txt"),
	})
	require.NoError(t, err)
	require.NotNil(t, copyOut.CopyObjectResult)
	assert.Equal(t, aws.ToString(putOut.ETag), aws.ToString(copyOut.CopyObjectResult.ETag))

	got, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String("dst-bucket"),
		Key:    aws.String("copied/dest.txt"),
	})
	require.NoError(t, err)
	defer func() { _ = got.Body.Close() }()
	gotBody, err := io.ReadAll(got.Body)
	require.NoError(t, err)
	assert.Equal(t, content, gotBody)

	// Self-copy is atomic and preserves content.
	_, err = client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket:            aws.String("dst-bucket"),
		Key:               aws.String("copied/dest.txt"),
		CopySource:        aws.String("dst-bucket/copied/dest.txt"),
		MetadataDirective: types.MetadataDirectiveReplace,
	})
	require.NoError(t, err)

	// CopySourceIfMatch mismatch returns PreconditionFailed.
	_, err = client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket:            aws.String("dst-bucket"),
		Key:               aws.String("should-not-exist.txt"),
		CopySource:        aws.String("dst-bucket/copied/dest.txt"),
		CopySourceIfMatch: aws.String(`"wrong-etag"`),
	})
	assertAPIErrorCode(t, err, "PreconditionFailed")

	// Missing source object returns NoSuchKey.
	_, err = client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket:     aws.String("dst-bucket"),
		Key:        aws.String("other.txt"),
		CopySource: aws.String("src-bucket/missing.txt"),
	})
	assertAPIErrorCode(t, err, "NoSuchKey")

	// Restricted account cannot copy from a forbidden source bucket.
	restrictedClient := setupTestServerWithAccount(t, auth.Account{
		Name:            "restricted",
		AccessKeyID:     "rkey",
		SecretAccessKey: "rsecret",
		Buckets:         []string{"allowed-bucket"},
	}, "allowed-bucket", "forbidden-bucket")
	_, err = restrictedClient.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket:     aws.String("allowed-bucket"),
		Key:        aws.String("stolen.txt"),
		CopySource: aws.String("forbidden-bucket/secret.txt"),
	})
	assertAPIErrorCode(t, err, "AccessDenied")
}

func TestMultipartUploadSDK(t *testing.T) {
	client := setupTestServer(t)
	ctx := t.Context()

	_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{
		Bucket: aws.String("test-bucket"),
	})
	require.NoError(t, err)

	// Initiate multipart upload
	createOut, err := client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String("uploads/archive.bin"),
	})
	require.NoError(t, err)
	uploadID := aws.ToString(createOut.UploadId)
	require.NotEmpty(t, uploadID)

	// Upload 3 parts concurrently
	partPayloads := []string{
		strings.Repeat("A", 1024),
		strings.Repeat("B", 2048),
		strings.Repeat("C", 512),
	}
	completed := make([]types.CompletedPart, len(partPayloads))
	var wg sync.WaitGroup
	for i, payload := range partPayloads {
		wg.Add(1)
		go func(idx int, data string) {
			defer wg.Done()
			partNum := int32(idx + 1)
			upOut, upErr := client.UploadPart(ctx, &s3.UploadPartInput{
				Bucket:     aws.String("test-bucket"),
				Key:        aws.String("uploads/archive.bin"),
				UploadId:   aws.String(uploadID),
				PartNumber: aws.Int32(partNum),
				Body:       strings.NewReader(data),
			})
			require.NoError(t, upErr)
			completed[idx] = types.CompletedPart{
				PartNumber: aws.Int32(partNum),
				ETag:       upOut.ETag,
			}
		}(i, payload)
	}
	wg.Wait()

	// ListParts with pagination (max-parts=2)
	page1, err := client.ListParts(ctx, &s3.ListPartsInput{
		Bucket:   aws.String("test-bucket"),
		Key:      aws.String("uploads/archive.bin"),
		UploadId: aws.String(uploadID),
		MaxParts: aws.Int32(2),
	})
	require.NoError(t, err)
	assert.True(t, aws.ToBool(page1.IsTruncated))
	require.Len(t, page1.Parts, 2)
	assert.Equal(t, int32(1), aws.ToInt32(page1.Parts[0].PartNumber))
	assert.Equal(t, int32(2), aws.ToInt32(page1.Parts[1].PartNumber))

	page2, err := client.ListParts(ctx, &s3.ListPartsInput{
		Bucket:           aws.String("test-bucket"),
		Key:              aws.String("uploads/archive.bin"),
		UploadId:         aws.String(uploadID),
		PartNumberMarker: page1.NextPartNumberMarker,
	})
	require.NoError(t, err)
	assert.False(t, aws.ToBool(page2.IsTruncated))
	require.Len(t, page2.Parts, 1)
	assert.Equal(t, int32(3), aws.ToInt32(page2.Parts[0].PartNumber))

	// InvalidPartOrder fails cleanly without closing the upload
	_, err = client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:   aws.String("test-bucket"),
		Key:      aws.String("uploads/archive.bin"),
		UploadId: aws.String(uploadID),
		MultipartUpload: &types.CompletedMultipartUpload{
			Parts: []types.CompletedPart{completed[1], completed[0]},
		},
	})
	assertAPIErrorCode(t, err, "InvalidPartOrder")

	// Complete multipart upload
	compOut, err := client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:   aws.String("test-bucket"),
		Key:      aws.String("uploads/archive.bin"),
		UploadId: aws.String(uploadID),
		MultipartUpload: &types.CompletedMultipartUpload{
			Parts: completed,
		},
	})
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(strings.Trim(aws.ToString(compOut.ETag), `"`), "-3"))

	// Download and verify exact concatenated payload
	getOut, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String("uploads/archive.bin"),
	})
	require.NoError(t, err)
	defer func() { _ = getOut.Body.Close() }()
	gotBytes, err := io.ReadAll(getOut.Body)
	require.NoError(t, err)
	assert.Equal(t, strings.Join(partPayloads, ""), string(gotBytes))
	assert.Equal(t, aws.ToString(compOut.ETag), aws.ToString(getOut.ETag))

	// AbortMultipartUpload flow and NoSuchUpload check
	aborted, err := client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String("uploads/cancelled.bin"),
	})
	require.NoError(t, err)

	_, err = client.UploadPart(ctx, &s3.UploadPartInput{
		Bucket:     aws.String("test-bucket"),
		Key:        aws.String("uploads/cancelled.bin"),
		UploadId:   aborted.UploadId,
		PartNumber: aws.Int32(1),
		Body:       strings.NewReader("temporary"),
	})
	require.NoError(t, err)

	_, err = client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
		Bucket:   aws.String("test-bucket"),
		Key:      aws.String("uploads/cancelled.bin"),
		UploadId: aborted.UploadId,
	})
	require.NoError(t, err)

	_, err = client.ListParts(ctx, &s3.ListPartsInput{
		Bucket:   aws.String("test-bucket"),
		Key:      aws.String("uploads/cancelled.bin"),
		UploadId: aborted.UploadId,
	})
	assertAPIErrorCode(t, err, "NoSuchUpload")
}

func TestPresignedBrowserCORSFlow(t *testing.T) {
	store, err := storage.New(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	require.NoError(t, store.EnsureBucket("uploads"))

	account := auth.Account{
		Name:            "app",
		AccessKeyID:     testAccessKey,
		SecretAccessKey: testSecretKey,
	}
	srv := httptest.NewServer(newMux(store, []auth.Account{account}, s3handler.WithCORS(s3handler.CORSConfig{
		AllowedOrigins: []string{"http://localhost:*"},
	})))
	t.Cleanup(srv.Close)

	ctx := t.Context()
	cfg, err := config.LoadDefaultConfig(ctx,
		config.WithRegion("us-east-1"),
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(testAccessKey, testSecretKey, "")),
	)
	require.NoError(t, err)
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(srv.URL)
		o.UsePathStyle = true
	})
	presign := s3.NewPresignClient(client)

	putURL, err := presign.PresignPutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("uploads"),
		Key:    aws.String("avatar.txt"),
	})
	require.NoError(t, err)

	const origin = "http://localhost:5173"

	// 1. Browser OPTIONS preflight (unauthenticated)
	preReq, err := http.NewRequestWithContext(ctx, http.MethodOptions, putURL.URL, nil)
	require.NoError(t, err)
	preReq.Header.Set("Origin", origin)
	preReq.Header.Set("Access-Control-Request-Method", http.MethodPut)
	preReq.Header.Set("Access-Control-Request-Headers", "content-type")
	preResp, err := http.DefaultClient.Do(preReq)
	require.NoError(t, err)
	defer func() { _ = preResp.Body.Close() }()
	require.Equal(t, http.StatusNoContent, preResp.StatusCode)
	assert.Equal(t, origin, preResp.Header.Get("Access-Control-Allow-Origin"))
	assert.Equal(t, "content-type", preResp.Header.Get("Access-Control-Allow-Headers"))

	// 2. Browser presigned PUT with Origin
	putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, putURL.URL, strings.NewReader("browser upload"))
	require.NoError(t, err)
	putReq.Header.Set("Origin", origin)
	putReq.Header.Set("Content-Type", "text/plain")
	putResp, err := http.DefaultClient.Do(putReq)
	require.NoError(t, err)
	defer func() { _ = putResp.Body.Close() }()
	require.Equal(t, http.StatusOK, putResp.StatusCode)
	assert.Equal(t, origin, putResp.Header.Get("Access-Control-Allow-Origin"))
	assert.Contains(t, putResp.Header.Get("Access-Control-Expose-Headers"), "ETag")
	assert.NotEmpty(t, putResp.Header.Get("ETag"))

	// 3. Browser presigned GET with Origin
	getURL, err := presign.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String("uploads"),
		Key:    aws.String("avatar.txt"),
	})
	require.NoError(t, err)
	getReq, err := http.NewRequestWithContext(ctx, http.MethodGet, getURL.URL, nil)
	require.NoError(t, err)
	getReq.Header.Set("Origin", origin)
	getResp, err := http.DefaultClient.Do(getReq)
	require.NoError(t, err)
	defer func() { _ = getResp.Body.Close() }()
	require.Equal(t, http.StatusOK, getResp.StatusCode)
	assert.Equal(t, origin, getResp.Header.Get("Access-Control-Allow-Origin"))
	body, err := io.ReadAll(getResp.Body)
	require.NoError(t, err)
	assert.Equal(t, "browser upload", string(body))

	// 4. Web UI must NOT receive S3 CORS headers.
	uiReq, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/_ui", nil)
	require.NoError(t, err)
	uiReq.Header.Set("Origin", origin)
	uiResp, err := http.DefaultClient.Do(uiReq)
	require.NoError(t, err)
	defer func() { _ = uiResp.Body.Close() }()
	require.Equal(t, http.StatusOK, uiResp.StatusCode)
	assert.Empty(t, uiResp.Header.Get("Access-Control-Allow-Origin"))
}

func TestListMultipartUploadsAndUploadPartCopySDK(t *testing.T) {
	client := setupTestServer(t)
	ctx := t.Context()

	for _, b := range []string{"src-bucket", "dst-bucket"} {
		_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(b)})
		require.NoError(t, err)
	}

	// Seed source object for UploadPartCopy
	_, err := client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("src-bucket"),
		Key:    aws.String("origin.bin"),
		Body:   strings.NewReader("0123456789abcdef"),
	})
	require.NoError(t, err)

	// Start multiple multipart uploads (including two on the same key and nested folders)
	u1, err := client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: aws.String("dst-bucket"),
		Key:    aws.String("a.bin"),
	})
	require.NoError(t, err)
	u2, err := client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: aws.String("dst-bucket"),
		Key:    aws.String("a.bin"),
	})
	require.NoError(t, err)
	u3, err := client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: aws.String("dst-bucket"),
		Key:    aws.String("dir/nested.bin"),
	})
	require.NoError(t, err)

	// Paginate ListMultipartUploads with MaxUploads=1 across duplicate keys
	var gotIDs []string
	var keyMarker, uploadIDMarker *string
	for {
		out, err := client.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{
			Bucket:         aws.String("dst-bucket"),
			MaxUploads:     aws.Int32(1),
			KeyMarker:      keyMarker,
			UploadIdMarker: uploadIDMarker,
		})
		require.NoError(t, err)
		for _, up := range out.Uploads {
			gotIDs = append(gotIDs, aws.ToString(up.UploadId))
		}
		if !aws.ToBool(out.IsTruncated) {
			break
		}
		keyMarker = out.NextKeyMarker
		uploadIDMarker = out.NextUploadIdMarker
	}
	assert.ElementsMatch(t, []string{
		aws.ToString(u1.UploadId),
		aws.ToString(u2.UploadId),
		aws.ToString(u3.UploadId),
	}, gotIDs)

	// ListMultipartUploads with Delimiter="/" groups "dir/" as CommonPrefix
	delimOut, err := client.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{
		Bucket:    aws.String("dst-bucket"),
		Delimiter: aws.String("/"),
	})
	require.NoError(t, err)
	assert.Len(t, delimOut.Uploads, 2)
	require.Len(t, delimOut.CommonPrefixes, 1)
	assert.Equal(t, "dir/", aws.ToString(delimOut.CommonPrefixes[0].Prefix))

	// Assemble dst-bucket/a.bin using UploadPartCopy with ranges:
	// part 1 = "abcdef" (bytes 10-15), part 2 = "0123" (bytes 0-3)
	p1, err := client.UploadPartCopy(ctx, &s3.UploadPartCopyInput{
		Bucket:          aws.String("dst-bucket"),
		Key:             aws.String("a.bin"),
		UploadId:        u1.UploadId,
		PartNumber:      aws.Int32(1),
		CopySource:      aws.String("src-bucket/origin.bin"),
		CopySourceRange: aws.String("bytes=10-15"),
	})
	require.NoError(t, err)
	require.NotNil(t, p1.CopyPartResult)

	p2, err := client.UploadPartCopy(ctx, &s3.UploadPartCopyInput{
		Bucket:          aws.String("dst-bucket"),
		Key:             aws.String("a.bin"),
		UploadId:        u1.UploadId,
		PartNumber:      aws.Int32(2),
		CopySource:      aws.String("src-bucket/origin.bin"),
		CopySourceRange: aws.String("bytes=0-3"),
	})
	require.NoError(t, err)
	require.NotNil(t, p2.CopyPartResult)

	_, err = client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:   aws.String("dst-bucket"),
		Key:      aws.String("a.bin"),
		UploadId: u1.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{
			Parts: []types.CompletedPart{
				{PartNumber: aws.Int32(1), ETag: p1.CopyPartResult.ETag},
				{PartNumber: aws.Int32(2), ETag: p2.CopyPartResult.ETag},
			},
		},
	})
	require.NoError(t, err)

	// Verify assembled bytes from UploadPartCopy ranges
	got, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String("dst-bucket"),
		Key:    aws.String("a.bin"),
	})
	require.NoError(t, err)
	defer func() { _ = got.Body.Close() }()
	body, err := io.ReadAll(got.Body)
	require.NoError(t, err)
	assert.Equal(t, "abcdef0123", string(body))

	// Completed upload no longer appears in ListMultipartUploads
	remaining, err := client.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{
		Bucket: aws.String("dst-bucket"),
	})
	require.NoError(t, err)
	assert.Len(t, remaining.Uploads, 2)
}
