package storage

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestStorage(t *testing.T) (*Storage, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := New(dir)
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, store.Close())
	})
	return store, dir
}

func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestValidateBucket(t *testing.T) {
	valid := []string{
		"abc",
		"test-bucket",
		"my.bucket.123",
		"a1b",
		strings.Repeat("a", 63),
	}
	for _, name := range valid {
		assert.NoError(t, ValidateBucket(name), "expected valid bucket %q", name)
	}

	invalid := []string{
		"",
		"ab",
		strings.Repeat("a", 64),
		".uploads",
		".hidden",
		"trailing.",
		"-leading",
		"trailing-",
		"two..dots",
		"UpperCase",
		"under_score",
		"../escape",
		"foo/bar",
		`foo\bar`,
		"foo\x00bar",
		"..",
		".",
	}
	for _, name := range invalid {
		err := ValidateBucket(name)
		assert.ErrorIs(t, err, ErrInvalidBucket, "expected invalid bucket %q", name)
	}
}

func TestValidateKey(t *testing.T) {
	valid := []string{
		"file.txt",
		"a/b/c/deep.txt",
		"folder/.keep",
		".hidden",
		"dir/my file (1).txt",
		"foo..bar",
	}
	for _, key := range valid {
		assert.NoError(t, ValidateKey(key), "expected valid key %q", key)
	}

	invalid := []string{
		"",
		"/",
		"/leading.txt",
		"trailing/",
		"a//b.txt",
		".",
		"..",
		"../outside.txt",
		"a/../b.txt",
		"a/./b.txt",
		`a\b.txt`,
		"a\x00b.txt",
	}
	for _, key := range invalid {
		err := ValidateKey(key)
		assert.ErrorIs(t, err, ErrInvalidKey, "expected invalid key %q", key)
	}
}

func TestNewCleansStaleUploads(t *testing.T) {
	dir := t.TempDir()
	staleDir := filepath.Join(dir, uploadsDir)
	require.NoError(t, os.MkdirAll(staleDir, 0o700))
	staleFile := filepath.Join(staleDir, "put-stale")
	require.NoError(t, os.WriteFile(staleFile, []byte("orphan"), 0o600))

	store, err := New(dir)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })

	entries, err := os.ReadDir(staleDir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestBucketLifecycle(t *testing.T) {
	store, _ := newTestStorage(t)

	assert.False(t, store.BucketExists("my-bucket"))
	_, err := store.HeadBucket("my-bucket")
	assert.ErrorIs(t, err, ErrBucketNotFound)

	require.NoError(t, store.EnsureBucket("b-second"))
	require.NoError(t, store.EnsureBucket("a-first"))
	// Idempotent creation
	require.NoError(t, store.EnsureBucket("a-first"))

	assert.True(t, store.BucketExists("a-first"))
	info, err := store.HeadBucket("a-first")
	require.NoError(t, err)
	assert.Equal(t, "a-first", info.Name)
	assert.False(t, info.CreationDate.IsZero())

	buckets, err := store.ListBuckets()
	require.NoError(t, err)
	require.Len(t, buckets, 2)
	assert.Equal(t, "a-first", buckets[0].Name)
	assert.Equal(t, "b-second", buckets[1].Name)

	// Delete bucket with nested objects
	_, err = store.PutObject("a-first", "nested/file.txt", strings.NewReader("data"))
	require.NoError(t, err)
	require.NoError(t, store.DeleteBucket("a-first"))
	assert.False(t, store.BucketExists("a-first"))

	assert.ErrorIs(t, store.DeleteBucket("a-first"), ErrBucketNotFound)
	assert.ErrorIs(t, store.EnsureBucket(".uploads"), ErrInvalidBucket)
	assert.ErrorIs(t, store.DeleteBucket("../escape"), ErrInvalidBucket)

	// DeleteEmptyBucket rejects non-empty buckets and succeeds once empty.
	_, err = store.PutObject("b-second", "nested/item.txt", strings.NewReader("v"))
	require.NoError(t, err)
	assert.ErrorIs(t, store.DeleteEmptyBucket("b-second"), ErrBucketNotEmpty)
	assert.True(t, store.BucketExists("b-second"))

	require.NoError(t, store.DeleteObject("b-second", "nested/item.txt"))
	require.NoError(t, store.DeleteEmptyBucket("b-second"))
	assert.False(t, store.BucketExists("b-second"))
	assert.ErrorIs(t, store.DeleteEmptyBucket("b-second"), ErrBucketNotFound)
	assert.ErrorIs(t, store.DeleteEmptyBucket(".uploads"), ErrInvalidBucket)
}

func TestObjectCRUDAndDirSafety(t *testing.T) {
	store, dir := newTestStorage(t)
	require.NoError(t, store.EnsureBucket("test-bucket"))

	// Put to missing bucket fails fast and does not create bucket.
	_, err := store.PutObject("missing-bucket", "a.txt", strings.NewReader("hello"))
	assert.ErrorIs(t, err, ErrBucketNotFound)
	assert.False(t, store.BucketExists("missing-bucket"))

	// Put object
	info, err := store.PutObject("test-bucket", "docs/readme.txt", strings.NewReader("hello world"))
	require.NoError(t, err)
	assert.Equal(t, "docs/readme.txt", info.Key)
	assert.Equal(t, int64(11), info.Size)
	assert.Equal(t, md5Hex("hello world"), info.ETag)
	assert.Equal(t, "text/plain", info.ContentType)

	// Get object
	rc, gotInfo, err := store.GetObject("test-bucket", "docs/readme.txt")
	require.NoError(t, err)
	data, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, "hello world", string(data))
	assert.Equal(t, info.ETag, gotInfo.ETag)

	// Head object
	headInfo, err := store.HeadObject("test-bucket", "docs/readme.txt")
	require.NoError(t, err)
	assert.Equal(t, info.Size, headInfo.Size)
	assert.Equal(t, info.ETag, headInfo.ETag)

	// Directory path must return ErrObjectNotFound on Get/Head and be a no-op on Delete.
	_, _, err = store.GetObject("test-bucket", "docs")
	assert.ErrorIs(t, err, ErrObjectNotFound)
	_, err = store.HeadObject("test-bucket", "docs")
	assert.ErrorIs(t, err, ErrObjectNotFound)
	require.NoError(t, store.DeleteObject("test-bucket", "docs"))
	_, err = store.HeadObject("test-bucket", "docs/readme.txt")
	require.NoError(t, err)

	// Treating an existing file as a parent dir (ENOTDIR) returns ErrObjectNotFound.
	_, _, err = store.GetObject("test-bucket", "docs/readme.txt/child")
	assert.ErrorIs(t, err, ErrObjectNotFound)
	_, err = store.HeadObject("test-bucket", "docs/readme.txt/child")
	assert.ErrorIs(t, err, ErrObjectNotFound)

	// Delete missing key in existing bucket is a no-op; missing bucket is ErrBucketNotFound.
	require.NoError(t, store.DeleteObject("test-bucket", "does-not-exist.txt"))
	assert.ErrorIs(t, store.DeleteObject("missing-bucket", "a.txt"), ErrBucketNotFound)

	// Deleting nested object prunes empty parent directories up to bucket root, keeping bucket intact.
	require.NoError(t, store.DeleteObject("test-bucket", "docs/readme.txt"))
	assert.True(t, store.BucketExists("test-bucket"))
	_, err = os.Stat(filepath.Join(dir, "test-bucket", "docs"))
	assert.True(t, os.IsNotExist(err))
}

type failingReader struct {
	err error
}

func (f failingReader) Read([]byte) (int, error) {
	return 0, f.err
}

func TestPutObjectAtomicRollbackAndCleanup(t *testing.T) {
	store, dir := newTestStorage(t)
	require.NoError(t, store.EnsureBucket("test-bucket"))

	_, err := store.PutObject("test-bucket", "file.txt", strings.NewReader("original"))
	require.NoError(t, err)

	boom := errors.New("stream aborted")
	_, err = store.PutObject("test-bucket", "file.txt", io.MultiReader(strings.NewReader("partial"), failingReader{err: boom}))
	assert.ErrorIs(t, err, boom)

	// Original object remains intact.
	rc, _, err := store.GetObject("test-bucket", "file.txt")
	require.NoError(t, err)
	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, "original", string(got))

	// No temp files left behind in .uploads.
	entries, err := os.ReadDir(filepath.Join(dir, uploadsDir))
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestPathTraversalAndSymlinkContainment(t *testing.T) {
	store, dir := newTestStorage(t)
	require.NoError(t, store.EnsureBucket("test-bucket"))

	outsideFile := filepath.Join(dir, "secret.txt")
	require.NoError(t, os.WriteFile(outsideFile, []byte("top-secret"), 0o600))

	// Lexical traversal rejected across all operations.
	_, err := store.PutObject("test-bucket", "../escape.txt", strings.NewReader("pwn"))
	assert.ErrorIs(t, err, ErrInvalidKey)
	_, _, err = store.GetObject("test-bucket", "../secret.txt")
	assert.ErrorIs(t, err, ErrInvalidKey)
	_, err = store.HeadObject("test-bucket", "../secret.txt")
	assert.ErrorIs(t, err, ErrInvalidKey)
	err = store.DeleteObject("test-bucket", "../secret.txt")
	assert.ErrorIs(t, err, ErrInvalidKey)

	// Symlink inside bucket pointing outside bucket must be blocked by os.Root.
	symlinkPath := filepath.Join(dir, "test-bucket", "escape-link.txt")
	require.NoError(t, os.Symlink(outsideFile, symlinkPath))

	_, _, err = store.GetObject("test-bucket", "escape-link.txt")
	assert.Error(t, err)
	_, err = store.HeadObject("test-bucket", "escape-link.txt")
	assert.Error(t, err)

	// Escaping symlink must not appear in ListObjects.
	res, err := store.ListObjects("test-bucket", ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, res.Objects)

	// Secret outside file must still exist untouched.
	content, err := os.ReadFile(outsideFile)
	require.NoError(t, err)
	assert.Equal(t, "top-secret", string(content))
}

func TestListObjectsPrefixDelimiterMaxKeysAndETags(t *testing.T) {
	store, dir := newTestStorage(t)
	require.NoError(t, store.EnsureBucket("test-bucket"))

	files := map[string]string{
		"a.txt":            "a",
		"docs/a/1.txt":     "1",
		"docs/b/2.txt":     "2",
		"docs/readme.txt":  "readme",
		"images/photo.jpg": "photo",
		"z.txt":            "z",
	}
	for key, content := range files {
		_, err := store.PutObject("test-bucket", key, strings.NewReader(content))
		require.NoError(t, err)
	}

	// Empty directory inside bucket must not produce a common prefix.
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "test-bucket", "empty-dir"), 0o755))

	// List with delimiter "/"
	res, err := store.ListObjects("test-bucket", ListOptions{Delimiter: "/"})
	require.NoError(t, err)
	assert.False(t, res.IsTruncated)
	assert.Equal(t, []string{"docs/", "images/"}, res.CommonPrefixes)
	require.Len(t, res.Objects, 2)
	assert.Equal(t, "a.txt", res.Objects[0].Key)
	assert.Equal(t, md5Hex("a"), res.Objects[0].ETag)
	assert.Equal(t, "z.txt", res.Objects[1].Key)

	// MaxKeys applies to merged sorted objects + common prefixes:
	// Merged order: ["a.txt", "docs/", "images/", "z.txt"]
	res, err = store.ListObjects("test-bucket", ListOptions{Delimiter: "/", MaxKeys: 2})
	require.NoError(t, err)
	assert.True(t, res.IsTruncated)
	assert.Equal(t, []string{"docs/"}, res.CommonPrefixes)
	require.Len(t, res.Objects, 1)
	assert.Equal(t, "a.txt", res.Objects[0].Key)

	// Prefix filtering with delimiter
	res, err = store.ListObjects("test-bucket", ListOptions{Prefix: "docs/", Delimiter: "/"})
	require.NoError(t, err)
	assert.False(t, res.IsTruncated)
	assert.Equal(t, []string{"docs/a/", "docs/b/"}, res.CommonPrefixes)
	require.Len(t, res.Objects, 1)
	assert.Equal(t, "docs/readme.txt", res.Objects[0].Key)

	// Partial prefix (not ending in slash)
	res, err = store.ListObjects("test-bucket", ListOptions{Prefix: "doc"})
	require.NoError(t, err)
	require.Len(t, res.Objects, 3)

	// SkipETag omits MD5 computation
	res, err = store.ListObjects("test-bucket", ListOptions{SkipETag: true})
	require.NoError(t, err)
	require.Len(t, res.Objects, len(files))
	for _, obj := range res.Objects {
		assert.Empty(t, obj.ETag)
	}
}

func TestListObjectsStartAfterPagination(t *testing.T) {
	store, _ := newTestStorage(t)
	require.NoError(t, store.EnsureBucket("test-bucket"))

	allKeys := []string{
		"a.txt",
		"docs/a/1.txt",
		"docs/b/2.txt",
		"docs/readme.txt",
		"images/photo.jpg",
		"m.txt",
		"z.txt",
	}
	for _, k := range allKeys {
		_, err := store.PutObject("test-bucket", k, strings.NewReader(k))
		require.NoError(t, err)
	}

	// Paginate with delimiter "/" and MaxKeys=2 across mixed objects and common prefixes.
	// Expected merged order: ["a.txt", "docs/", "images/", "m.txt", "z.txt"]
	var gotObjects []string
	var gotPrefixes []string
	cursor := ""
	pages := 0
	for {
		pages++
		require.LessOrEqual(t, pages, 10, "pagination did not terminate")
		res, err := store.ListObjects("test-bucket", ListOptions{
			Delimiter:  "/",
			StartAfter: cursor,
			MaxKeys:    2,
		})
		require.NoError(t, err)
		for _, o := range res.Objects {
			gotObjects = append(gotObjects, o.Key)
		}
		gotPrefixes = append(gotPrefixes, res.CommonPrefixes...)
		if !res.IsTruncated {
			assert.Empty(t, res.LastKey)
			break
		}
		require.NotEmpty(t, res.LastKey)
		cursor = res.LastKey
	}
	assert.Equal(t, 3, pages)
	assert.Equal(t, []string{"a.txt", "m.txt", "z.txt"}, gotObjects)
	assert.Equal(t, []string{"docs/", "images/"}, gotPrefixes)

	// Paginate flat (no delimiter) with MaxKeys=2 across nested directories.
	var flat []string
	cursor = ""
	for {
		res, err := store.ListObjects("test-bucket", ListOptions{
			StartAfter: cursor,
			MaxKeys:    2,
		})
		require.NoError(t, err)
		for _, o := range res.Objects {
			flat = append(flat, o.Key)
		}
		if !res.IsTruncated {
			break
		}
		cursor = res.LastKey
	}
	assert.Equal(t, allKeys, flat)
}

func TestETagCacheUpdatesAndExternalInvalidation(t *testing.T) {
	store, dir := newTestStorage(t)
	require.NoError(t, store.EnsureBucket("test-bucket"))

	info1, err := store.PutObject("test-bucket", "k.txt", strings.NewReader("v1"))
	require.NoError(t, err)
	assert.Equal(t, md5Hex("v1"), info1.ETag)

	// Overwrite updates cache immediately even with same length.
	info2, err := store.PutObject("test-bucket", "k.txt", strings.NewReader("v2"))
	require.NoError(t, err)
	assert.Equal(t, md5Hex("v2"), info2.ETag)

	head, err := store.HeadObject("test-bucket", "k.txt")
	require.NoError(t, err)
	assert.Equal(t, md5Hex("v2"), head.ETag)

	// External modification with different size/mtime invalidates cached ETag.
	diskPath := filepath.Join(dir, "test-bucket", "k.txt")
	require.NoError(t, os.WriteFile(diskPath, []byte("external-update"), 0o600))
	future := time.Now().Add(time.Second)
	require.NoError(t, os.Chtimes(diskPath, future, future))

	rc, getInfo, err := store.GetObject("test-bucket", "k.txt")
	require.NoError(t, err)
	body, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, "external-update", string(body))
	assert.Equal(t, md5Hex("external-update"), getInfo.ETag)
}

func TestConcurrentOperations(t *testing.T) {
	store, _ := newTestStorage(t)
	require.NoError(t, store.EnsureBucket("test-bucket"))

	const workers = 8
	const iters = 25

	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func(id int) {
			defer wg.Done()
			for i := range iters {
				key := fmt.Sprintf("dir-%d/sub/item-%d.txt", id%3, i%5)
				payload := fmt.Sprintf("worker-%d-iter-%d", id, i)

				_, err := store.PutObject("test-bucket", key, bytes.NewBufferString(payload))
				assert.NoError(t, err)

				if rc, _, err := store.GetObject("test-bucket", key); err == nil {
					_, _ = io.ReadAll(rc)
					_ = rc.Close()
				}

				_, _ = store.HeadObject("test-bucket", key)
				_, err = store.ListObjects("test-bucket", ListOptions{Prefix: "dir-", Delimiter: "/"})
				assert.NoError(t, err)

				assert.NoError(t, store.DeleteObject("test-bucket", key))
			}
		}(w)
	}
	wg.Wait()
}

func TestMultipartUploadLifecycleAndErrors(t *testing.T) {
	store, dir := newTestStorage(t)
	require.NoError(t, store.EnsureBucket("test-bucket"))

	// Missing bucket / invalid key fail immediately.
	_, err := store.CreateMultipartUpload("missing-bucket", "a.bin")
	assert.ErrorIs(t, err, ErrBucketNotFound)
	_, err = store.CreateMultipartUpload("test-bucket", "../escape.bin")
	assert.ErrorIs(t, err, ErrInvalidKey)

	uploadID, err := store.CreateMultipartUpload("test-bucket", "nested/big.bin")
	require.NoError(t, err)
	require.Len(t, uploadID, 32)

	// Upload parts out of order and overwrite part 1.
	_, err = store.UploadPart("test-bucket", "nested/big.bin", uploadID, 1, strings.NewReader("stale"))
	require.NoError(t, err)
	p2, err := store.UploadPart("test-bucket", "nested/big.bin", uploadID, 2, strings.NewReader("-middle-"))
	require.NoError(t, err)
	p1, err := store.UploadPart("test-bucket", "nested/big.bin", uploadID, 1, strings.NewReader("first"))
	require.NoError(t, err)
	p3, err := store.UploadPart("test-bucket", "nested/big.bin", uploadID, 3, strings.NewReader("last"))
	require.NoError(t, err)

	// Invalid part numbers and wrong key/uploadID rejected.
	_, err = store.UploadPart("test-bucket", "nested/big.bin", uploadID, 0, strings.NewReader("x"))
	assert.ErrorIs(t, err, ErrInvalidPartNumber)
	_, err = store.UploadPart("test-bucket", "nested/big.bin", uploadID, 10001, strings.NewReader("x"))
	assert.ErrorIs(t, err, ErrInvalidPartNumber)
	_, err = store.UploadPart("test-bucket", "other.bin", uploadID, 1, strings.NewReader("x"))
	assert.ErrorIs(t, err, ErrUploadNotFound)

	// ListParts returns sorted parts with latest overwritten part 1.
	listed, err := store.ListParts("test-bucket", "nested/big.bin", uploadID)
	require.NoError(t, err)
	require.Len(t, listed, 3)
	assert.Equal(t, 1, listed[0].PartNumber)
	assert.Equal(t, p1.ETag, listed[0].ETag)
	assert.Equal(t, 2, listed[1].PartNumber)
	assert.Equal(t, 3, listed[2].PartNumber)

	// Non-ascending order and mismatched ETag rejected without closing upload.
	_, err = store.CompleteMultipartUpload("test-bucket", "nested/big.bin", uploadID, []CompletedPart{
		{PartNumber: 2, ETag: p2.ETag},
		{PartNumber: 1, ETag: p1.ETag},
	})
	assert.ErrorIs(t, err, ErrInvalidPartOrder)

	_, err = store.CompleteMultipartUpload("test-bucket", "nested/big.bin", uploadID, []CompletedPart{
		{PartNumber: 1, ETag: "wrong"},
	})
	assert.ErrorIs(t, err, ErrInvalidPart)

	// Complete successfully (quoted and unquoted ETags both accepted).
	info, err := store.CompleteMultipartUpload("test-bucket", "nested/big.bin", uploadID, []CompletedPart{
		{PartNumber: 1, ETag: `"` + p1.ETag + `"`},
		{PartNumber: 2, ETag: p2.ETag},
		{PartNumber: 3, ETag: `"` + strings.ToUpper(p3.ETag) + `"`},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(len("first-middle-last")), info.Size)
	assert.True(t, strings.HasSuffix(info.ETag, "-3"))

	// Verify final assembled bytes and multipart ETag cached on GetObject/HeadObject.
	rc, gotInfo, err := store.GetObject("test-bucket", "nested/big.bin")
	require.NoError(t, err)
	data, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, "first-middle-last", string(data))
	assert.Equal(t, info.ETag, gotInfo.ETag)

	// Staging directory removed and upload ID is no longer active.
	_, err = os.Stat(filepath.Join(dir, uploadsDir, multipartSubDir, uploadID))
	assert.True(t, os.IsNotExist(err))
	_, err = store.ListParts("test-bucket", "nested/big.bin", uploadID)
	assert.ErrorIs(t, err, ErrUploadNotFound)

	// Abort cleans up staged parts and rejects subsequent operations.
	abortID, err := store.CreateMultipartUpload("test-bucket", "aborted.bin")
	require.NoError(t, err)
	_, err = store.UploadPart("test-bucket", "aborted.bin", abortID, 1, strings.NewReader("discard"))
	require.NoError(t, err)
	require.NoError(t, store.AbortMultipartUpload("test-bucket", "aborted.bin", abortID))
	_, err = os.Stat(filepath.Join(dir, uploadsDir, multipartSubDir, abortID))
	assert.True(t, os.IsNotExist(err))
	assert.ErrorIs(t, store.AbortMultipartUpload("test-bucket", "aborted.bin", abortID), ErrUploadNotFound)

	// Deleting a bucket aborts its active multipart uploads cleanly.
	require.NoError(t, store.EnsureBucket("ephemeral"))
	orphanID, err := store.CreateMultipartUpload("ephemeral", "part.bin")
	require.NoError(t, err)

	// ListMultipartUploads lists active uploads filtered by prefix and sorted by (Key, UploadID).
	uB, err := store.CreateMultipartUpload("ephemeral", "dir/b.bin")
	require.NoError(t, err)
	uA, err := store.CreateMultipartUpload("ephemeral", "dir/a.bin")
	require.NoError(t, err)
	listedUploads, err := store.ListMultipartUploads("ephemeral", "dir/")
	require.NoError(t, err)
	require.Len(t, listedUploads, 2)
	assert.Equal(t, "dir/a.bin", listedUploads[0].Key)
	assert.Equal(t, uA, listedUploads[0].UploadID)
	assert.Equal(t, "dir/b.bin", listedUploads[1].Key)
	assert.Equal(t, uB, listedUploads[1].UploadID)

	require.NoError(t, store.DeleteBucket("ephemeral"))
	_, err = store.ListParts("ephemeral", "part.bin", orphanID)
	assert.ErrorIs(t, err, ErrUploadNotFound)
	_, err = store.ListMultipartUploads("ephemeral", "")
	assert.ErrorIs(t, err, ErrBucketNotFound)
}
