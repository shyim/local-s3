package s3

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/shyim/local-s3/internal/storage"
)

// evalPreconditions evaluates RFC 9110 / S3 conditional read headers in spec order:
// If-Match -> If-Unmodified-Since -> If-None-Match -> If-Modified-Since.
// It returns 0 to continue normally, 304 for Not Modified, or 412 for Precondition Failed.
func evalPreconditions(r *http.Request, info *storage.ObjectInfo) int {
	modTime := info.LastModified.UTC().Truncate(time.Second)

	if im := strings.TrimSpace(r.Header.Get("If-Match")); im != "" {
		if !matchETagHeader(im, info.ETag, false) {
			return http.StatusPreconditionFailed
		}
	} else if ius := strings.TrimSpace(r.Header.Get("If-Unmodified-Since")); ius != "" {
		if t, err := http.ParseTime(ius); err == nil && modTime.After(t) {
			return http.StatusPreconditionFailed
		}
	}

	if inm := strings.TrimSpace(r.Header.Get("If-None-Match")); inm != "" {
		if matchETagHeader(inm, info.ETag, true) {
			return http.StatusNotModified
		}
	} else if ims := strings.TrimSpace(r.Header.Get("If-Modified-Since")); ims != "" {
		if t, err := http.ParseTime(ims); err == nil && !modTime.After(t) {
			return http.StatusNotModified
		}
	}

	return 0
}

// evalCopyPreconditions evaluates X-Amz-Copy-Source-If-* headers against srcInfo.
// It returns true if the copy should proceed, or false to respond with 412 PreconditionFailed.
func evalCopyPreconditions(r *http.Request, srcInfo *storage.ObjectInfo) bool {
	modTime := srcInfo.LastModified.UTC().Truncate(time.Second)

	if im := strings.TrimSpace(r.Header.Get("X-Amz-Copy-Source-If-Match")); im != "" {
		if !matchETagHeader(im, srcInfo.ETag, false) {
			return false
		}
	} else if ius := strings.TrimSpace(r.Header.Get("X-Amz-Copy-Source-If-Unmodified-Since")); ius != "" {
		if t, err := http.ParseTime(ius); err == nil && modTime.After(t) {
			return false
		}
	}

	if inm := strings.TrimSpace(r.Header.Get("X-Amz-Copy-Source-If-None-Match")); inm != "" {
		if matchETagHeader(inm, srcInfo.ETag, true) {
			return false
		}
	} else if ims := strings.TrimSpace(r.Header.Get("X-Amz-Copy-Source-If-Modified-Since")); ims != "" {
		if t, err := http.ParseTime(ims); err == nil && !modTime.After(t) {
			return false
		}
	}

	return true
}

// checkIfRange reports whether a Range header should be honored given an optional If-Range header.
func checkIfRange(r *http.Request, info *storage.ObjectInfo) bool {
	ir := strings.TrimSpace(r.Header.Get("If-Range"))
	if ir == "" {
		return true
	}
	if t, err := http.ParseTime(ir); err == nil {
		return info.LastModified.UTC().Truncate(time.Second).Equal(t.UTC())
	}
	return matchETagHeader(ir, info.ETag, false)
}

// matchETagHeader checks whether header (comma-separated ETags or "*") matches rawETag.
// Both quoted ("<etag>") and unquoted (<etag>) values are accepted, matching AWS S3.
func matchETagHeader(header, rawETag string, allowWeak bool) bool {
	for item := range strings.SplitSeq(header, ",") {
		cand := strings.TrimSpace(item)
		if cand == "" {
			continue
		}
		if cand == "*" {
			return true
		}
		if after, isWeak := strings.CutPrefix(cand, "W/"); isWeak {
			if !allowWeak {
				continue
			}
			cand = after
		}
		if len(cand) >= 2 && cand[0] == '"' && cand[len(cand)-1] == '"' {
			cand = cand[1 : len(cand)-1]
		}
		if cand == rawETag {
			return true
		}
	}
	return false
}

// parseByteRange parses a single S3 byte-range header ("bytes=start-end", "bytes=start-", "bytes=-suffix").
// If validSyntax is false (unknown unit, malformed syntax, or multi-range), callers should ignore
// the Range header and serve the full object (200 OK).
// If validSyntax is true and satisfiable is false, callers should return 416 InvalidRange.
func parseByteRange(header string, size int64) (start, length int64, validSyntax, satisfiable bool) {
	spec, ok := strings.CutPrefix(header, "bytes=")
	if !ok || strings.Contains(spec, ",") {
		return 0, 0, false, false
	}
	spec = strings.TrimSpace(spec)
	startStr, endStr, ok := strings.Cut(spec, "-")
	if !ok || (startStr == "" && endStr == "") {
		return 0, 0, false, false
	}

	// Suffix range: bytes=-<suffix>
	if startStr == "" {
		suffix, err := strconv.ParseInt(endStr, 10, 64)
		if err != nil || suffix < 0 {
			return 0, 0, false, false
		}
		if suffix == 0 || size == 0 {
			return 0, 0, true, false
		}
		if suffix >= size {
			return 0, size, true, true
		}
		return size - suffix, suffix, true, true
	}

	s, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil || s < 0 {
		return 0, 0, false, false
	}

	// Open-ended range: bytes=<start>-
	if endStr == "" {
		if s >= size {
			return 0, 0, true, false
		}
		return s, size - s, true, true
	}

	// Closed range: bytes=<start>-<end>
	e, err := strconv.ParseInt(endStr, 10, 64)
	if err != nil || e < 0 || s > e {
		return 0, 0, false, false
	}
	if s >= size {
		return 0, 0, true, false
	}
	if e >= size {
		e = size - 1
	}
	return s, e - s + 1, true, true
}

// parseCopySourceRange parses an X-Amz-Copy-Source-Range header ("bytes=first-last").
// Per AWS S3 UploadPartCopy semantics, both endpoints are required and must satisfy
// 0 <= first <= last < size.
func parseCopySourceRange(header string, size int64) (first, length int64, validSyntax, inBounds bool) {
	spec, ok := strings.CutPrefix(strings.TrimSpace(header), "bytes=")
	if !ok {
		return 0, 0, false, false
	}
	firstStr, lastStr, ok := strings.Cut(strings.TrimSpace(spec), "-")
	if !ok || firstStr == "" || lastStr == "" {
		return 0, 0, false, false
	}
	f, err1 := strconv.ParseInt(firstStr, 10, 64)
	l, err2 := strconv.ParseInt(lastStr, 10, 64)
	if err1 != nil || err2 != nil || f < 0 || l < 0 || f > l {
		return 0, 0, false, false
	}
	if size == 0 || f >= size || l >= size {
		return 0, 0, true, false
	}
	return f, l - f + 1, true, true
}
