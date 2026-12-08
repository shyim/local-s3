package storage

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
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
	ListMultipartUploads(bucket, prefix string) ([]MultipartUploadInfo, error)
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
