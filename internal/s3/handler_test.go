package s3

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shyim/local-s3/internal/auth"
	"github.com/shyim/local-s3/internal/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestStore(t *testing.T) *storage.Storage {
	t.Helper()
	store, err := storage.New(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, store.Close())
	})
	return store
}

type failingStore struct {
	err error
}

func (f failingStore) ListBuckets() ([]storage.BucketInfo, error) { return nil, f.err }
func (f failingStore) HeadBucket(string) (*storage.BucketInfo, error) {
	return nil, f.err
}
func (f failingStore) EnsureBucket(string) error      { return f.err }
func (f failingStore) DeleteBucket(string) error      { return f.err }
func (f failingStore) DeleteEmptyBucket(string) error { return f.err }
func (f failingStore) ListObjects(string, storage.ListOptions) (*storage.ListResult, error) {
	return nil, f.err
}
func (f failingStore) GetObject(string, string) (io.ReadSeekCloser, *storage.ObjectInfo, error) {
	return nil, nil, f.err
}
func (f failingStore) HeadObject(string, string) (*storage.ObjectInfo, error) { return nil, f.err }
func (f failingStore) PutObject(string, string, io.Reader) (*storage.ObjectInfo, error) {
	return nil, f.err
}
func (f failingStore) DeleteObject(string, string) error           { return f.err }
func (f failingStore) CreateMultipartUpload(string, string) (string, error) { return "", f.err }
func (f failingStore) UploadPart(string, string, string, int, io.Reader) (*storage.MultipartPart, error) {
	return nil, f.err
}
func (f failingStore) CompleteMultipartUpload(string, string, string, []storage.CompletedPart) (*storage.ObjectInfo, error) {
	return nil, f.err
}
func (f failingStore) AbortMultipartUpload(string, string, string) error { return f.err }
func (f failingStore) ListParts(string, string, string) ([]storage.MultipartPart, error) {
	return nil, f.err
}
func (f failingStore) ListMultipartUploads(string, string) ([]storage.MultipartUploadInfo, error) {
	return nil, f.err
}

func TestHandlerListObjectsV1VsV2(t *testing.T) {
	store := newTestStore(t)
	require.NoError(t, store.EnsureBucket("test-bucket"))
	require.NoError(t, store.EnsureBucket("empty-bucket"))
	_, err := store.PutObject("test-bucket", "hello.txt", strings.NewReader("hi"))
	require.NoError(t, err)

	h := NewHandler(store, nil)

	// V1 includes <Owner> and omits <KeyCount>.
	v1Resp := httptest.NewRecorder()
	h.ServeHTTP(v1Resp, httptest.NewRequest(http.MethodGet, "/test-bucket", nil))
	require.Equal(t, http.StatusOK, v1Resp.Code)
	v1Body := v1Resp.Body.String()
	assert.Contains(t, v1Body, "<Owner>")
	assert.NotContains(t, v1Body, "<KeyCount>")
	assert.Contains(t, v1Body, "<Key>hello.txt</Key>")

	// V2 omits <Owner> and includes <KeyCount>.
	v2Resp := httptest.NewRecorder()
	h.ServeHTTP(v2Resp, httptest.NewRequest(http.MethodGet, "/test-bucket?list-type=2", nil))
	require.Equal(t, http.StatusOK, v2Resp.Code)
	v2Body := v2Resp.Body.String()
	assert.NotContains(t, v2Body, "<Owner>")
	assert.Contains(t, v2Body, "<KeyCount>1</KeyCount>")

	// V2 on an empty bucket still emits <KeyCount>0</KeyCount>.
	emptyResp := httptest.NewRecorder()
	h.ServeHTTP(emptyResp, httptest.NewRequest(http.MethodGet, "/empty-bucket?list-type=2", nil))
	require.Equal(t, http.StatusOK, emptyResp.Code)
	assert.Contains(t, emptyResp.Body.String(), "<KeyCount>0</KeyCount>")
}

func TestHandlerMethodsAndHeadErrors(t *testing.T) {
	store := newTestStore(t)
	require.NoError(t, store.EnsureBucket("test-bucket"))

	h := NewHandler(store, nil)

	for _, tc := range []struct {
		method string
		target string
	}{
		{http.MethodPost, "/"},
		{http.MethodPatch, "/test-bucket"},
		{http.MethodPost, "/test-bucket"},
		{http.MethodPost, "/test-bucket/obj.txt"},
	} {
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, httptest.NewRequest(tc.method, tc.target, nil))
		assert.Equal(t, http.StatusMethodNotAllowed, resp.Code, "%s %s", tc.method, tc.target)
		assert.Contains(t, resp.Body.String(), "<Code>MethodNotAllowed</Code>")
	}

	// HEAD auth failures must return 403 without an XML body.
	protected := NewHandler(store, auth.NewAuthenticator([]auth.Account{
		{Name: "admin", AccessKeyID: "ak", SecretAccessKey: "sk"},
	}))
	headResp := httptest.NewRecorder()
	protected.ServeHTTP(headResp, httptest.NewRequest(http.MethodHead, "/test-bucket/obj.txt", nil))
	assert.Equal(t, http.StatusForbidden, headResp.Code)
	assert.Empty(t, headResp.Body.String())
}

func TestHandlerReadOnlyBlocksAllWrites(t *testing.T) {
	store := newTestStore(t)
	require.NoError(t, store.EnsureBucket("test-bucket"))
	h := NewHandler(store, nil)
	ro := &auth.Account{Name: "reader", ReadOnly: true}

	t.Run("CreateBucket", func(t *testing.T) {
		resp := httptest.NewRecorder()
		h.handleCreateBucket(resp, httptest.NewRequest(http.MethodPut, "/new-bucket", nil), ro, "new-bucket")
		assert.Equal(t, http.StatusForbidden, resp.Code)
		assert.Contains(t, resp.Body.String(), "<Code>AccessDenied</Code>")
		assert.False(t, store.BucketExists("new-bucket"))
	})

	t.Run("PutObject", func(t *testing.T) {
		resp := httptest.NewRecorder()
		h.handlePutObject(resp, httptest.NewRequest(http.MethodPut, "/test-bucket/a.txt", strings.NewReader("hi")), ro, "test-bucket", "a.txt")
		assert.Equal(t, http.StatusForbidden, resp.Code)
		assert.Contains(t, resp.Body.String(), "<Code>AccessDenied</Code>")
	})

	t.Run("DeleteObject", func(t *testing.T) {
		resp := httptest.NewRecorder()
		h.handleDeleteObject(resp, httptest.NewRequest(http.MethodDelete, "/test-bucket/a.txt", nil), ro, "test-bucket", "a.txt")
		assert.Equal(t, http.StatusForbidden, resp.Code)
		assert.Contains(t, resp.Body.String(), "<Code>AccessDenied</Code>")
	})

	t.Run("DeleteBucket", func(t *testing.T) {
		resp := httptest.NewRecorder()
		h.handleDeleteBucket(resp, httptest.NewRequest(http.MethodDelete, "/test-bucket", nil), ro, "test-bucket")
		assert.Equal(t, http.StatusForbidden, resp.Code)
		assert.Contains(t, resp.Body.String(), "<Code>AccessDenied</Code>")
		assert.True(t, store.BucketExists("test-bucket"))
	})

	t.Run("CopyObject", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/test-bucket/dst.txt", nil)
		req.Header.Set("X-Amz-Copy-Source", "/test-bucket/src.txt")
		resp := httptest.NewRecorder()
		h.handleCopyObject(resp, req, ro, "test-bucket", "dst.txt")
		assert.Equal(t, http.StatusForbidden, resp.Code)
		assert.Contains(t, resp.Body.String(), "<Code>AccessDenied</Code>")
	})

	t.Run("DeleteObjects", func(t *testing.T) {
		resp := httptest.NewRecorder()
		h.handleDeleteObjects(resp, httptest.NewRequest(http.MethodPost, "/test-bucket?delete", strings.NewReader(`<Delete><Object><Key>a.txt</Key></Object></Delete>`)), ro, "test-bucket")
		assert.Equal(t, http.StatusForbidden, resp.Code)
		assert.Contains(t, resp.Body.String(), "<Code>AccessDenied</Code>")
	})
}

func TestHandlerInternalErrors(t *testing.T) {
	h := NewHandler(failingStore{err: errors.New("disk I/O failure")}, nil)

	for _, tc := range []struct {
		method string
		target string
		body   string
	}{
		{http.MethodGet, "/", ""},
		{http.MethodGet, "/test-bucket", ""},
		{http.MethodGet, "/test-bucket?list-type=2", ""},
		{http.MethodHead, "/test-bucket", ""},
		{http.MethodPut, "/test-bucket", ""},
		{http.MethodDelete, "/test-bucket", ""},
		{http.MethodGet, "/test-bucket/a.txt", ""},
		{http.MethodHead, "/test-bucket/a.txt", ""},
		{http.MethodPut, "/test-bucket/a.txt", "hello"},
		{http.MethodDelete, "/test-bucket/a.txt", ""},
		{http.MethodPost, "/test-bucket?delete", `<Delete><Object><Key>a.txt</Key></Object></Delete>`},
	} {
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.body)))
		assert.Equal(t, http.StatusInternalServerError, resp.Code, "%s %s", tc.method, tc.target)
		if tc.method == http.MethodHead {
			assert.Empty(t, resp.Body.String())
		} else {
			assert.Contains(t, resp.Body.String(), "<Code>InternalError</Code>")
		}
	}
}

func TestParseDeleteObjectsRequest(t *testing.T) {
	t.Run("valid with quiet and unknown element", func(t *testing.T) {
		body := `<?xml version="1.0" encoding="UTF-8"?>
			<Delete xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
				<Quiet>true</Quiet>
				<Ignored><Nested>value</Nested></Ignored>
				<Object><Key>a.txt</Key></Object>
				<Object><Key>b/c.txt</Key></Object>
			</Delete>`
		keys, quiet, err := parseDeleteObjectsRequest(strings.NewReader(body))
		require.NoError(t, err)
		assert.True(t, quiet)
		assert.Equal(t, []string{"a.txt", "b/c.txt"}, keys)
	})

	t.Run("malformed inputs", func(t *testing.T) {
		for _, body := range []string{
			"",
			"<Wrong><Object><Key>a</Key></Object></Wrong>",
			"<Delete/>",
			"<Delete><Object/></Delete>",
			"<Delete><Quiet>notabool</Quiet><Object><Key>a</Key></Object></Delete>",
			"<Delete><Object><Key>a</Key></Object>",
		} {
			_, _, err := parseDeleteObjectsRequest(strings.NewReader(body))
			assert.ErrorIs(t, err, errMalformedXML, "body=%q", body)
		}
	})

	t.Run("exceeding 1000 objects returns errTooManyObjects", func(t *testing.T) {
		body := `<Delete>` + strings.Repeat(`<Object><Key>a.txt</Key></Object>`, maxDeleteObjects+1) + `</Delete>`
		_, _, err := parseDeleteObjectsRequest(strings.NewReader(body))
		assert.ErrorIs(t, err, errTooManyObjects)
	})
}

func TestParseCopySourceAndHandlerCopyErrors(t *testing.T) {
	b, k, ok := parseCopySource("/src-bucket/dir/my%20file%3F1.txt?versionId=null")
	require.True(t, ok)
	assert.Equal(t, "src-bucket", b)
	assert.Equal(t, "dir/my file?1.txt", k)

	b, k, ok = parseCopySource("src-bucket/simple.txt")
	require.True(t, ok)
	assert.Equal(t, "src-bucket", b)
	assert.Equal(t, "simple.txt", k)

	for _, invalid := range []string{"", "/", "only-bucket", "/only-bucket/", "/%ZZ/key", "/bucket/%ZZ"} {
		_, _, ok := parseCopySource(invalid)
		assert.False(t, ok, "raw=%q", invalid)
	}

	store := newTestStore(t)
	require.NoError(t, store.EnsureBucket("allowed"))
	require.NoError(t, store.EnsureBucket("secret"))
	_, err := store.PutObject("secret", "data.txt", strings.NewReader("classified"))
	require.NoError(t, err)

	h := NewHandler(store, nil)

	// Invalid copy source header returns 400 InvalidArgument.
	badReq := httptest.NewRequest(http.MethodPut, "/allowed/out.txt", nil)
	badReq.Header.Set("X-Amz-Copy-Source", "missing-key")
	badResp := httptest.NewRecorder()
	h.ServeHTTP(badResp, badReq)
	assert.Equal(t, http.StatusBadRequest, badResp.Code)
	assert.Contains(t, badResp.Body.String(), "<Code>InvalidArgument</Code>")

	// Bucket-restricted account cannot copy FROM a forbidden source bucket.
	restricted := &auth.Account{Name: "r", Buckets: []string{"allowed"}}
	copyReq := httptest.NewRequest(http.MethodPut, "/allowed/stolen.txt", nil)
	copyReq.Header.Set("X-Amz-Copy-Source", "/secret/data.txt")
	copyResp := httptest.NewRecorder()
	h.handleCopyObject(copyResp, copyReq, restricted, "allowed", "stolen.txt")
	assert.Equal(t, http.StatusForbidden, copyResp.Code)
	assert.Contains(t, copyResp.Body.String(), "<Code>AccessDenied</Code>")
	_, err = store.HeadObject("allowed", "stolen.txt")
	assert.ErrorIs(t, err, storage.ErrObjectNotFound)
}

func TestHandlerPayloadHardening(t *testing.T) {
	store := newTestStore(t)
	require.NoError(t, store.EnsureBucket("test-bucket"))
	h := NewHandler(store, nil)

	t.Run("PutObject rejects mismatched X-Amz-Content-Sha256", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/test-bucket/bad-sha.txt", strings.NewReader("actual"))
		req.Header.Set("X-Amz-Content-Sha256", strings.Repeat("0", 64))
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, req)
		assert.Equal(t, http.StatusBadRequest, resp.Code)
		assert.Contains(t, resp.Body.String(), "<Code>XAmzContentSHA256Mismatch</Code>")

		_, err := store.HeadObject("test-bucket", "bad-sha.txt")
		assert.ErrorIs(t, err, storage.ErrObjectNotFound)
	})

	t.Run("DeleteObjects rejects oversized XML body", func(t *testing.T) {
		oversized := "<Delete><Object><Key>" + strings.Repeat("a", maxDeleteObjectsBody+1024) + "</Key></Object></Delete>"
		req := httptest.NewRequest(http.MethodPost, "/test-bucket?delete", strings.NewReader(oversized))
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, req)
		assert.Equal(t, http.StatusBadRequest, resp.Code)
		assert.Contains(t, resp.Body.String(), "<Code>MaxMessageLengthExceeded</Code>")
	})
}
