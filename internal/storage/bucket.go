package storage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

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
