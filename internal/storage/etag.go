package storage

import (
	"crypto/md5"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const defaultETagCacheSize = 10_000

type etagKey struct {
	bucket string
	key    string
}

type etagEntry struct {
	size        int64
	modTimeNano int64
	etag        string
}

type etagCache struct {
	mu      sync.RWMutex
	maxSize int
	entries map[etagKey]etagEntry
}

func newETagCache(maxSize int) *etagCache {
	return &etagCache{
		maxSize: maxSize,
		entries: make(map[etagKey]etagEntry),
	}
}

func (c *etagCache) get(bucket, key string, size int64, modTime time.Time) (string, bool) {
	c.mu.RLock()
	entry, ok := c.entries[etagKey{bucket: bucket, key: key}]
	c.mu.RUnlock()
	if !ok || entry.size != size || entry.modTimeNano != modTime.UnixNano() {
		return "", false
	}
	return entry.etag, true
}

func (c *etagCache) set(bucket, key string, size int64, modTime time.Time, etag string) {
	c.mu.Lock()
	if len(c.entries) >= c.maxSize {
		clear(c.entries)
	}
	c.entries[etagKey{bucket: bucket, key: key}] = etagEntry{
		size:        size,
		modTimeNano: modTime.UnixNano(),
		etag:        etag,
	}
	c.mu.Unlock()
}

func (c *etagCache) delete(bucket, key string) {
	c.mu.Lock()
	delete(c.entries, etagKey{bucket: bucket, key: key})
	c.mu.Unlock()
}

func (c *etagCache) deleteBucket(bucket string) {
	c.mu.Lock()
	for k := range c.entries {
		if k.bucket == bucket {
			delete(c.entries, k)
		}
	}
	c.mu.Unlock()
}

func computeETagFromReader(r io.Reader) (string, error) {
	h := md5.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (s *Storage) getOrComputeETag(bucket string, bucketRoot *os.Root, key string, size int64, modTime time.Time) (string, error) {
	if etag, ok := s.etagCache.get(bucket, key, size, modTime); ok {
		return etag, nil
	}

	f, err := bucketRoot.Open(filepath.FromSlash(key))
	if err != nil {
		if isNotFound(err) {
			return "", ErrObjectNotFound
		}
		return "", err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", ErrObjectNotFound
	}

	etag, err := computeETagFromReader(f)
	if err != nil {
		return "", err
	}
	s.etagCache.set(bucket, key, info.Size(), info.ModTime(), etag)
	return etag, nil
}
