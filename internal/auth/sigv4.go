package auth

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	sigV4Algorithm   = "AWS4-HMAC-SHA256"
	sigV4Terminator  = "aws4_request"
	amzDateFormat    = "20060102T150405Z"
	maxPresignExpiry = 604800 // 7 days in seconds
)

// Option configures an Authenticator.
type Option func(*Authenticator)

// WithClock overrides the clock used for presigned URL expiration checks.
func WithClock(now func() time.Time) Option {
	return func(a *Authenticator) {
		if now != nil {
			a.now = now
		}
	}
}

// Authenticator verifies incoming S3 requests against a fixed set of accounts.
type Authenticator struct {
	accounts    []Account
	byAccessKey map[string]*Account
	now         func() time.Time
}

// NewAuthenticator builds an Authenticator indexed by AccessKeyID.
// When accounts is empty, authentication is disabled and Authenticate allows all requests.
func NewAuthenticator(accounts []Account, opts ...Option) *Authenticator {
	a := &Authenticator{
		accounts:    make([]Account, len(accounts)),
		byAccessKey: make(map[string]*Account, len(accounts)),
		now:         time.Now,
	}
	for i, acc := range accounts {
		a.accounts[i] = acc.clone()
	}
	for i := range a.accounts {
		if _, exists := a.byAccessKey[a.accounts[i].AccessKeyID]; !exists {
			a.byAccessKey[a.accounts[i].AccessKeyID] = &a.accounts[i]
		}
	}
	for _, opt := range opts {
		if opt != nil {
			opt(a)
		}
	}
	return a
}

// Enabled reports whether authentication is active (at least one account is configured).
func (a *Authenticator) Enabled() bool {
	return a != nil && len(a.accounts) > 0
}

// FindByAccessKey returns the account matching accessKeyID, or nil if not found.
func (a *Authenticator) FindByAccessKey(accessKeyID string) *Account {
	if a == nil {
		return nil
	}
	return a.byAccessKey[accessKeyID]
}

// Authenticate verifies r using SigV4 Authorization headers or presigned query parameters.
// When authentication is disabled, it returns (nil, true).
func (a *Authenticator) Authenticate(r *http.Request) (*Account, bool) {
	if !a.Enabled() {
		return nil, true
	}
	if account := a.VerifyRequest(r); account != nil {
		return account, true
	}
	if r.URL.Query().Has("X-Amz-Algorithm") {
		if account := a.VerifyPresignedRequest(r); account != nil {
			return account, true
		}
	}
	return nil, false
}

// VerifyRequest verifies an AWS Signature V4 Authorization header request.
// Returns the matching account or nil if authentication fails.
func (a *Authenticator) VerifyRequest(r *http.Request) *Account {
	authHeader := r.Header.Get("Authorization")
	credential, signedHeaders, signature, ok := parseAuthHeader(authHeader)
	if !ok {
		return nil
	}

	amzDate := r.Header.Get("X-Amz-Date")
	if amzDate == "" {
		return nil
	}

	payloadHash := r.Header.Get("X-Amz-Content-Sha256")
	if payloadHash == "" {
		payloadHash = "UNSIGNED-PAYLOAD"
	}

	return a.verifySigV4(r, sigV4Input{
		credential:    credential,
		signedHeaders: signedHeaders,
		signature:     signature,
		amzDate:       amzDate,
		payloadHash:   payloadHash,
	})
}

// VerifyPresignedRequest verifies an AWS Signature V4 presigned URL request.
// Returns the matching account or nil if authentication fails or the URL has expired.
func (a *Authenticator) VerifyPresignedRequest(r *http.Request) *Account {
	if a == nil {
		return nil
	}
	query := r.URL.Query()
	if query.Get("X-Amz-Algorithm") != sigV4Algorithm {
		return nil
	}

	credential := query.Get("X-Amz-Credential")
	signedHeaders := query.Get("X-Amz-SignedHeaders")
	signature := query.Get("X-Amz-Signature")
	amzDate := query.Get("X-Amz-Date")
	expiresStr := query.Get("X-Amz-Expires")

	if credential == "" || signedHeaders == "" || signature == "" || amzDate == "" || expiresStr == "" {
		return nil
	}

	expires, err := strconv.Atoi(expiresStr)
	if err != nil || expires < 1 || expires > maxPresignExpiry {
		return nil
	}

	signTime, err := time.Parse(amzDateFormat, amzDate)
	if err != nil {
		return nil
	}
	if a.now().After(signTime.Add(time.Duration(expires) * time.Second)) {
		return nil
	}

	return a.verifySigV4(r, sigV4Input{
		credential:    credential,
		signedHeaders: signedHeaders,
		signature:     signature,
		amzDate:       amzDate,
		payloadHash:   "UNSIGNED-PAYLOAD",
		excludeQuery:  "X-Amz-Signature",
	})
}

type sigV4Input struct {
	credential    string
	signedHeaders string
	signature     string
	amzDate       string
	payloadHash   string
	excludeQuery  string
}

type credentialScope struct {
	accessKeyID string
	dateStamp   string
	region      string
	service     string
}

func (a *Authenticator) verifySigV4(r *http.Request, in sigV4Input) *Account {
	if _, err := time.Parse(amzDateFormat, in.amzDate); err != nil {
		return nil
	}

	cred, ok := parseCredentialScope(in.credential, in.amzDate[:8])
	if !ok {
		return nil
	}

	account := a.FindByAccessKey(cred.accessKeyID)
	if account == nil {
		return nil
	}

	canonicalHeaders, signedHeaders, ok := buildCanonicalHeaders(r, in.signedHeaders)
	if !ok {
		return nil
	}

	canonicalRequest := fmt.Sprintf("%s\n%s\n%s\n%s\n%s\n%s",
		r.Method,
		canonicalURI(r.URL.Path),
		buildCanonicalQueryString(r.URL.Query(), in.excludeQuery),
		canonicalHeaders,
		signedHeaders,
		in.payloadHash,
	)

	scope := fmt.Sprintf("%s/%s/%s/%s", cred.dateStamp, cred.region, cred.service, sigV4Terminator)
	stringToSign := fmt.Sprintf("%s\n%s\n%s\n%s",
		sigV4Algorithm,
		in.amzDate,
		scope,
		sha256Hex([]byte(canonicalRequest)),
	)

	signingKey := deriveSigningKey(account.SecretAccessKey, cred.dateStamp, cred.region, cred.service)
	expectedSig := hex.EncodeToString(hmacSHA256(signingKey, []byte(stringToSign)))

	if !hmac.Equal([]byte(expectedSig), []byte(in.signature)) {
		return nil
	}

	return account
}

// parseAuthHeader parses an Authorization header of the form:
//
//	AWS4-HMAC-SHA256 Credential=..., SignedHeaders=..., Signature=...
//
// Some clients (e.g. ExAws) omit spaces after commas, so parts are split on "," and trimmed.
func parseAuthHeader(header string) (credential, signedHeaders, signature string, ok bool) {
	content, hasPrefix := strings.CutPrefix(header, sigV4Algorithm+" ")
	if !hasPrefix {
		return "", "", "", false
	}

	parts := strings.Split(content, ",")
	if len(parts) != 3 {
		return "", "", "", false
	}

	for _, part := range parts {
		k, v, found := strings.Cut(strings.TrimSpace(part), "=")
		if !found || v == "" {
			return "", "", "", false
		}
		switch k {
		case "Credential":
			if credential != "" {
				return "", "", "", false
			}
			credential = v
		case "SignedHeaders":
			if signedHeaders != "" {
				return "", "", "", false
			}
			signedHeaders = v
		case "Signature":
			if signature != "" {
				return "", "", "", false
			}
			signature = v
		default:
			return "", "", "", false
		}
	}

	if credential == "" || signedHeaders == "" || signature == "" {
		return "", "", "", false
	}
	return credential, signedHeaders, signature, true
}

func parseCredentialScope(raw, expectedDateStamp string) (credentialScope, bool) {
	parts := strings.Split(raw, "/")
	if len(parts) != 5 {
		return credentialScope{}, false
	}
	if parts[0] == "" || parts[1] != expectedDateStamp || parts[2] == "" || parts[3] == "" || parts[4] != sigV4Terminator {
		return credentialScope{}, false
	}
	return credentialScope{
		accessKeyID: parts[0],
		dateStamp:   parts[1],
		region:      parts[2],
		service:     parts[3],
	}, true
}

func buildCanonicalHeaders(r *http.Request, signedHeadersStr string) (canonicalHeaders, signedHeaders string, ok bool) {
	rawHeaders := strings.Split(signedHeadersStr, ";")
	headers := make([]string, 0, len(rawHeaders))
	for _, h := range rawHeaders {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			return "", "", false
		}
		headers = append(headers, h)
	}
	slices.Sort(headers)

	var sb strings.Builder
	for i, h := range headers {
		if i > 0 && headers[i-1] == h {
			return "", "", false
		}
		var val string
		if h == "host" {
			host := r.Host
			if host == "" && r.URL != nil {
				host = r.URL.Host
			}
			val = normalizeHeaderValue(host)
		} else if vals := r.Header.Values(h); len(vals) > 0 {
			norm := make([]string, len(vals))
			for j, v := range vals {
				norm[j] = normalizeHeaderValue(v)
			}
			val = strings.Join(norm, ",")
		}
		sb.WriteString(h)
		sb.WriteByte(':')
		sb.WriteString(val)
		sb.WriteByte('\n')
	}

	return sb.String(), strings.Join(headers, ";"), true
}

// normalizeHeaderValue trims leading/trailing whitespace and collapses sequential
// internal spaces per the AWS SigV4 Trimall specification.
func normalizeHeaderValue(v string) string {
	v = strings.TrimSpace(v)
	var sb strings.Builder
	sb.Grow(len(v))
	inSpace := false
	for i := 0; i < len(v); i++ {
		if v[i] == ' ' {
			if !inSpace {
				sb.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		inSpace = false
		sb.WriteByte(v[i])
	}
	return sb.String()
}

func canonicalURI(path string) string {
	if path == "" {
		return "/"
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return uriEncodePath(path)
}

func buildCanonicalQueryString(query url.Values, excludeKey string) string {
	if len(query) == 0 {
		return ""
	}

	type queryParam struct {
		key string
		val string
	}

	params := make([]queryParam, 0, len(query))
	for k, vals := range query {
		if excludeKey != "" && k == excludeKey {
			continue
		}
		encKey := uriEncode(k)
		for _, v := range vals {
			params = append(params, queryParam{key: encKey, val: uriEncode(v)})
		}
	}
	if len(params) == 0 {
		return ""
	}

	slices.SortFunc(params, func(a, b queryParam) int {
		return cmp.Or(cmp.Compare(a.key, b.key), cmp.Compare(a.val, b.val))
	})

	var sb strings.Builder
	for i, p := range params {
		if i > 0 {
			sb.WriteByte('&')
		}
		sb.WriteString(p.key)
		sb.WriteByte('=')
		sb.WriteString(p.val)
	}
	return sb.String()
}

func deriveSigningKey(secret, dateStamp, region, service string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secret), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(region))
	kService := hmacSHA256(kRegion, []byte(service))
	return hmacSHA256(kService, []byte(sigV4Terminator))
}

func hmacSHA256(key, data []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write(data)
	return h.Sum(nil)
}

func sha256Hex(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

func uriEncode(s string) string {
	return uriEncodeWithSlash(s, false)
}

func uriEncodePath(s string) string {
	return uriEncodeWithSlash(s, true)
}

func uriEncodeWithSlash(s string, keepSlash bool) string {
	const hexDigits = "0123456789ABCDEF"
	var buf strings.Builder
	buf.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if isUnreserved(c) || (keepSlash && c == '/') {
			buf.WriteByte(c)
		} else {
			buf.WriteByte('%')
			buf.WriteByte(hexDigits[c>>4])
			buf.WriteByte(hexDigits[c&0x0F])
		}
	}
	return buf.String()
}

func isUnreserved(c byte) bool {
	return (c >= 'A' && c <= 'Z') ||
		(c >= 'a' && c <= 'z') ||
		(c >= '0' && c <= '9') ||
		c == '-' || c == '_' || c == '.' || c == '~'
}
