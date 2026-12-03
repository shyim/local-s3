package ui

import (
	"fmt"
	"net/url"
	"strings"
)

type Crumb struct {
	Name   string
	Path   string
	IsLast bool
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
