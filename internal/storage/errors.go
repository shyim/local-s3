package storage

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

var (
	// ErrInvalidBucket is returned when a bucket name violates S3/storage naming rules.
	ErrInvalidBucket = errors.New("invalid bucket name")
	// ErrInvalidKey is returned when an object key is empty, non-local, or contains traversal segments.
	ErrInvalidKey = errors.New("invalid object key")
	// ErrBucketNotFound is returned when the requested bucket does not exist.
	ErrBucketNotFound = errors.New("bucket not found")
	// ErrBucketNotEmpty is returned when attempting to delete a non-empty bucket via S3.
	ErrBucketNotEmpty = errors.New("bucket not empty")
	// ErrObjectNotFound is returned when the requested object does not exist.
	ErrObjectNotFound = errors.New("object not found")
)

// ValidateBucket checks that bucket follows S3 bucket naming rules
// (3-63 lowercase ASCII letters, digits, hyphens, or dots, starting and ending
// with an alphanumeric character, and without consecutive dots).
func ValidateBucket(bucket string) error {
	if len(bucket) < 3 || len(bucket) > 63 {
		return fmt.Errorf("%w: must be between 3 and 63 characters", ErrInvalidBucket)
	}
	if !isBucketEdgeChar(bucket[0]) || !isBucketEdgeChar(bucket[len(bucket)-1]) {
		return fmt.Errorf("%w: must begin and end with a lowercase letter or digit", ErrInvalidBucket)
	}

	prevDot := false
	for i := 0; i < len(bucket); i++ {
		c := bucket[i]
		if !isBucketChar(c) {
			return fmt.Errorf("%w: contains invalid character %q", ErrInvalidBucket, c)
		}
		if c == '.' {
			if prevDot {
				return fmt.Errorf("%w: must not contain consecutive dots", ErrInvalidBucket)
			}
			prevDot = true
		} else {
			prevDot = false
		}
	}
	return nil
}

func isBucketEdgeChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}

func isBucketChar(c byte) bool {
	return isBucketEdgeChar(c) || c == '-' || c == '.'
}

// ValidateKey checks that key is a safe, relative forward-slash object key that
// cannot escape its bucket directory.
func ValidateKey(key string) error {
	if key == "" {
		return fmt.Errorf("%w: empty key", ErrInvalidKey)
	}
	if strings.ContainsAny(key, "\\\x00") {
		return fmt.Errorf("%w: contains disallowed character", ErrInvalidKey)
	}
	for seg := range strings.SplitSeq(key, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: invalid path segment %q", ErrInvalidKey, seg)
		}
	}
	if !filepath.IsLocal(filepath.FromSlash(key)) {
		return fmt.Errorf("%w: path is not local", ErrInvalidKey)
	}
	return nil
}
