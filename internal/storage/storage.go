package storage

import (
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const uploadsDir = ".uploads"

// ObjectInfo describes a stored object's metadata.
type ObjectInfo struct {
	Key          string
	Size         int64
	LastModified time.Time
	ETag         string
	ContentType  string
}

// BucketInfo describes a stored bucket's metadata.
type BucketInfo struct {
	Name         string
	CreationDate time.Time
}

// ListOptions configures how ListObjects filters, groups, and limits results.
type ListOptions struct {
	Prefix    string
	Delimiter string
	// StartAfter skips objects and common prefixes lexicographically <= StartAfter.
	StartAfter string
	// MaxKeys limits the combined number of returned objects and common prefixes.
	// A value <= 0 means unlimited.
	MaxKeys int
	// SkipETag omits MD5 ETag computation for callers (such as the Web UI) that do not need ETags.
	SkipETag bool
}

// ListResult contains the objects and common prefixes returned by ListObjects.
type ListResult struct {
	Objects        []ObjectInfo
	CommonPrefixes []string
	IsTruncated    bool
	// LastKey is the lexicographically greatest returned object key or common prefix
	// when IsTruncated is true.
	LastKey string
}

// Store defines the bucket and object storage contract implemented by Storage.
type Store interface {
	ListBuckets() ([]BucketInfo, error)
	HeadBucket(bucket string) (*BucketInfo, error)
	EnsureBucket(bucket string) error
	DeleteBucket(bucket string) error
	DeleteEmptyBucket(bucket string) error
	ListObjects(bucket string, opts ListOptions) (*ListResult, error)
	GetObject(bucket, key string) (io.ReadSeekCloser, *ObjectInfo, error)
	HeadObject(bucket, key string) (*ObjectInfo, error)
	PutObject(bucket, key string, body io.Reader) (*ObjectInfo, error)
	DeleteObject(bucket, key string) error
	CreateMultipartUpload(bucket, key string) (string, error)
	UploadPart(bucket, key, uploadID string, partNumber int, body io.Reader) (*MultipartPart, error)
	CompleteMultipartUpload(bucket, key, uploadID string, parts []CompletedPart) (*ObjectInfo, error)
	AbortMultipartUpload(bucket, key, uploadID string) error
	ListParts(bucket, key, uploadID string) ([]MultipartPart, error)
}

var _ Store = (*Storage)(nil)

// Storage is a filesystem-backed object store scoped to a single root directory via os.Root.
type Storage struct {
	root      *os.Root
	opMu      sync.Mutex
	mpMu      sync.RWMutex
	uploads   map[string]*multipartUpload
	etagCache *etagCache
}

// New initializes a Storage rooted at dataDir and removes any leftover staged uploads.
func New(dataDir string) (*Storage, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}

	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return nil, fmt.Errorf("open data root: %w", err)
	}

	if err := root.RemoveAll(uploadsDir); err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("clean uploads dir: %w", err)
	}
	if err := root.Mkdir(uploadsDir, 0o700); err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("create uploads dir: %w", err)
	}

	return &Storage{
		root:      root,
		uploads:   make(map[string]*multipartUpload),
		etagCache: newETagCache(defaultETagCacheSize),
	}, nil
}

// Close releases the underlying os.Root file descriptor.
func (s *Storage) Close() error {
	if s.root == nil {
		return nil
	}
	return s.root.Close()
}

// EnsureBucket creates bucket if it does not already exist.
func (s *Storage) EnsureBucket(bucket string) error {
	if err := ValidateBucket(bucket); err != nil {
		return err
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	info, err := s.root.Stat(bucket)
	if err == nil {
		if info.IsDir() {
			return nil
		}
		return fmt.Errorf("bucket path %q is not a directory", bucket)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return s.root.Mkdir(bucket, 0o755)
}

// DeleteBucket deletes bucket and all objects stored in it.
func (s *Storage) DeleteBucket(bucket string) error {
	if err := ValidateBucket(bucket); err != nil {
		return err
	}

	if err := s.removeBucketLocked(bucket); err != nil {
		return err
	}
	s.abortBucketUploads(bucket)
	return nil
}

func (s *Storage) removeBucketLocked(bucket string) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	if _, err := s.statBucket(bucket); err != nil {
		return err
	}
	if err := s.root.RemoveAll(bucket); err != nil {
		return err
	}
	s.etagCache.deleteBucket(bucket)
	return nil
}

// DeleteEmptyBucket deletes bucket only if it contains no objects, returning
// ErrBucketNotEmpty otherwise (matching S3 DeleteBucket semantics).
func (s *Storage) DeleteEmptyBucket(bucket string) error {
	if err := ValidateBucket(bucket); err != nil {
		return err
	}

	if err := s.removeEmptyBucketLocked(bucket); err != nil {
		return err
	}
	s.abortBucketUploads(bucket)
	return nil
}

func (s *Storage) removeEmptyBucketLocked(bucket string) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	bucketRoot, err := s.openBucket(bucket)
	if err != nil {
		return err
	}

	errHasObject := errors.New("bucket has object")
	walkErr := fs.WalkDir(bucketRoot.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if p == "." || d.IsDir() {
			return nil
		}
		if d.Type().IsRegular() {
			return errHasObject
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if _, ok := resolveSymlinkTarget(bucketRoot, p); ok {
				return errHasObject
			}
		}
		return nil
	})
	_ = bucketRoot.Close()

	if errors.Is(walkErr, errHasObject) {
		return ErrBucketNotEmpty
	}
	if walkErr != nil {
		return walkErr
	}

	if err := s.root.RemoveAll(bucket); err != nil {
		return err
	}
	s.etagCache.deleteBucket(bucket)
	return nil
}

// HeadBucket returns metadata for an existing bucket or ErrBucketNotFound.
func (s *Storage) HeadBucket(bucket string) (*BucketInfo, error) {
	if err := ValidateBucket(bucket); err != nil {
		return nil, err
	}

	info, err := s.statBucket(bucket)
	if err != nil {
		return nil, err
	}
	return &BucketInfo{
		Name:         bucket,
		CreationDate: info.ModTime(),
	}, nil
}

// BucketExists reports whether bucket is valid and exists on disk.
func (s *Storage) BucketExists(bucket string) bool {
	_, err := s.HeadBucket(bucket)
	return err == nil
}

// ListBuckets returns all buckets sorted lexicographically by name.
func (s *Storage) ListBuckets() ([]BucketInfo, error) {
	entries, err := fs.ReadDir(s.root.FS(), ".")
	if err != nil {
		return nil, err
	}

	var buckets []BucketInfo
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || strings.HasPrefix(name, ".") || ValidateBucket(name) != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		buckets = append(buckets, BucketInfo{
			Name:         name,
			CreationDate: info.ModTime(),
		})
	}
	return buckets, nil
}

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

func (s *Storage) statBucket(bucket string) (fs.FileInfo, error) {
	info, err := s.root.Stat(bucket)
	if err != nil {
		if isNotFound(err) {
			return nil, ErrBucketNotFound
		}
		return nil, err
	}
	if !info.IsDir() {
		return nil, ErrBucketNotFound
	}
	return info, nil
}

func (s *Storage) openBucket(bucket string) (*os.Root, error) {
	bucketRoot, err := s.root.OpenRoot(bucket)
	if err != nil {
		if isNotFound(err) {
			return nil, ErrBucketNotFound
		}
		return nil, err
	}
	return bucketRoot, nil
}

func (s *Storage) createUploadTemp() (string, *os.File, error) {
	var buf [16]byte
	for range 10 {
		if _, err := rand.Read(buf[:]); err != nil {
			return "", nil, fmt.Errorf("generate temp upload name: %w", err)
		}
		rel := filepath.FromSlash(path.Join(uploadsDir, "put-"+hex.EncodeToString(buf[:])))
		f, err := s.root.OpenFile(rel, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			return rel, f, nil
		}
		if errors.Is(err, fs.ErrNotExist) {
			if mkErr := s.root.MkdirAll(uploadsDir, 0o700); mkErr != nil {
				return "", nil, fmt.Errorf("create uploads dir: %w", mkErr)
			}
			continue
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", nil, fmt.Errorf("create temp upload file: %w", err)
		}
	}
	return "", nil, errors.New("create temp upload file: exhausted attempts")
}

func resolveSymlinkTarget(bucketRoot *os.Root, p string) (fs.FileInfo, bool) {
	info, err := bucketRoot.Stat(filepath.FromSlash(p))
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	return info, true
}

func isNotFound(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}
