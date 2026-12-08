package s3

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseByteRange(t *testing.T) {
	tests := []struct {
		name        string
		header      string
		size        int64
		start       int64
		length      int64
		valid       bool
		satisfiable bool
	}{
		{"closed range", "bytes=0-4", 10, 0, 5, true, true},
		{"closed range clamped end", "bytes=5-99", 10, 5, 5, true, true},
		{"open ended range", "bytes=6-", 10, 6, 4, true, true},
		{"suffix range", "bytes=-4", 10, 6, 4, true, true},
		{"suffix range larger than size", "bytes=-50", 10, 0, 10, true, true},
		{"unsatisfiable start past end", "bytes=10-15", 10, 0, 0, true, false},
		{"unsatisfiable open past end", "bytes=10-", 10, 0, 0, true, false},
		{"unsatisfiable zero suffix", "bytes=-0", 10, 0, 0, true, false},
		{"unsatisfiable empty object", "bytes=0-0", 0, 0, 0, true, false},
		{"unknown unit ignored", "items=0-4", 10, 0, 0, false, false},
		{"multi-range ignored", "bytes=0-1, 3-4", 10, 0, 0, false, false},
		{"reversed range ignored", "bytes=5-2", 10, 0, 0, false, false},
		{"malformed range ignored", "bytes=abc", 10, 0, 0, false, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start, length, valid, satisfiable := parseByteRange(tt.header, tt.size)
			assert.Equal(t, tt.valid, valid)
			assert.Equal(t, tt.satisfiable, satisfiable)
			assert.Equal(t, tt.start, start)
			assert.Equal(t, tt.length, length)
		})
	}
}

func TestParseCopySourceRange(t *testing.T) {
	first, length, valid, inBounds := parseCopySourceRange("bytes=0-4", 10)
	assert.True(t, valid)
	assert.True(t, inBounds)
	assert.Equal(t, int64(0), first)
	assert.Equal(t, int64(5), length)

	first, length, valid, inBounds = parseCopySourceRange("bytes=5-9", 10)
	assert.True(t, valid)
	assert.True(t, inBounds)
	assert.Equal(t, int64(5), first)
	assert.Equal(t, int64(5), length)

	// Out-of-bounds endpoints
	for _, raw := range []string{"bytes=0-10", "bytes=10-12", "bytes=0-0"} {
		size := int64(10)
		if raw == "bytes=0-0" {
			size = 0
		}
		_, _, valid, inBounds := parseCopySourceRange(raw, size)
		assert.True(t, valid, "raw=%s", raw)
		assert.False(t, inBounds, "raw=%s", raw)
	}

	// Invalid syntax (open-ended, suffix, reversed, wrong unit)
	for _, raw := range []string{"bytes=0-", "bytes=-5", "bytes=5-2", "items=0-4", "bytes=a-b"} {
		_, _, valid, _ := parseCopySourceRange(raw, 10)
		assert.False(t, valid, "raw=%s", raw)
	}
}

func TestMatchETagHeader(t *testing.T) {
	const etag = "abc123"
	assert.True(t, matchETagHeader(`"abc123"`, etag, false))
	assert.True(t, matchETagHeader(`abc123`, etag, false))
	assert.True(t, matchETagHeader(`*`, etag, false))
	assert.True(t, matchETagHeader(`"other", "abc123"`, etag, false))
	assert.False(t, matchETagHeader(`W/"abc123"`, etag, false))
	assert.True(t, matchETagHeader(`W/"abc123"`, etag, true))
	assert.False(t, matchETagHeader(`"different"`, etag, true))
}

func TestHandlerRangeAndConditionalRead(t *testing.T) {
	store := newTestStore(t)
	require.NoError(t, store.EnsureBucket("test-bucket"))
	info, err := store.PutObject("test-bucket", "hello.txt", strings.NewReader("hello world"))
	require.NoError(t, err)

	h := NewHandler(store, nil)
	quotedETag := `"` + info.ETag + `"`

	t.Run("GET byte ranges", func(t *testing.T) {
		for _, tc := range []struct {
			rng          string
			wantBody     string
			contentRange string
		}{
			{"bytes=0-4", "hello", "bytes 0-4/11"},
			{"bytes=6-", "world", "bytes 6-10/11"},
			{"bytes=-5", "world", "bytes 6-10/11"},
			{"bytes=6-999", "world", "bytes 6-10/11"},
		} {
			req := httptest.NewRequest(http.MethodGet, "/test-bucket/hello.txt", nil)
			req.Header.Set("Range", tc.rng)
			resp := httptest.NewRecorder()
			h.ServeHTTP(resp, req)

			require.Equal(t, http.StatusPartialContent, resp.Code, "range=%s", tc.rng)
			assert.Equal(t, tc.wantBody, resp.Body.String())
			assert.Equal(t, tc.contentRange, resp.Header().Get("Content-Range"))
			assert.Equal(t, "bytes", resp.Header().Get("Accept-Ranges"))
		}
	})

	t.Run("HEAD with Range returns 206 and no body", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodHead, "/test-bucket/hello.txt", nil)
		req.Header.Set("Range", "bytes=0-4")
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, req)

		require.Equal(t, http.StatusPartialContent, resp.Code)
		assert.Equal(t, "bytes 0-4/11", resp.Header().Get("Content-Range"))
		assert.Equal(t, "5", resp.Header().Get("Content-Length"))
		assert.Empty(t, resp.Body.String())
	})

	t.Run("unsatisfiable Range returns 416 InvalidRange", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/test-bucket/hello.txt", nil)
		req.Header.Set("Range", "bytes=100-200")
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, req)

		require.Equal(t, http.StatusRequestedRangeNotSatisfiable, resp.Code)
		assert.Equal(t, "bytes */11", resp.Header().Get("Content-Range"))
		assert.Contains(t, resp.Body.String(), "<Code>InvalidRange</Code>")

		headReq := httptest.NewRequest(http.MethodHead, "/test-bucket/hello.txt", nil)
		headReq.Header.Set("Range", "bytes=100-200")
		headResp := httptest.NewRecorder()
		h.ServeHTTP(headResp, headReq)
		assert.Equal(t, http.StatusRequestedRangeNotSatisfiable, headResp.Code)
		assert.Empty(t, headResp.Body.String())
	})

	t.Run("If-Range matching serves 206 and mismatch serves full 200", func(t *testing.T) {
		matchReq := httptest.NewRequest(http.MethodGet, "/test-bucket/hello.txt", nil)
		matchReq.Header.Set("Range", "bytes=0-4")
		matchReq.Header.Set("If-Range", quotedETag)
		matchResp := httptest.NewRecorder()
		h.ServeHTTP(matchResp, matchReq)
		assert.Equal(t, http.StatusPartialContent, matchResp.Code)
		assert.Equal(t, "hello", matchResp.Body.String())

		mismatchReq := httptest.NewRequest(http.MethodGet, "/test-bucket/hello.txt", nil)
		mismatchReq.Header.Set("Range", "bytes=0-4")
		mismatchReq.Header.Set("If-Range", `"stale-etag"`)
		mismatchResp := httptest.NewRecorder()
		h.ServeHTTP(mismatchResp, mismatchReq)
		assert.Equal(t, http.StatusOK, mismatchResp.Code)
		assert.Equal(t, "hello world", mismatchResp.Body.String())
	})

	t.Run("If-None-Match and If-Modified-Since return 304", func(t *testing.T) {
		for _, inm := range []string{quotedETag, info.ETag, "*"} {
			req := httptest.NewRequest(http.MethodGet, "/test-bucket/hello.txt", nil)
			req.Header.Set("If-None-Match", inm)
			resp := httptest.NewRecorder()
			h.ServeHTTP(resp, req)
			assert.Equal(t, http.StatusNotModified, resp.Code, "inm=%s", inm)
			assert.Empty(t, resp.Body.String())
			assert.Equal(t, quotedETag, resp.Header().Get("ETag"))
		}

		imsReq := httptest.NewRequest(http.MethodGet, "/test-bucket/hello.txt", nil)
		imsReq.Header.Set("If-Modified-Since", info.LastModified.UTC().Add(time.Minute).Format(http.TimeFormat))
		imsResp := httptest.NewRecorder()
		h.ServeHTTP(imsResp, imsReq)
		assert.Equal(t, http.StatusNotModified, imsResp.Code)
		assert.Empty(t, imsResp.Body.String())
	})

	t.Run("If-Match and If-Unmodified-Since mismatch return 412", func(t *testing.T) {
		imReq := httptest.NewRequest(http.MethodGet, "/test-bucket/hello.txt", nil)
		imReq.Header.Set("If-Match", `"wrong"`)
		imResp := httptest.NewRecorder()
		h.ServeHTTP(imResp, imReq)
		assert.Equal(t, http.StatusPreconditionFailed, imResp.Code)
		assert.Contains(t, imResp.Body.String(), "<Code>PreconditionFailed</Code>")

		iusReq := httptest.NewRequest(http.MethodHead, "/test-bucket/hello.txt", nil)
		iusReq.Header.Set("If-Unmodified-Since", info.LastModified.UTC().Add(-time.Hour).Format(http.TimeFormat))
		iusResp := httptest.NewRecorder()
		h.ServeHTTP(iusResp, iusReq)
		assert.Equal(t, http.StatusPreconditionFailed, iusResp.Code)
		assert.Empty(t, iusResp.Body.String())
	})
}

func TestHandlerListPaginationValidation(t *testing.T) {
	store := newTestStore(t)
	require.NoError(t, store.EnsureBucket("test-bucket"))
	h := NewHandler(store, nil)

	for _, target := range []string{
		"/test-bucket?list-type=3",
		"/test-bucket?list-type=",
		"/test-bucket?list-type=2&continuation-token=!!!not-base64!!!",
	} {
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, target, nil))
		assert.Equal(t, http.StatusBadRequest, resp.Code, "target=%s", target)
		assert.Contains(t, resp.Body.String(), "<Code>InvalidArgument</Code>")
	}
}
