package auth

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// buildSignedRequest builds a valid SigV4 header-signed request.
// format "aws" uses ", " after commas (AWS SDK style); "exaws" uses "," (ExAws style).
func buildSignedRequest(t *testing.T, acc Account, method, path string, query url.Values, extraHeaders http.Header, amzDate, format string) *http.Request {
	t.Helper()

	dateStamp := amzDate[:8]
	region := "us-east-1"
	payloadHash := "UNSIGNED-PAYLOAD"

	r := &http.Request{
		Method: method,
		Host:   "localhost:9000",
		URL: &url.URL{
			Path:     path,
			RawQuery: query.Encode(),
			Host:     "localhost:9000",
		},
		Header: make(http.Header),
	}
	for k, vals := range extraHeaders {
		for _, v := range vals {
			r.Header.Add(k, v)
		}
	}
	r.Header.Set("X-Amz-Date", amzDate)
	r.Header.Set("X-Amz-Content-Sha256", payloadHash)

	signedHeaderNames := []string{"host", "x-amz-content-sha256", "x-amz-date"}
	for k := range extraHeaders {
		signedHeaderNames = append(signedHeaderNames, strings.ToLower(k))
	}
	canonicalHeaders, signedHeaders, ok := buildCanonicalHeaders(r, strings.Join(signedHeaderNames, ";"))
	require.True(t, ok)

	canonicalRequest := fmt.Sprintf("%s\n%s\n%s\n%s\n%s\n%s",
		method,
		canonicalURI(path),
		buildCanonicalQueryString(query, ""),
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	)

	scope := fmt.Sprintf("%s/%s/s3/%s", dateStamp, region, sigV4Terminator)
	stringToSign := fmt.Sprintf("%s\n%s\n%s\n%s",
		sigV4Algorithm,
		amzDate,
		scope,
		sha256Hex([]byte(canonicalRequest)),
	)

	signingKey := deriveSigningKey(acc.SecretAccessKey, dateStamp, region, "s3")
	signature := fmt.Sprintf("%x", hmacSHA256(signingKey, []byte(stringToSign)))

	credential := fmt.Sprintf("%s/%s", acc.AccessKeyID, scope)
	sep := ", "
	if format == "exaws" {
		sep = ","
	}
	r.Header.Set("Authorization", fmt.Sprintf(
		"%s Credential=%s%sSignedHeaders=%s%sSignature=%s",
		sigV4Algorithm, credential, sep, signedHeaders, sep, signature,
	))

	return r
}

func buildPresignedRequest(t *testing.T, acc Account, method, path string, extraQuery url.Values, signTime time.Time, expires int) *http.Request {
	t.Helper()

	amzDate := signTime.UTC().Format(amzDateFormat)
	dateStamp := amzDate[:8]
	region := "us-east-1"
	scope := fmt.Sprintf("%s/%s/s3/%s", dateStamp, region, sigV4Terminator)

	q := url.Values{}
	for k, vals := range extraQuery {
		for _, v := range vals {
			q.Add(k, v)
		}
	}
	q.Set("X-Amz-Algorithm", sigV4Algorithm)
	q.Set("X-Amz-Credential", fmt.Sprintf("%s/%s", acc.AccessKeyID, scope))
	q.Set("X-Amz-Date", amzDate)
	q.Set("X-Amz-Expires", fmt.Sprintf("%d", expires))
	q.Set("X-Amz-SignedHeaders", "host")

	canonicalRequest := fmt.Sprintf("%s\n%s\n%s\nhost:localhost:9000\n\nhost\nUNSIGNED-PAYLOAD",
		method,
		canonicalURI(path),
		buildCanonicalQueryString(q, "X-Amz-Signature"),
	)
	stringToSign := fmt.Sprintf("%s\n%s\n%s\n%s",
		sigV4Algorithm,
		amzDate,
		scope,
		sha256Hex([]byte(canonicalRequest)),
	)
	signingKey := deriveSigningKey(acc.SecretAccessKey, dateStamp, region, "s3")
	signature := fmt.Sprintf("%x", hmacSHA256(signingKey, []byte(stringToSign)))
	q.Set("X-Amz-Signature", signature)

	return &http.Request{
		Method: method,
		Host:   "localhost:9000",
		URL: &url.URL{
			Path:     path,
			RawQuery: q.Encode(),
			Host:     "localhost:9000",
		},
		Header: make(http.Header),
	}
}

func TestLoadFromEnviron(t *testing.T) {
	environ := []string{
		"UNRELATED=value",
		"S3_ACCOUNT_ZETA=zkey:zsecret",
		"S3_ACCOUNT_ADMIN=akey:asecret:with:colons",
		"S3_ACCOUNT_MY_APP=appkey:appsecret",
		"S3_ACCOUNT_MY_APP_BUCKETS= media , uploads, ,assets ",
		"S3_ACCOUNT_MY_APP_READONLY=TRUE",
		"S3_ACCOUNT_ORPHAN_BUCKETS=only-buckets",
		"S3_ACCOUNT_ORPHAN_READONLY=true",
		"S3_ACCOUNT_NOCOLON=missingcolon",
		"S3_ACCOUNT_EMPTYKEY=:secret",
		"S3_ACCOUNT_EMPTYSECRET=key:",
		"S3_ACCOUNT_=empty:name",
	}

	accounts := LoadFromEnviron(environ)
	require.Len(t, accounts, 3)

	assert.Equal(t, Account{
		Name:            "ADMIN",
		AccessKeyID:     "akey",
		SecretAccessKey: "asecret:with:colons",
	}, accounts[0])

	assert.Equal(t, Account{
		Name:            "MY_APP",
		AccessKeyID:     "appkey",
		SecretAccessKey: "appsecret",
		Buckets:         []string{"media", "uploads", "assets"},
		ReadOnly:        true,
	}, accounts[1])

	assert.Equal(t, Account{
		Name:            "ZETA",
		AccessKeyID:     "zkey",
		SecretAccessKey: "zsecret",
	}, accounts[2])
}

func TestLoadFromEnv(t *testing.T) {
	t.Setenv("S3_ACCOUNT_TESTUSER", "testkey:testsecret")
	t.Setenv("S3_ACCOUNT_TESTUSER_BUCKETS", "bucket-a, bucket-b")
	t.Setenv("S3_ACCOUNT_TESTUSER_READONLY", "true")

	accounts := LoadFromEnv()
	a := NewAuthenticator(accounts).FindByAccessKey("testkey")
	require.NotNil(t, a)
	assert.Equal(t, "TESTUSER", a.Name)
	assert.Equal(t, []string{"bucket-a", "bucket-b"}, a.Buckets)
	assert.True(t, a.ReadOnly)
}

func TestAccountPermissionsAndCloneSafety(t *testing.T) {
	accounts := []Account{
		{Name: "admin", AccessKeyID: "admin", SecretAccessKey: "s1"},
		{Name: "reader", AccessKeyID: "reader", SecretAccessKey: "s2", Buckets: []string{"public"}, ReadOnly: true},
	}

	authenticator := NewAuthenticator(accounts)
	// Mutating caller slice must not affect Authenticator state.
	accounts[1].Buckets[0] = "mutated"
	accounts[1].ReadOnly = false

	admin := authenticator.FindByAccessKey("admin")
	require.NotNil(t, admin)
	assert.True(t, admin.CanAccessBucket("anything"))
	assert.True(t, admin.CanWrite())

	reader := authenticator.FindByAccessKey("reader")
	require.NotNil(t, reader)
	assert.True(t, reader.CanAccessBucket("public"))
	assert.False(t, reader.CanAccessBucket("private"))
	assert.False(t, reader.CanWrite())
}

func TestVerifyRequestHeaderFormats(t *testing.T) {
	acc := Account{Name: "test", AccessKeyID: "AKID", SecretAccessKey: "secret"}
	authenticator := NewAuthenticator([]Account{acc})

	tests := []struct {
		name    string
		method  string
		format  string
		path    string
		query   url.Values
		headers http.Header
	}{
		{
			name:   "exaws style, no space after comma",
			method: http.MethodGet,
			format: "exaws",
			path:   "/bucket/key",
		},
		{
			name:   "aws sdk style, space after comma",
			method: http.MethodPut,
			format: "aws",
			path:   "/bucket/key",
		},
		{
			name:   "special characters and utf8 in URI path",
			method: http.MethodGet,
			format: "aws",
			path:   "/bucket/dir/my file+1 (café) 100%.txt",
		},
		{
			name:   "query params with empty value and duplicate keys",
			method: http.MethodPost,
			format: "aws",
			path:   "/bucket",
			query: url.Values{
				"delete": {""},
				"tag":    {"b", "a"},
				"prefix": {"my dir/"},
			},
		},
		{
			name:   "multi-value header and sequential whitespace normalization",
			method: http.MethodGet,
			format: "aws",
			path:   "/bucket/key",
			headers: http.Header{
				"X-Custom": {"  hello   world  ", "second   value"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := buildSignedRequest(t, acc, tt.method, tt.path, tt.query, tt.headers, "20240101T000000Z", tt.format)
			got := authenticator.VerifyRequest(r)
			require.NotNil(t, got)
			assert.Equal(t, "test", got.Name)
		})
	}
}

func TestVerifyRequestRejections(t *testing.T) {
	acc := Account{Name: "test", AccessKeyID: "AKID", SecretAccessKey: "secret"}
	authenticator := NewAuthenticator([]Account{acc})

	t.Run("tampered signature", func(t *testing.T) {
		r := buildSignedRequest(t, acc, http.MethodGet, "/bucket/key", nil, nil, "20240101T000000Z", "exaws")
		r.Header.Set("Authorization", strings.Replace(r.Header.Get("Authorization"), "Signature=", "Signature=0", 1))
		assert.Nil(t, authenticator.VerifyRequest(r))
	})

	t.Run("unknown access key", func(t *testing.T) {
		r := buildSignedRequest(t, acc, http.MethodGet, "/bucket/key", nil, nil, "20240101T000000Z", "exaws")
		r.Header.Set("Authorization", strings.Replace(r.Header.Get("Authorization"), "AKID", "WRONG", 1))
		assert.Nil(t, authenticator.VerifyRequest(r))
	})

	t.Run("wrong secret", func(t *testing.T) {
		other := Account{AccessKeyID: "AKID", SecretAccessKey: "other"}
		r := buildSignedRequest(t, other, http.MethodGet, "/bucket/key", nil, nil, "20240101T000000Z", "exaws")
		assert.Nil(t, authenticator.VerifyRequest(r))
	})

	t.Run("missing auth header", func(t *testing.T) {
		r := buildSignedRequest(t, acc, http.MethodGet, "/bucket/key", nil, nil, "20240101T000000Z", "exaws")
		r.Header.Del("Authorization")
		assert.Nil(t, authenticator.VerifyRequest(r))
	})

	t.Run("missing X-Amz-Date header", func(t *testing.T) {
		r := buildSignedRequest(t, acc, http.MethodGet, "/bucket/key", nil, nil, "20240101T000000Z", "aws")
		r.Header.Del("X-Amz-Date")
		assert.Nil(t, authenticator.VerifyRequest(r))
	})

	t.Run("mismatched dateStamp and X-Amz-Date", func(t *testing.T) {
		r := buildSignedRequest(t, acc, http.MethodGet, "/bucket/key", nil, nil, "20240101T000000Z", "aws")
		r.Header.Set("X-Amz-Date", "20240102T000000Z")
		assert.Nil(t, authenticator.VerifyRequest(r))
	})

	t.Run("invalid terminator in credential scope", func(t *testing.T) {
		r := buildSignedRequest(t, acc, http.MethodGet, "/bucket/key", nil, nil, "20240101T000000Z", "aws")
		r.Header.Set("Authorization", strings.Replace(r.Header.Get("Authorization"), "aws4_request", "bad_request", 1))
		assert.Nil(t, authenticator.VerifyRequest(r))
	})

	t.Run("duplicate Authorization parameter", func(t *testing.T) {
		r := buildSignedRequest(t, acc, http.MethodGet, "/bucket/key", nil, nil, "20240101T000000Z", "aws")
		r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=a, Credential=b, Signature=c")
		assert.Nil(t, authenticator.VerifyRequest(r))
	})

	t.Run("duplicate signed header", func(t *testing.T) {
		r := buildSignedRequest(t, acc, http.MethodGet, "/bucket/key", nil, nil, "20240101T000000Z", "aws")
		r.Header.Set("Authorization", strings.Replace(r.Header.Get("Authorization"), "SignedHeaders=host;", "SignedHeaders=host;host;", 1))
		assert.Nil(t, authenticator.VerifyRequest(r))
	})
}

func TestVerifyPresignedRequest(t *testing.T) {
	acc := Account{Name: "presign", AccessKeyID: "PKID", SecretAccessKey: "psecret"}
	signTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("valid presigned URL within expiry window", func(t *testing.T) {
		authAt := NewAuthenticator([]Account{acc}, WithClock(func() time.Time {
			return signTime.Add(5 * time.Minute)
		}))
		r := buildPresignedRequest(t, acc, http.MethodGet, "/bucket/my file+1.txt", url.Values{"response-content-type": {"text/plain"}}, signTime, 300)
		got := authAt.VerifyPresignedRequest(r)
		require.NotNil(t, got)
		assert.Equal(t, "presign", got.Name)
	})

	t.Run("valid presigned PUT URL within expiry window", func(t *testing.T) {
		authAt := NewAuthenticator([]Account{acc}, WithClock(func() time.Time {
			return signTime.Add(time.Minute)
		}))
		r := buildPresignedRequest(t, acc, http.MethodPut, "/bucket/upload.txt", nil, signTime, 300)
		got := authAt.VerifyPresignedRequest(r)
		require.NotNil(t, got)
		assert.Equal(t, "presign", got.Name)
	})

	t.Run("expired presigned URL rejected", func(t *testing.T) {
		authAfter := NewAuthenticator([]Account{acc}, WithClock(func() time.Time {
			return signTime.Add(301 * time.Second)
		}))
		r := buildPresignedRequest(t, acc, http.MethodGet, "/bucket/file.txt", nil, signTime, 300)
		assert.Nil(t, authAfter.VerifyPresignedRequest(r))
	})

	t.Run("rejects out-of-range expiry", func(t *testing.T) {
		authAt := NewAuthenticator([]Account{acc}, WithClock(func() time.Time { return signTime }))
		for _, exp := range []int{0, -5, maxPresignExpiry + 1} {
			r := buildPresignedRequest(t, acc, http.MethodGet, "/bucket/file.txt", nil, signTime, exp)
			assert.Nil(t, authAt.VerifyPresignedRequest(r), "expires=%d", exp)
		}
	})

	t.Run("rejects tampered signature", func(t *testing.T) {
		authAt := NewAuthenticator([]Account{acc}, WithClock(func() time.Time { return signTime }))
		r := buildPresignedRequest(t, acc, http.MethodGet, "/bucket/file.txt", nil, signTime, 300)
		q := r.URL.Query()
		q.Set("X-Amz-Signature", "0000")
		r.URL.RawQuery = q.Encode()
		assert.Nil(t, authAt.VerifyPresignedRequest(r))
	})

	t.Run("nil authenticator does not panic", func(t *testing.T) {
		var nilAuth *Authenticator
		r := buildPresignedRequest(t, acc, http.MethodGet, "/bucket/file.txt", nil, signTime, 300)
		assert.Nil(t, nilAuth.VerifyPresignedRequest(r))
	})
}

func TestAuthenticatorAuthenticate(t *testing.T) {
	req := &http.Request{
		Method: http.MethodGet,
		Host:   "localhost:9000",
		URL:    &url.URL{Path: "/bucket/key"},
		Header: make(http.Header),
	}

	// Disabled (nil or empty accounts) allows unauthenticated requests.
	var nilAuth *Authenticator
	acc, ok := nilAuth.Authenticate(req)
	assert.True(t, ok)
	assert.Nil(t, acc)

	emptyAuth := NewAuthenticator(nil)
	assert.False(t, emptyAuth.Enabled())
	acc, ok = emptyAuth.Authenticate(req)
	assert.True(t, ok)
	assert.Nil(t, acc)

	// Enabled rejects unauthenticated and accepts valid header or presigned requests.
	configured := Account{Name: "app", AccessKeyID: "AKID", SecretAccessKey: "secret"}
	signTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	enabledAuth := NewAuthenticator([]Account{configured}, WithClock(func() time.Time { return signTime }))
	assert.True(t, enabledAuth.Enabled())

	acc, ok = enabledAuth.Authenticate(req)
	assert.False(t, ok)
	assert.Nil(t, acc)

	signedReq := buildSignedRequest(t, configured, http.MethodGet, "/bucket/key", nil, nil, signTime.Format(amzDateFormat), "aws")
	acc, ok = enabledAuth.Authenticate(signedReq)
	assert.True(t, ok)
	require.NotNil(t, acc)
	assert.Equal(t, "app", acc.Name)

	presignedReq := buildPresignedRequest(t, configured, http.MethodGet, "/bucket/key", nil, signTime, 60)
	acc, ok = enabledAuth.Authenticate(presignedReq)
	assert.True(t, ok)
	require.NotNil(t, acc)
	assert.Equal(t, "app", acc.Name)
}
