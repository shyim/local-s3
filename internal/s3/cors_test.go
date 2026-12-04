package s3

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shyim/local-s3/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadCORSFromEnviron(t *testing.T) {
	assert.False(t, LoadCORSFromEnviron(nil).Enabled())
	assert.False(t, LoadCORSFromEnviron([]string{"S3_CORS_ALLOWED_METHODS=GET"}).Enabled())

	cfg := LoadCORSFromEnviron([]string{
		"S3_CORS_ALLOWED_ORIGINS= http://localhost:3000 , https://*.example.com ",
		"S3_CORS_ALLOWED_METHODS=get, put",
		"S3_CORS_ALLOWED_HEADERS=Content-Type, X-Custom",
		"S3_CORS_EXPOSE_HEADERS=ETag, X-Custom",
		"S3_CORS_MAX_AGE=600",
		"S3_CORS_ALLOW_CREDENTIALS=TRUE",
	})
	assert.True(t, cfg.Enabled())
	assert.Equal(t, []string{"http://localhost:3000", "https://*.example.com"}, cfg.AllowedOrigins)
	assert.Equal(t, []string{"get", "put"}, cfg.AllowedMethods)
	assert.Equal(t, []string{"Content-Type", "X-Custom"}, cfg.AllowedHeaders)
	assert.Equal(t, []string{"ETag", "X-Custom"}, cfg.ExposeHeaders)
	assert.Equal(t, 600, cfg.MaxAge)
	assert.True(t, cfg.AllowCredentials)

	// Invalid max-age falls back to defaultCORSMaxAge.
	fallback := LoadCORSFromEnviron([]string{
		"S3_CORS_ALLOWED_ORIGINS=*",
		"S3_CORS_MAX_AGE=-10",
	})
	assert.Equal(t, defaultCORSMaxAge, fallback.MaxAge)
}

func TestLoadCORSFromEnv(t *testing.T) {
	t.Setenv("S3_CORS_ALLOWED_ORIGINS", "http://localhost:*")
	cfg := LoadCORSFromEnv()
	assert.Equal(t, []string{"http://localhost:*"}, cfg.AllowedOrigins)
}

func TestOriginMatchesPattern(t *testing.T) {
	assert.True(t, originMatchesPattern("http://localhost:3000", "http://localhost:3000"))
	assert.True(t, originMatchesPattern("http://localhost:*", "http://localhost:5173"))
	assert.True(t, originMatchesPattern("https://*.example.com", "https://app.example.com"))

	assert.False(t, originMatchesPattern("https://*.example.com", "http://app.example.com"))
	assert.False(t, originMatchesPattern("https://*.example.com", "https://evil.com"))
	assert.False(t, originMatchesPattern("https://*.*.example.com", "https://a.b.example.com"))
}

func TestHandlerCORS(t *testing.T) {
	store := newTestStore(t)
	require.NoError(t, store.EnsureBucket("test-bucket"))
	_, err := store.PutObject("test-bucket", "hello.txt", strings.NewReader("hello"))
	require.NoError(t, err)

	accounts := auth.NewAuthenticator([]auth.Account{
		{Name: "admin", AccessKeyID: "ak", SecretAccessKey: "sk"},
	})

	t.Run("disabled CORS adds no headers and does not bypass auth on OPTIONS", func(t *testing.T) {
		h := NewHandler(store, accounts)
		req := httptest.NewRequest(http.MethodOptions, "/test-bucket/hello.txt", nil)
		req.Header.Set("Origin", "http://localhost:3000")
		req.Header.Set("Access-Control-Request-Method", http.MethodPut)
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, req)

		assert.Equal(t, http.StatusForbidden, resp.Code)
		assert.Empty(t, resp.Header().Get("Access-Control-Allow-Origin"))
	})

	t.Run("preflight OPTIONS succeeds without credentials and enforces rules", func(t *testing.T) {
		h := NewHandler(store, accounts, WithCORS(CORSConfig{
			AllowedOrigins: []string{"http://localhost:*", "https://*.example.com"},
			AllowedMethods: []string{"GET", "PUT"},
			AllowedHeaders: []string{"Content-Type", "X-Amz-Checksum-Sha256"},
			MaxAge:         1800,
		}))

		// Allowed preflight
		req := httptest.NewRequest(http.MethodOptions, "/test-bucket/hello.txt", nil)
		req.Header.Set("Origin", "http://localhost:5173")
		req.Header.Set("Access-Control-Request-Method", "PUT")
		req.Header.Set("Access-Control-Request-Headers", "Content-Type, X-Amz-Checksum-Sha256")
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, req)

		require.Equal(t, http.StatusNoContent, resp.Code)
		assert.Equal(t, "http://localhost:5173", resp.Header().Get("Access-Control-Allow-Origin"))
		assert.Equal(t, "GET, PUT", resp.Header().Get("Access-Control-Allow-Methods"))
		assert.Equal(t, "Content-Type, X-Amz-Checksum-Sha256", resp.Header().Get("Access-Control-Allow-Headers"))
		assert.Equal(t, "1800", resp.Header().Get("Access-Control-Max-Age"))
		assert.Contains(t, resp.Header().Values("Vary"), "Origin")

		// Disallowed origin -> 403
		badOrigin := httptest.NewRequest(http.MethodOptions, "/test-bucket/hello.txt", nil)
		badOrigin.Header.Set("Origin", "https://evil.test")
		badOrigin.Header.Set("Access-Control-Request-Method", "PUT")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, badOrigin)
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"))

		// Disallowed method -> 403
		badMethod := httptest.NewRequest(http.MethodOptions, "/test-bucket/hello.txt", nil)
		badMethod.Header.Set("Origin", "http://localhost:5173")
		badMethod.Header.Set("Access-Control-Request-Method", "DELETE")
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, badMethod)
		assert.Equal(t, http.StatusForbidden, rec.Code)

		// Disallowed request header -> 403
		badHeader := httptest.NewRequest(http.MethodOptions, "/test-bucket/hello.txt", nil)
		badHeader.Header.Set("Origin", "http://localhost:5173")
		badHeader.Header.Set("Access-Control-Request-Method", "PUT")
		badHeader.Header.Set("Access-Control-Request-Headers", "X-Forbidden")
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, badHeader)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("actual requests include CORS headers on success and errors", func(t *testing.T) {
		// Unauthenticated handler for 200 GET
		open := NewHandler(store, nil, WithCORS(CORSConfig{AllowedOrigins: []string{"*"}}))
		req := httptest.NewRequest(http.MethodGet, "/test-bucket/hello.txt", nil)
		req.Header.Set("Origin", "https://app.test")
		resp := httptest.NewRecorder()
		open.ServeHTTP(resp, req)
		require.Equal(t, http.StatusOK, resp.Code)
		assert.Equal(t, "*", resp.Header().Get("Access-Control-Allow-Origin"))
		assert.Contains(t, resp.Header().Get("Access-Control-Expose-Headers"), "ETag")

		// Auth-protected handler still returns CORS headers on 403 so browser JS can read error
		protected := NewHandler(store, accounts, WithCORS(CORSConfig{
			AllowedOrigins:   []string{"*"},
			AllowCredentials: true,
		}))
		errReq := httptest.NewRequest(http.MethodGet, "/test-bucket/hello.txt", nil)
		errReq.Header.Set("Origin", "https://app.test")
		errResp := httptest.NewRecorder()
		protected.ServeHTTP(errResp, errReq)
		assert.Equal(t, http.StatusForbidden, errResp.Code)
		// When AllowCredentials is true, '*' must echo the exact Origin instead of literal '*'.
		assert.Equal(t, "https://app.test", errResp.Header().Get("Access-Control-Allow-Origin"))
		assert.Equal(t, "true", errResp.Header().Get("Access-Control-Allow-Credentials"))
	})

	t.Run("disallowed origin on actual request omits Allow-Origin", func(t *testing.T) {
		h := NewHandler(store, nil, WithCORS(CORSConfig{AllowedOrigins: []string{"https://trusted.test"}}))
		req := httptest.NewRequest(http.MethodGet, "/test-bucket/hello.txt", nil)
		req.Header.Set("Origin", "https://untrusted.test")
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, req)
		assert.Equal(t, http.StatusOK, resp.Code)
		assert.Empty(t, resp.Header().Get("Access-Control-Allow-Origin"))
	})
}
