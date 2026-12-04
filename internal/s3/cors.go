package s3

import (
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
)

const defaultCORSMaxAge = 3600

var (
	defaultCORSMethods = []string{
		http.MethodGet,
		http.MethodPut,
		http.MethodPost,
		http.MethodDelete,
		http.MethodHead,
	}
	defaultCORSHeaders = []string{"*"}
	defaultCORSExpose  = []string{
		"ETag",
		"Content-Length",
		"Content-Type",
		"Content-Range",
		"Accept-Ranges",
		"Last-Modified",
		"X-Amz-Checksum-Crc32",
		"X-Amz-Checksum-Crc32c",
		"X-Amz-Checksum-Crc64nvme",
		"X-Amz-Checksum-Sha1",
		"X-Amz-Checksum-Sha256",
	}
)

// CORSConfig configures Cross-Origin Resource Sharing for S3 API endpoints.
// When AllowedOrigins is empty, CORS is disabled.
type CORSConfig struct {
	AllowedOrigins   []string
	AllowedMethods   []string
	AllowedHeaders   []string
	ExposeHeaders    []string
	MaxAge           int
	AllowCredentials bool
}

// Enabled reports whether at least one allowed origin is configured.
func (c CORSConfig) Enabled() bool {
	return len(c.AllowedOrigins) > 0
}

// LoadCORSFromEnv loads CORS settings from the process environment.
//
//	S3_CORS_ALLOWED_ORIGINS=http://localhost:3000,https://*.example.com (or "*")
//	S3_CORS_ALLOWED_METHODS=GET,PUT,POST,DELETE,HEAD  (optional)
//	S3_CORS_ALLOWED_HEADERS=*                         (optional)
//	S3_CORS_EXPOSE_HEADERS=ETag,...                   (optional)
//	S3_CORS_MAX_AGE=3600                              (optional)
//	S3_CORS_ALLOW_CREDENTIALS=true                    (optional)
func LoadCORSFromEnv() CORSConfig {
	return LoadCORSFromEnviron(os.Environ())
}

// LoadCORSFromEnviron parses CORSConfig from an os.Environ-formatted slice.
func LoadCORSFromEnviron(environ []string) CORSConfig {
	env := make(map[string]string)
	for _, entry := range environ {
		k, v, ok := strings.Cut(entry, "=")
		if ok && strings.HasPrefix(k, "S3_CORS_") {
			env[k] = v
		}
	}

	origins := parseCSV(env["S3_CORS_ALLOWED_ORIGINS"])
	if len(origins) == 0 {
		return CORSConfig{}
	}

	cfg := CORSConfig{
		AllowedOrigins:   origins,
		AllowedMethods:   parseCSV(env["S3_CORS_ALLOWED_METHODS"]),
		AllowedHeaders:   parseCSV(env["S3_CORS_ALLOWED_HEADERS"]),
		ExposeHeaders:    parseCSV(env["S3_CORS_EXPOSE_HEADERS"]),
		MaxAge:           defaultCORSMaxAge,
		AllowCredentials: strings.EqualFold(strings.TrimSpace(env["S3_CORS_ALLOW_CREDENTIALS"]), "true"),
	}

	if rawMaxAge := strings.TrimSpace(env["S3_CORS_MAX_AGE"]); rawMaxAge != "" {
		if n, err := strconv.Atoi(rawMaxAge); err == nil && n >= 0 {
			cfg.MaxAge = n
		}
	}
	return cfg
}

type corsPolicy struct {
	allowedOrigins   []string
	allowedMethods   []string
	allowedHeaders   []string
	allowAllHeaders  bool
	exposeHeaderStr  string
	methodsHeaderStr string
	maxAgeStr        string
	allowCredentials bool
}

func newCORSPolicy(cfg CORSConfig) *corsPolicy {
	if !cfg.Enabled() {
		return nil
	}

	methods := cfg.AllowedMethods
	if len(methods) == 0 {
		methods = defaultCORSMethods
	}
	normMethods := make([]string, 0, len(methods))
	for _, m := range methods {
		if m = strings.ToUpper(strings.TrimSpace(m)); m != "" && !slices.Contains(normMethods, m) {
			normMethods = append(normMethods, m)
		}
	}

	headers := cfg.AllowedHeaders
	if len(headers) == 0 {
		headers = defaultCORSHeaders
	}
	normHeaders := make([]string, 0, len(headers))
	allowAllHeaders := false
	for _, h := range headers {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			continue
		}
		if h == "*" {
			allowAllHeaders = true
		}
		if !slices.Contains(normHeaders, h) {
			normHeaders = append(normHeaders, h)
		}
	}

	expose := cfg.ExposeHeaders
	if len(expose) == 0 {
		expose = defaultCORSExpose
	}

	maxAge := cfg.MaxAge
	if maxAge < 0 {
		maxAge = 0
	}
	maxAgeStr := ""
	if maxAge > 0 {
		maxAgeStr = strconv.Itoa(maxAge)
	}

	return &corsPolicy{
		allowedOrigins:   slices.Clone(cfg.AllowedOrigins),
		allowedMethods:   normMethods,
		allowedHeaders:   normHeaders,
		allowAllHeaders:  allowAllHeaders,
		exposeHeaderStr:  strings.Join(expose, ", "),
		methodsHeaderStr: strings.Join(normMethods, ", "),
		maxAgeStr:        maxAgeStr,
		allowCredentials: cfg.AllowCredentials,
	}
}

// apply applies CORS headers for actual requests and handles OPTIONS preflight
// requests. It returns true when the request was fully handled (preflight).
func (p *corsPolicy) apply(w http.ResponseWriter, r *http.Request) bool {
	if p == nil {
		return false
	}

	w.Header().Add("Vary", "Origin")

	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return false
	}

	isPreflight := r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != ""
	if isPreflight {
		w.Header().Add("Vary", "Access-Control-Request-Method")
		w.Header().Add("Vary", "Access-Control-Request-Headers")

		allowOrigin, ok := p.matchOrigin(origin)
		if !ok {
			writeError(w, r, http.StatusForbidden, "AccessDenied", "CORSResponse: This CORS request is not allowed.")
			return true
		}

		reqMethod := strings.ToUpper(strings.TrimSpace(r.Header.Get("Access-Control-Request-Method")))
		if !slices.Contains(p.allowedMethods, reqMethod) {
			writeError(w, r, http.StatusForbidden, "AccessDenied", "CORSResponse: This CORS request is not allowed.")
			return true
		}

		reqHeaders := parseCSV(r.Header.Get("Access-Control-Request-Headers"))
		if !p.headersAllowed(reqHeaders) {
			writeError(w, r, http.StatusForbidden, "AccessDenied", "CORSResponse: This CORS request is not allowed.")
			return true
		}

		w.Header().Set("Access-Control-Allow-Origin", allowOrigin)
		if p.allowCredentials {
			w.Header().Set("Access-Control-Allow-Credentials", "true")
		}
		w.Header().Set("Access-Control-Allow-Methods", p.methodsHeaderStr)
		if len(reqHeaders) > 0 {
			w.Header().Set("Access-Control-Allow-Headers", strings.Join(reqHeaders, ", "))
		}
		if p.maxAgeStr != "" {
			w.Header().Set("Access-Control-Max-Age", p.maxAgeStr)
		}
		w.WriteHeader(http.StatusNoContent)
		return true
	}

	// Actual CORS request
	if allowOrigin, ok := p.matchOrigin(origin); ok {
		w.Header().Set("Access-Control-Allow-Origin", allowOrigin)
		if p.allowCredentials {
			w.Header().Set("Access-Control-Allow-Credentials", "true")
		}
		if p.exposeHeaderStr != "" {
			w.Header().Set("Access-Control-Expose-Headers", p.exposeHeaderStr)
		}
	}
	return false
}

func (p *corsPolicy) matchOrigin(origin string) (string, bool) {
	for _, pattern := range p.allowedOrigins {
		if pattern == "*" {
			if p.allowCredentials {
				return origin, true
			}
			return "*", true
		}
		if originMatchesPattern(pattern, origin) {
			return origin, true
		}
	}
	return "", false
}

func (p *corsPolicy) headersAllowed(reqHeaders []string) bool {
	if p.allowAllHeaders || len(reqHeaders) == 0 {
		return true
	}
	for _, h := range reqHeaders {
		if !slices.Contains(p.allowedHeaders, strings.ToLower(h)) {
			return false
		}
	}
	return true
}

// originMatchesPattern supports exact origin matching and AWS S3 single-wildcard
// patterns such as "http://localhost:*" or "https://*.example.com".
func originMatchesPattern(pattern, origin string) bool {
	if pattern == origin {
		return true
	}
	prefix, suffix, hasWildcard := strings.Cut(pattern, "*")
	if !hasWildcard || strings.Contains(suffix, "*") {
		return false
	}
	return len(origin) >= len(prefix)+len(suffix) &&
		strings.HasPrefix(origin, prefix) &&
		strings.HasSuffix(origin, suffix)
}

func parseCSV(raw string) []string {
	if raw == "" {
		return nil
	}
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}
