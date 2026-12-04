package ui

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

const maxCursorHistory = 100

type Crumb struct {
	Name   string
	Path   string
	IsLast bool
}

type browsePagination struct {
	Page     int
	FirstURL string
	PrevURL  string
	NextURL  string
}

func (p browsePagination) Active() bool {
	return p.PrevURL != "" || p.NextURL != ""
}

func buildCrumbs(prefix string) []Crumb {
	prefix = strings.Trim(prefix, "/")
	if prefix == "" {
		return nil
	}
	parts := strings.Split(prefix, "/")

	crumbs := make([]Crumb, 0, len(parts))
	for i, part := range parts {
		crumbs = append(crumbs, Crumb{
			Name:   part,
			Path:   strings.Join(parts[:i+1], "/") + "/",
			IsLast: i == len(parts)-1,
		})
	}
	return crumbs
}

func displayName(key, prefix string) string {
	name := strings.TrimPrefix(key, prefix)
	name = strings.TrimSuffix(name, "/")
	return name
}

func formatSize(size int64) string {
	if size == 0 {
		return "0 B"
	}

	units := []string{"B", "KB", "MB", "GB", "TB"}
	fSize := float64(size)
	unitIdx := 0

	for fSize >= 1024 && unitIdx < len(units)-1 {
		fSize /= 1024
		unitIdx++
	}

	if unitIdx == 0 {
		return fmt.Sprintf("%d B", size)
	}
	return fmt.Sprintf("%.1f %s", fSize, units[unitIdx])
}

func escapePathSegments(p string) string {
	parts := strings.Split(p, "/")
	for i, seg := range parts {
		parts[i] = url.PathEscape(seg)
	}
	return strings.Join(parts, "/")
}

func bucketURL(bucket string) string {
	return "/_ui/bucket/" + url.PathEscape(bucket)
}

func browseURL(bucket, prefix string) string {
	prefix = strings.Trim(prefix, "/")
	if prefix == "" {
		return bucketURL(bucket)
	}
	return bucketURL(bucket) + "/browse/" + escapePathSegments(prefix)
}

func objectURL(bucket, key string) string {
	return bucketURL(bucket) + "/object/" + escapePathSegments(key)
}

func browsePageURL(bucket, prefix, after string, prevHistory []string) string {
	base := browseURL(bucket, prefix)
	if after == "" {
		return base
	}
	q := url.Values{}
	q.Set("after", after)
	if encoded := encodeCursorHistory(prevHistory); encoded != "" {
		q.Set("prev", encoded)
	}
	return base + "?" + q.Encode()
}

func buildPagination(bucket, prefix, after, rawPrev string, isTruncated bool, lastKey string) browsePagination {
	if after == "" {
		p := browsePagination{Page: 1}
		if isTruncated && lastKey != "" {
			p.NextURL = browsePageURL(bucket, prefix, lastKey, nil)
		}
		return p
	}

	history := decodeCursorHistory(rawPrev)
	p := browsePagination{
		Page: len(history) + 2,
	}
	if p.Page > 2 {
		p.FirstURL = browseURL(bucket, prefix)
	}
	if len(history) == 0 {
		p.PrevURL = browseURL(bucket, prefix)
	} else {
		p.PrevURL = browsePageURL(bucket, prefix, history[len(history)-1], history[:len(history)-1])
	}

	if isTruncated && lastKey != "" {
		nextHistory := append(slices.Clone(history), after)
		if len(nextHistory) > maxCursorHistory {
			nextHistory = nextHistory[len(nextHistory)-maxCursorHistory:]
		}
		p.NextURL = browsePageURL(bucket, prefix, lastKey, nextHistory)
	}
	return p
}

func encodeCursorHistory(history []string) string {
	if len(history) == 0 {
		return ""
	}
	encoded := make([]string, 0, len(history))
	for _, cursor := range history {
		if cursor == "" {
			continue
		}
		encoded = append(encoded, base64.RawURLEncoding.EncodeToString([]byte(cursor)))
	}
	return strings.Join(encoded, ".")
}

func decodeCursorHistory(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ".")
	if len(parts) > maxCursorHistory {
		parts = parts[len(parts)-maxCursorHistory:]
	}
	history := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			continue
		}
		b, err := base64.RawURLEncoding.DecodeString(part)
		if err != nil || len(b) == 0 {
			return nil
		}
		history = append(history, string(b))
	}
	return history
}
