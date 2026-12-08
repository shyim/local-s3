package storage

import (
	"cmp"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	multipartSubDir    = "multipart"
	minMultipartPartNo = 1
	maxMultipartPartNo = 10000
)

// MultipartPart describes a single uploaded part of a multipart upload.
type MultipartPart struct {
	PartNumber   int
	ETag         string
	Size         int64
	LastModified time.Time
}

// CompletedPart identifies a part submitted to CompleteMultipartUpload.
type CompletedPart struct {
	PartNumber int
	ETag       string
}

// MultipartUploadInfo describes an active in-progress multipart upload.
type MultipartUploadInfo struct {
	Key       string
	UploadID  string
	Initiated time.Time
}

type multipartUpload struct {
	mu      sync.Mutex
	id      string
	bucket  string
	key     string
	created time.Time
	closed  bool
	parts   map[int]MultipartPart
}

func multipartUploadDir(uploadID string) string {
	return filepath.FromSlash(path.Join(uploadsDir, multipartSubDir, uploadID))
}

func multipartPartPath(uploadID string, partNumber int) string {
	return filepath.FromSlash(path.Join(uploadsDir, multipartSubDir, uploadID, fmt.Sprintf("part-%05d", partNumber)))
}

func isValidUploadID(uploadID string) bool {
	if len(uploadID) != 32 {
		return false
	}
	for i := 0; i < len(uploadID); i++ {
		c := uploadID[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// CreateMultipartUpload initiates a new multipart upload for bucket/key and returns its upload ID.
func (s *Storage) CreateMultipartUpload(bucket, key string) (string, error) {
	if err := ValidateBucket(bucket); err != nil {
		return "", err
	}
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	if _, err := s.statBucket(bucket); err != nil {
		return "", err
	}

	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate upload id: %w", err)
	}
	uploadID := hex.EncodeToString(raw[:])

	if err := s.root.MkdirAll(multipartUploadDir(uploadID), 0o700); err != nil {
		return "", fmt.Errorf("create multipart dir: %w", err)
	}

	u := &multipartUpload{
		id:      uploadID,
		bucket:  bucket,
		key:     key,
		created: time.Now().UTC(),
		parts:   make(map[int]MultipartPart),
	}

	s.mpMu.Lock()
	s.uploads[uploadID] = u
	s.mpMu.Unlock()

	return uploadID, nil
}

// UploadPart streams a part body into staging storage and records its ETag and size.
func (s *Storage) UploadPart(bucket, key, uploadID string, partNumber int, body io.Reader) (*MultipartPart, error) {
	if err := ValidateBucket(bucket); err != nil {
		return nil, err
	}
	if err := ValidateKey(key); err != nil {
		return nil, err
	}
	if partNumber < minMultipartPartNo || partNumber > maxMultipartPartNo {
		return nil, fmt.Errorf("%w: must be between %d and %d", ErrInvalidPartNumber, minMultipartPartNo, maxMultipartPartNo)
	}

	u, ok := s.lookupUpload(bucket, key, uploadID)
	if !ok {
		return nil, ErrUploadNotFound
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

	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return nil, ErrUploadNotFound
	}

	partRel := multipartPartPath(uploadID, partNumber)
	if err := s.root.Rename(tmpRel, partRel); err != nil {
		return nil, err
	}
	committed = true

	part := MultipartPart{
		PartNumber:   partNumber,
		ETag:         hex.EncodeToString(h.Sum(nil)),
		Size:         size,
		LastModified: info.ModTime(),
	}
	u.parts[partNumber] = part

	return &part, nil
}

// CompleteMultipartUpload assembles the specified parts in ascending order into
// the final object atomically and removes the multipart staging directory.
func (s *Storage) CompleteMultipartUpload(bucket, key, uploadID string, parts []CompletedPart) (*ObjectInfo, error) {
	if err := ValidateBucket(bucket); err != nil {
		return nil, err
	}
	if err := ValidateKey(key); err != nil {
		return nil, err
	}
	if len(parts) == 0 {
		return nil, fmt.Errorf("%w: at least one part is required", ErrInvalidPart)
	}

	for i, p := range parts {
		if p.PartNumber < minMultipartPartNo || p.PartNumber > maxMultipartPartNo {
			return nil, fmt.Errorf("%w: part number %d out of range", ErrInvalidPart, p.PartNumber)
		}
		if i > 0 && p.PartNumber <= parts[i-1].PartNumber {
			return nil, ErrInvalidPartOrder
		}
	}

	u, ok := s.lookupUpload(bucket, key, uploadID)
	if !ok {
		return nil, ErrUploadNotFound
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return nil, ErrUploadNotFound
	}

	resolved := make([]MultipartPart, 0, len(parts))
	for _, reqPart := range parts {
		stored, exists := u.parts[reqPart.PartNumber]
		if !exists {
			return nil, fmt.Errorf("%w: part %d not uploaded", ErrInvalidPart, reqPart.PartNumber)
		}
		reqETag := strings.Trim(strings.TrimSpace(reqPart.ETag), "\"")
		if !strings.EqualFold(reqETag, stored.ETag) {
			return nil, fmt.Errorf("%w: etag mismatch for part %d", ErrInvalidPart, reqPart.PartNumber)
		}
		resolved = append(resolved, stored)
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

	etagHash := md5.New()
	var totalSize int64
	for _, p := range resolved {
		rawMD5, err := hex.DecodeString(p.ETag)
		if err != nil {
			return nil, fmt.Errorf("decode part %d etag: %w", p.PartNumber, err)
		}
		etagHash.Write(rawMD5)

		pf, err := s.root.Open(multipartPartPath(uploadID, p.PartNumber))
		if err != nil {
			return nil, fmt.Errorf("open part %d: %w", p.PartNumber, err)
		}
		n, copyErr := io.Copy(f, pf)
		closeErr := pf.Close()
		if copyErr != nil {
			return nil, fmt.Errorf("copy part %d: %w", p.PartNumber, copyErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close part %d: %w", p.PartNumber, closeErr)
		}
		totalSize += n
	}

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	fileClosed = true
	if err := f.Close(); err != nil {
		return nil, err
	}

	finalETag := fmt.Sprintf("%s-%d", hex.EncodeToString(etagHash.Sum(nil)), len(resolved))

	if err := s.commitObject(bucket, key, tmpRel, totalSize, info.ModTime(), finalETag); err != nil {
		return nil, err
	}
	committed = true

	u.closed = true
	s.mpMu.Lock()
	delete(s.uploads, uploadID)
	s.mpMu.Unlock()
	_ = s.root.RemoveAll(multipartUploadDir(uploadID))

	return &ObjectInfo{
		Key:          key,
		Size:         totalSize,
		LastModified: info.ModTime(),
		ETag:         finalETag,
		ContentType:  detectContentType(key),
	}, nil
}

// AbortMultipartUpload cancels an in-progress multipart upload and deletes its staged parts.
func (s *Storage) AbortMultipartUpload(bucket, key, uploadID string) error {
	if err := ValidateBucket(bucket); err != nil {
		return err
	}
	if err := ValidateKey(key); err != nil {
		return err
	}

	u, ok := s.lookupUpload(bucket, key, uploadID)
	if !ok {
		return ErrUploadNotFound
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return ErrUploadNotFound
	}
	u.closed = true

	s.mpMu.Lock()
	delete(s.uploads, uploadID)
	s.mpMu.Unlock()

	if err := s.root.RemoveAll(multipartUploadDir(uploadID)); err != nil {
		return err
	}
	return nil
}

// ListParts returns all uploaded parts for uploadID sorted by PartNumber.
func (s *Storage) ListParts(bucket, key, uploadID string) ([]MultipartPart, error) {
	if err := ValidateBucket(bucket); err != nil {
		return nil, err
	}
	if err := ValidateKey(key); err != nil {
		return nil, err
	}

	u, ok := s.lookupUpload(bucket, key, uploadID)
	if !ok {
		return nil, ErrUploadNotFound
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return nil, ErrUploadNotFound
	}

	parts := make([]MultipartPart, 0, len(u.parts))
	for _, p := range u.parts {
		parts = append(parts, p)
	}
	slices.SortFunc(parts, func(a, b MultipartPart) int {
		return cmp.Compare(a.PartNumber, b.PartNumber)
	})
	return parts, nil
}

// ListMultipartUploads returns active multipart uploads in bucket matching prefix,
// ordered by key, initiation timestamp, and upload ID per S3 semantics.
func (s *Storage) ListMultipartUploads(bucket, prefix string) ([]MultipartUploadInfo, error) {
	if err := ValidateBucket(bucket); err != nil {
		return nil, err
	}
	if _, err := s.statBucket(bucket); err != nil {
		return nil, err
	}

	s.mpMu.RLock()
	var uploads []MultipartUploadInfo
	for _, u := range s.uploads {
		if u.bucket != bucket {
			continue
		}
		if prefix != "" && !strings.HasPrefix(u.key, prefix) {
			continue
		}
		uploads = append(uploads, MultipartUploadInfo{
			Key:       u.key,
			UploadID:  u.id,
			Initiated: u.created,
		})
	}
	s.mpMu.RUnlock()

	slices.SortFunc(uploads, func(a, b MultipartUploadInfo) int {
		return cmp.Or(
			cmp.Compare(a.Key, b.Key),
			cmp.Compare(a.UploadID, b.UploadID),
		)
	})
	return uploads, nil
}

func (s *Storage) lookupUpload(bucket, key, uploadID string) (*multipartUpload, bool) {
	if !isValidUploadID(uploadID) {
		return nil, false
	}
	s.mpMu.RLock()
	u, ok := s.uploads[uploadID]
	s.mpMu.RUnlock()
	if !ok || u.bucket != bucket || u.key != key {
		return nil, false
	}
	return u, true
}

func (s *Storage) abortBucketUploads(bucket string) {
	s.mpMu.Lock()
	var victim []*multipartUpload
	for id, u := range s.uploads {
		if u.bucket == bucket {
			victim = append(victim, u)
			delete(s.uploads, id)
		}
	}
	s.mpMu.Unlock()

	for _, u := range victim {
		u.mu.Lock()
		u.closed = true
		_ = s.root.RemoveAll(multipartUploadDir(u.id))
		u.mu.Unlock()
	}
}
