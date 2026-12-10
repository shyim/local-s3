package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shyim/local-s3/internal/auth"
	"github.com/shyim/local-s3/internal/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteVersion(t *testing.T) {
	origVersion, origCommit, origDate := version, commit, date
	t.Cleanup(func() {
		version, commit, date = origVersion, origCommit, origDate
	})

	version = "1.2.3"
	commit = "abc1234"
	date = "2026-12-09T00:00:00Z"

	var buf bytes.Buffer
	writeVersion(&buf)
	assert.Equal(t, "local-s3 1.2.3 (commit: abc1234, built: 2026-12-09T00:00:00Z)\n", buf.String())
}

func TestParseBucketListAndEnvOrDefault(t *testing.T) {
	assert.Nil(t, parseBucketList(""))
	assert.Equal(t, []string{"one", "two", "three"}, parseBucketList(" one , , two,three "))

	assert.Equal(t, "fallback", envOrDefault("LOCAL_S3_UNSET_TEST_VAR", "fallback"))
	t.Setenv("LOCAL_S3_SET_TEST_VAR", "custom")
	assert.Equal(t, "custom", envOrDefault("LOCAL_S3_SET_TEST_VAR", "fallback"))
}

func TestUIDownloadWorksWhenS3AuthEnabled(t *testing.T) {
	store, err := storage.New(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })

	require.NoError(t, store.EnsureBucket("private-bucket"))
	_, err = store.PutObject("private-bucket", "report.txt", strings.NewReader("confidential"))
	require.NoError(t, err)

	accounts := []auth.Account{
		{Name: "admin", AccessKeyID: "ak", SecretAccessKey: "sk"},
	}
	mux := newMux(store, accounts)

	// Direct S3 path is rejected without SigV4 credentials.
	s3Resp := httptest.NewRecorder()
	mux.ServeHTTP(s3Resp, httptest.NewRequest(http.MethodGet, "/private-bucket/report.txt", nil))
	assert.Equal(t, http.StatusForbidden, s3Resp.Code)

	// UI download path succeeds cleanly.
	uiResp := httptest.NewRecorder()
	mux.ServeHTTP(uiResp, httptest.NewRequest(http.MethodGet, "/_ui/bucket/private-bucket/object/report.txt", nil))
	require.Equal(t, http.StatusOK, uiResp.Code)
	assert.Equal(t, "confidential", uiResp.Body.String())
}

func TestRunStartupBucketsAndGracefulShutdown(t *testing.T) {
	dataDir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, serverConfig{
			addr:    "127.0.0.1:0",
			dataDir: dataDir,
			buckets: []string{"startup-one", "startup-two"},
		}, logger)
	}()

	// Wait briefly for startup buckets to be created, then trigger graceful shutdown.
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(dataDir, "startup-two"))
		return err == nil
	}, 2*time.Second, 10*time.Millisecond)

	cancel()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("server did not shut down within timeout")
	}

	// Verify invalid startup bucket returns an error immediately.
	err := run(t.Context(), serverConfig{
		addr:    "127.0.0.1:0",
		dataDir: t.TempDir(),
		buckets: []string{".uploads"},
	}, logger)
	require.Error(t, err)
	assert.ErrorIs(t, err, storage.ErrInvalidBucket)
}

func TestHealthzAndMiddleware(t *testing.T) {
	store, err := storage.New(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })

	// /_healthz works unauthenticated even when S3 accounts are configured.
	mux := newMux(store, []auth.Account{
		{Name: "admin", AccessKeyID: "ak", SecretAccessKey: "sk"},
	})
	resp := httptest.NewRecorder()
	mux.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/_healthz", nil))
	require.Equal(t, http.StatusOK, resp.Code)
	assert.Equal(t, "ok\n", resp.Body.String())

	headResp := httptest.NewRecorder()
	mux.ServeHTTP(headResp, httptest.NewRequest(http.MethodHead, "/_healthz", nil))
	assert.Equal(t, http.StatusOK, headResp.Code)

	// Panic recovery returns 500 and logs structured output.
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	panicking := withMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	}), logger)

	rec := httptest.NewRecorder()
	panicking.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boom", nil))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Contains(t, logs.String(), "panic recovered")
	assert.Contains(t, logs.String(), "status=500")

	// http.ErrAbortHandler must propagate per net/http contract.
	aborting := withMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}), logger)
	assert.PanicsWithValue(t, http.ErrAbortHandler, func() {
		aborting.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/abort", nil))
	})
}
