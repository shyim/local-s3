package ui

import (
	"bytes"
	"html"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/shyim/local-s3/internal/auth"
	"github.com/shyim/local-s3/internal/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupUI(t *testing.T, accounts []auth.Account) (*http.ServeMux, *storage.Storage) {
	t.Helper()
	store, err := storage.New(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, store.Close())
	})

	mux := http.NewServeMux()
	Register(mux, store, accounts)
	return mux, store
}

func TestHelpers(t *testing.T) {
	t.Run("buildCrumbs", func(t *testing.T) {
		assert.Nil(t, buildCrumbs(""))
		assert.Nil(t, buildCrumbs("/"))

		assert.Equal(t, []Crumb{
			{Name: "docs", Path: "docs/", IsLast: true},
		}, buildCrumbs("docs/"))

		assert.Equal(t, []Crumb{
			{Name: "a", Path: "a/", IsLast: false},
			{Name: "b c", Path: "a/b c/", IsLast: false},
			{Name: "d#1", Path: "a/b c/d#1/", IsLast: true},
		}, buildCrumbs("a/b c/d#1/"))
	})

	t.Run("displayName", func(t *testing.T) {
		assert.Equal(t, "readme.txt", displayName("docs/readme.txt", "docs/"))
		assert.Equal(t, "sub", displayName("docs/sub/", "docs/"))
	})

	t.Run("formatSize", func(t *testing.T) {
		assert.Equal(t, "0 B", formatSize(0))
		assert.Equal(t, "512 B", formatSize(512))
		assert.Equal(t, "1.0 KB", formatSize(1024))
		assert.Equal(t, "1.5 MB", formatSize(1536*1024))
	})

	t.Run("URL builders escape special characters per segment", func(t *testing.T) {
		assert.Equal(t, "/_ui/bucket/my-bucket", browseURL("my-bucket", ""))
		assert.Equal(t, "/_ui/bucket/my-bucket/browse/dir%201/a%23b%3Fc", browseURL("my-bucket", "dir 1/a#b?c/"))
		assert.Equal(t, "/_ui/bucket/my-bucket/object/dir%201/100%25%20file%231.txt", objectURL("my-bucket", "dir 1/100% file#1.txt"))
	})
}

func TestUIIndexAndStatic(t *testing.T) {
	accounts := []auth.Account{
		{Name: "ADMIN", AccessKeyID: "admin-key", SecretAccessKey: "super-secret"},
		{Name: "READER", AccessKeyID: "ro-key", SecretAccessKey: "ro-secret", Buckets: []string{"my-bucket"}, ReadOnly: true},
	}
	mux, store := setupUI(t, accounts)
	require.NoError(t, store.EnsureBucket("my-bucket"))

	resp := httptest.NewRecorder()
	mux.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/_ui", nil))
	require.Equal(t, http.StatusOK, resp.Code)
	assert.Contains(t, resp.Header().Get("Content-Type"), "text/html")

	body := resp.Body.String()
	assert.Contains(t, body, "my-bucket")
	assert.Contains(t, body, "admin-key")
	assert.Contains(t, body, "ro-key")
	// Secret keys must never appear in the rendered HTML.
	assert.NotContains(t, body, "super-secret")
	assert.NotContains(t, body, "ro-secret")

	cssResp := httptest.NewRecorder()
	mux.ServeHTTP(cssResp, httptest.NewRequest(http.MethodGet, "/_ui/static/output.css", nil))
	assert.Equal(t, http.StatusOK, cssResp.Code)
	assert.NotEmpty(t, cssResp.Body.Bytes())
}

func TestUIBrowseAndDownload(t *testing.T) {
	mux, store := setupUI(t, nil)
	require.NoError(t, store.EnsureBucket("my-bucket"))
	_, err := store.PutObject("my-bucket", "my dir/hello #1.txt", strings.NewReader("hello from ui"))
	require.NoError(t, err)

	// Root bucket view links to escaped folder path
	resp := httptest.NewRecorder()
	mux.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/_ui/bucket/my-bucket", nil))
	require.Equal(t, http.StatusOK, resp.Code)
	assert.Contains(t, resp.Body.String(), `/_ui/bucket/my-bucket/browse/my%20dir`)

	// Nested browse view links to UI download endpoint with escaped key and safe target attributes
	resp = httptest.NewRecorder()
	mux.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/_ui/bucket/my-bucket/browse/my%20dir", nil))
	require.Equal(t, http.StatusOK, resp.Code)
	assert.Contains(t, resp.Body.String(), `/_ui/bucket/my-bucket/object/my%20dir/hello%20%231.txt`)
	assert.Contains(t, resp.Body.String(), `rel="noopener noreferrer"`)

	// Download object directly via UI endpoint
	dlResp := httptest.NewRecorder()
	mux.ServeHTTP(dlResp, httptest.NewRequest(http.MethodGet, "/_ui/bucket/my-bucket/object/my%20dir/hello%20%231.txt", nil))
	require.Equal(t, http.StatusOK, dlResp.Code)
	assert.Equal(t, "hello from ui", dlResp.Body.String())
	assert.Equal(t, "text/plain", dlResp.Header().Get("Content-Type"))
	assert.Equal(t, "nosniff", dlResp.Header().Get("X-Content-Type-Options"))
	assert.Equal(t, "sandbox", dlResp.Header().Get("Content-Security-Policy"))

	// Range download via UI endpoint returns 206 Partial Content
	rangeReq := httptest.NewRequest(http.MethodGet, "/_ui/bucket/my-bucket/object/my%20dir/hello%20%231.txt", nil)
	rangeReq.Header.Set("Range", "bytes=0-4")
	rangeResp := httptest.NewRecorder()
	mux.ServeHTTP(rangeResp, rangeReq)
	require.Equal(t, http.StatusPartialContent, rangeResp.Code)
	assert.Equal(t, "hello", rangeResp.Body.String())
	assert.Equal(t, "bytes 0-4/13", rangeResp.Header().Get("Content-Range"))

	// Missing bucket / invalid bucket / missing object return 404 or 400
	notFound := httptest.NewRecorder()
	mux.ServeHTTP(notFound, httptest.NewRequest(http.MethodGet, "/_ui/bucket/missing-bucket", nil))
	assert.Equal(t, http.StatusNotFound, notFound.Code)

	badBucket := httptest.NewRecorder()
	mux.ServeHTTP(badBucket, httptest.NewRequest(http.MethodGet, "/_ui/bucket/.uploads", nil))
	assert.Equal(t, http.StatusBadRequest, badBucket.Code)

	missingObj := httptest.NewRecorder()
	mux.ServeHTTP(missingObj, httptest.NewRequest(http.MethodGet, "/_ui/bucket/my-bucket/object/nope.txt", nil))
	assert.Equal(t, http.StatusNotFound, missingObj.Code)
}

func TestUIBucketCreateAndDelete(t *testing.T) {
	mux, store := setupUI(t, nil)

	// Invalid bucket rejected with 400
	badForm := url.Values{"name": {"INVALID"}}
	req := httptest.NewRequest(http.MethodPost, "/_ui/create-bucket", strings.NewReader(badForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp := httptest.NewRecorder()
	mux.ServeHTTP(resp, req)
	assert.Equal(t, http.StatusBadRequest, resp.Code)

	// Valid bucket created and redirects to /_ui
	form := url.Values{"name": {"  created-bucket  "}}
	req = httptest.NewRequest(http.MethodPost, "/_ui/create-bucket", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp = httptest.NewRecorder()
	mux.ServeHTTP(resp, req)
	assert.Equal(t, http.StatusSeeOther, resp.Code)
	assert.Equal(t, "/_ui", resp.Header().Get("Location"))
	assert.True(t, store.BucketExists("created-bucket"))

	// Delete bucket redirects to /_ui
	resp = httptest.NewRecorder()
	mux.ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "/_ui/bucket/created-bucket/delete-bucket", nil))
	assert.Equal(t, http.StatusSeeOther, resp.Code)
	assert.Equal(t, "/_ui", resp.Header().Get("Location"))
	assert.False(t, store.BucketExists("created-bucket"))
}

func TestUIUploadFolderAndDelete(t *testing.T) {
	mux, store := setupUI(t, nil)
	require.NoError(t, store.EnsureBucket("my-bucket"))

	// Create folder under prefix with spaces
	folderForm := url.Values{"prefix": {"my dir/"}, "folder": {"sub folder"}}
	req := httptest.NewRequest(http.MethodPost, "/_ui/bucket/my-bucket/create-folder", strings.NewReader(folderForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp := httptest.NewRecorder()
	mux.ServeHTTP(resp, req)
	require.Equal(t, http.StatusSeeOther, resp.Code)
	assert.Equal(t, "/_ui/bucket/my-bucket/browse/my%20dir", resp.Header().Get("Location"))
	_, err := store.HeadObject("my-bucket", "my dir/sub folder/.keep")
	require.NoError(t, err)

	// Reject traversal / slash folder names
	for _, bad := range []string{"", "..", "a/b", `a\b`} {
		f := url.Values{"folder": {bad}}
		r := httptest.NewRequest(http.MethodPost, "/_ui/bucket/my-bucket/create-folder", strings.NewReader(f.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "folder=%q", bad)
	}

	// Multipart upload under prefix
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	require.NoError(t, mw.WriteField("prefix", "my dir/"))
	part, err := mw.CreateFormFile("file", "note.txt")
	require.NoError(t, err)
	_, err = io.WriteString(part, "uploaded via ui")
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	upReq := httptest.NewRequest(http.MethodPost, "/_ui/bucket/my-bucket/upload", &body)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upResp := httptest.NewRecorder()
	mux.ServeHTTP(upResp, upReq)
	require.Equal(t, http.StatusSeeOther, upResp.Code)
	assert.Equal(t, "/_ui/bucket/my-bucket/browse/my%20dir", upResp.Header().Get("Location"))

	rc, _, err := store.GetObject("my-bucket", "my dir/note.txt")
	require.NoError(t, err)
	content, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, "uploaded via ui", string(content))

	// Reject upload with traversal prefix
	var badBody bytes.Buffer
	badMW := multipart.NewWriter(&badBody)
	require.NoError(t, badMW.WriteField("prefix", "../escape/"))
	badPart, err := badMW.CreateFormFile("file", "evil.txt")
	require.NoError(t, err)
	_, err = io.WriteString(badPart, "x")
	require.NoError(t, err)
	require.NoError(t, badMW.Close())

	badUpReq := httptest.NewRequest(http.MethodPost, "/_ui/bucket/my-bucket/upload", &badBody)
	badUpReq.Header.Set("Content-Type", badMW.FormDataContentType())
	badUpResp := httptest.NewRecorder()
	mux.ServeHTTP(badUpResp, badUpReq)
	assert.Equal(t, http.StatusBadRequest, badUpResp.Code)

	// Delete object redirects back to parent escaped folder
	delForm := url.Values{"key": {"my dir/note.txt"}}
	delReq := httptest.NewRequest(http.MethodPost, "/_ui/bucket/my-bucket/delete", strings.NewReader(delForm.Encode()))
	delReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	delResp := httptest.NewRecorder()
	mux.ServeHTTP(delResp, delReq)
	require.Equal(t, http.StatusSeeOther, delResp.Code)
	assert.Equal(t, "/_ui/bucket/my-bucket/browse/my%20dir", delResp.Header().Get("Location"))
	_, err = store.HeadObject("my-bucket", "my dir/note.txt")
	assert.ErrorIs(t, err, storage.ErrObjectNotFound)
}

func extractLinkHref(t *testing.T, body, label string) string {
	t.Helper()
	re := regexp.MustCompile(`<a href="([^"]+)"[^>]*>` + regexp.QuoteMeta(label) + `</a>`)
	m := re.FindStringSubmatch(body)
	require.Len(t, m, 2, "expected %q link in HTML", label)
	return html.UnescapeString(m[1])
}

func TestUIBrowsePagination(t *testing.T) {
	store, err := storage.New(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	require.NoError(t, store.EnsureBucket("my-bucket"))

	// Combined sorted entries at root: ["a.txt", "docs/", "images/", "m.txt", "z.txt"]
	for _, k := range []string{"a.txt", "docs/1.txt", "images/2.png", "m.txt", "z.txt"} {
		_, err := store.PutObject("my-bucket", k, strings.NewReader(k))
		require.NoError(t, err)
	}

	mux := http.NewServeMux()
	registerHandler(mux, &uiHandler{store: store, pageSize: 2})

	// Page 1: a.txt, docs/ -> Next only, no Previous/First
	p1 := httptest.NewRecorder()
	mux.ServeHTTP(p1, httptest.NewRequest(http.MethodGet, "/_ui/bucket/my-bucket", nil))
	require.Equal(t, http.StatusOK, p1.Code)
	b1 := p1.Body.String()
	assert.Contains(t, b1, "Page 1")
	assert.Contains(t, b1, "a.txt")
	assert.Contains(t, b1, "docs")
	assert.NotContains(t, b1, "images")
	assert.NotContains(t, b1, ">Previous<")
	assert.NotContains(t, b1, ">First<")
	next1 := extractLinkHref(t, b1, "Next")

	// Page 2: images/, m.txt -> Previous (to Page 1) and Next, no First
	p2 := httptest.NewRecorder()
	mux.ServeHTTP(p2, httptest.NewRequest(http.MethodGet, next1, nil))
	require.Equal(t, http.StatusOK, p2.Code)
	b2 := p2.Body.String()
	assert.Contains(t, b2, "Page 2")
	assert.Contains(t, b2, "images")
	assert.Contains(t, b2, "m.txt")
	assert.NotContains(t, b2, "a.txt")
	assert.NotContains(t, b2, "z.txt")
	assert.NotContains(t, b2, ">First<")
	prev2 := extractLinkHref(t, b2, "Previous")
	assert.Equal(t, "/_ui/bucket/my-bucket", prev2)
	next2 := extractLinkHref(t, b2, "Next")

	// Page 3: z.txt -> First and Previous (to Page 2), no Next
	p3 := httptest.NewRecorder()
	mux.ServeHTTP(p3, httptest.NewRequest(http.MethodGet, next2, nil))
	require.Equal(t, http.StatusOK, p3.Code)
	b3 := p3.Body.String()
	assert.Contains(t, b3, "Page 3")
	assert.Contains(t, b3, "z.txt")
	assert.NotContains(t, b3, "m.txt")
	assert.NotContains(t, b3, ">Next<")
	assert.Equal(t, "/_ui/bucket/my-bucket", extractLinkHref(t, b3, "First"))
	prev3 := extractLinkHref(t, b3, "Previous")
	assert.Equal(t, next1, prev3)

	// Malformed prev trail degrades gracefully without error.
	badPrev := httptest.NewRecorder()
	mux.ServeHTTP(badPrev, httptest.NewRequest(http.MethodGet, "/_ui/bucket/my-bucket?after=docs/&prev=!!!invalid!!!", nil))
	require.Equal(t, http.StatusOK, badPrev.Code)
	assert.Contains(t, badPrev.Body.String(), "Page 2")
}
