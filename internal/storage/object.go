package storage

import (
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ListObjects lists objects and common prefixes inside bucket matching opts.
func (s *Storage) ListObjects(bucket string, opts ListOptions) (*ListResult, error) {
	if err := ValidateBucket(bucket); err != nil {
		return nil, err
	}

	bucketRoot, err := s.openBucket(bucket)
	if err != nil {
		return nil, err
	}
	defer func() { _ = bucketRoot.Close() }()

	var objects []ObjectInfo
	var commonPrefixes []string
	prefixSet := make(map[string]bool)

	err = fs.WalkDir(bucketRoot.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if p == "." {
			return nil
		}

		if d.IsDir() {
			dirPrefix := p + "/"
			// Skip subtrees that cannot possibly contain keys matching opts.Prefix.
			if opts.Prefix != "" && !strings.HasPrefix(dirPrefix, opts.Prefix) && !strings.HasPrefix(opts.Prefix, dirPrefix) {
				return fs.SkipDir
			}
			// Skip subtrees strictly before opts.StartAfter when StartAfter cannot lie inside dirPrefix.
			if opts.StartAfter != "" && dirPrefix < opts.StartAfter && !strings.HasPrefix(opts.StartAfter, dirPrefix) {
				return fs.SkipDir
			}
			// If every key inside this directory maps to an already-recorded or skipped common prefix, skip it.
			if opts.Delimiter != "" && strings.HasPrefix(dirPrefix, opts.Prefix) {
				afterPrefix := dirPrefix[len(opts.Prefix):]
				if idx := strings.Index(afterPrefix, opts.Delimiter); idx >= 0 {
					cp := opts.Prefix + afterPrefix[:idx+len(opts.Delimiter)]
					if prefixSet[cp] || (opts.StartAfter != "" && cp <= opts.StartAfter) {
						return fs.SkipDir
					}
				}
			}
			return nil
		}

		var info fs.FileInfo
		switch {
		case d.Type().IsRegular():
			info, err = d.Info()
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
		case d.Type()&fs.ModeSymlink != 0:
			// Resolve symlink strictly within bucketRoot; skip broken, escaping, or non-regular targets.
			var ok bool
			info, ok = resolveSymlinkTarget(bucketRoot, p)
			if !ok {
				return nil
			}
		default:
			return nil
		}

		if opts.Prefix != "" && !strings.HasPrefix(p, opts.Prefix) {
			return nil
		}

		if opts.Delimiter != "" {
			afterPrefix := p[len(opts.Prefix):]
			if idx := strings.Index(afterPrefix, opts.Delimiter); idx >= 0 {
				cp := opts.Prefix + afterPrefix[:idx+len(opts.Delimiter)]
				if opts.StartAfter != "" && cp <= opts.StartAfter {
					return nil
				}
				if !prefixSet[cp] {
					prefixSet[cp] = true
					commonPrefixes = append(commonPrefixes, cp)
				}
				return nil
			}
		}

		if opts.StartAfter != "" && p <= opts.StartAfter {
			return nil
		}

		objects = append(objects, ObjectInfo{
			Key:          p,
			Size:         info.Size(),
			LastModified: info.ModTime(),
			ContentType:  detectContentType(p),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}

	sort.Slice(objects, func(i, j int) bool {
		return objects[i].Key < objects[j].Key
	})
	sort.Strings(commonPrefixes)

	// Apply MaxKeys across the combined lexicographically ordered objects and common prefixes
	// before computing ETags so truncated objects are never hashed.
	var isTruncated bool
	var lastKey string
	if opts.MaxKeys > 0 && len(objects)+len(commonPrefixes) > opts.MaxKeys {
		isTruncated = true
		oi, pi := 0, 0
		for oi+pi < opts.MaxKeys {
			switch {
			case oi >= len(objects):
				lastKey = commonPrefixes[pi]
				pi++
			case pi >= len(commonPrefixes):
				lastKey = objects[oi].Key
				oi++
			case objects[oi].Key <= commonPrefixes[pi]:
				lastKey = objects[oi].Key
				oi++
			default:
				lastKey = commonPrefixes[pi]
				pi++
			}
		}
		objects = objects[:oi]
		commonPrefixes = commonPrefixes[:pi]
	}

	if !opts.SkipETag && len(objects) > 0 {
		kept := objects[:0]
		for _, obj := range objects {
			etag, err := s.getOrComputeETag(bucket, bucketRoot, obj.Key, obj.Size, obj.LastModified)
			if err != nil {
				if errors.Is(err, ErrObjectNotFound) {
					continue
				}
				return nil, err
			}
			obj.ETag = etag
			kept = append(kept, obj)
		}
		objects = kept
	}

	return &ListResult{
		Objects:        objects,
		CommonPrefixes: commonPrefixes,
		IsTruncated:    isTruncated,
		LastKey:        lastKey,
	}, nil
}

// GetObject opens the object for reading/seeking and returns its metadata.
func (s *Storage) GetObject(bucket, key string) (io.ReadSeekCloser, *ObjectInfo, error) {
	if err := ValidateBucket(bucket); err != nil {
		return nil, nil, err
	}
	if err := ValidateKey(key); err != nil {
		return nil, nil, err
	}

	bucketRoot, err := s.openBucket(bucket)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = bucketRoot.Close() }()

	f, err := bucketRoot.Open(filepath.FromSlash(key))
	if err != nil {
		if isNotFound(err) {
			return nil, nil, ErrObjectNotFound
		}
		return nil, nil, err
	}

	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, ErrObjectNotFound
	}

	etag, ok := s.etagCache.get(bucket, key, info.Size(), info.ModTime())
	if !ok {
		etag, err = computeETagFromReader(f)
		if err != nil {
			_ = f.Close()
			return nil, nil, err
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			_ = f.Close()
			return nil, nil, err
		}
		s.etagCache.set(bucket, key, info.Size(), info.ModTime(), etag)
	}

	return f, &ObjectInfo{
		Key:          key,
		Size:         info.Size(),
		LastModified: info.ModTime(),
		ETag:         etag,
		ContentType:  detectContentType(key),
	}, nil
}

// HeadObject returns metadata for an existing object without opening a stream for the caller.
func (s *Storage) HeadObject(bucket, key string) (*ObjectInfo, error) {
	if err := ValidateBucket(bucket); err != nil {
		return nil, err
	}
	if err := ValidateKey(key); err != nil {
		return nil, err
	}

	bucketRoot, err := s.openBucket(bucket)
	if err != nil {
		return nil, err
	}
	defer func() { _ = bucketRoot.Close() }()

	info, err := bucketRoot.Stat(filepath.FromSlash(key))
	if err != nil {
		if isNotFound(err) {
			return nil, ErrObjectNotFound
		}
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, ErrObjectNotFound
	}

	etag, err := s.getOrComputeETag(bucket, bucketRoot, key, info.Size(), info.ModTime())
	if err != nil {
		return nil, err
	}

	return &ObjectInfo{
		Key:          key,
		Size:         info.Size(),
		LastModified: info.ModTime(),
		ETag:         etag,
		ContentType:  detectContentType(key),
	}, nil
}

// PutObject writes body atomically to key inside an existing bucket.
func (s *Storage) PutObject(bucket, key string, body io.Reader) (*ObjectInfo, error) {
	if err := ValidateBucket(bucket); err != nil {
		return nil, err
	}
	if err := ValidateKey(key); err != nil {
		return nil, err
	}

	// Fail fast before streaming body if the bucket does not exist.
	if _, err := s.statBucket(bucket); err != nil {
		return nil, err
	}

	tmpRel, f, err := s.createUploadTemp()
	if err != nil {
		return nil, err
	}
	fileClosed := false
	committed := false
	defer func() {
		if !fileClosed {
			_ = f.Close()
		}
		if !committed {
			_ = s.root.Remove(tmpRel)
		}
	}()

	h := md5.New()
	size, err := io.Copy(io.MultiWriter(f, h), body)
	if err != nil {
		return nil, err
	}

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	fileClosed = true
	if err := f.Close(); err != nil {
		return nil, err
	}

	etag := hex.EncodeToString(h.Sum(nil))
	if err := s.commitObject(bucket, key, tmpRel, size, info.ModTime(), etag); err != nil {
		return nil, err
	}
	committed = true

	return &ObjectInfo{
		Key:          key,
		Size:         size,
		LastModified: info.ModTime(),
		ETag:         etag,
		ContentType:  detectContentType(key),
	}, nil
}

// DeleteObject removes key from an existing bucket and prunes empty parent directories.
// Deleting a missing key in an existing bucket is a no-op, matching S3 semantics.
func (s *Storage) DeleteObject(bucket, key string) error {
	if err := ValidateBucket(bucket); err != nil {
		return err
	}
	if err := ValidateKey(key); err != nil {
		return err
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	bucketRoot, err := s.openBucket(bucket)
	if err != nil {
		return err
	}
	defer func() { _ = bucketRoot.Close() }()

	rel := filepath.FromSlash(key)
	info, err := bucketRoot.Lstat(rel)
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return err
	}
	if info.IsDir() {
		return nil
	}

	if err := bucketRoot.Remove(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	s.etagCache.delete(bucket, key)

	// Prune now-empty parent directories strictly inside bucketRoot.
	for dir := path.Dir(key); dir != "." && dir != "/"; dir = path.Dir(dir) {
		if err := bucketRoot.Remove(filepath.FromSlash(dir)); err != nil {
			break
		}
	}

	return nil
}

func (s *Storage) commitObject(bucket, key, tmpRel string, size int64, modTime time.Time, etag string) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	bucketRoot, err := s.openBucket(bucket)
	if err != nil {
		return err
	}
	defer func() { _ = bucketRoot.Close() }()

	if dir := path.Dir(key); dir != "." {
		if err := bucketRoot.MkdirAll(filepath.FromSlash(dir), 0o755); err != nil {
			return err
		}
	}

	targetRel := filepath.FromSlash(path.Join(bucket, key))
	if err := s.root.Rename(tmpRel, targetRel); err != nil {
		return err
	}

	s.etagCache.set(bucket, key, size, modTime, etag)
	return nil
}
