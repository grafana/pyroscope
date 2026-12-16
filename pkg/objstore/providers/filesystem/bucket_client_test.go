package filesystem

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"
)

type testIterCase struct {
	prefix   string
	expected []string
	options  []objstore.IterOption
}

func (t testIterCase) name() string {
	p := new(objstore.IterParams)
	for _, opt := range t.options {
		opt.Apply(p)
	}
	if p.Recursive {
		return t.prefix + "#recursive"
	}
	return t.prefix
}

func TestIter(t *testing.T) {
	bkt, err := NewBucket(t.TempDir())
	require.NoError(t, err)
	defer bkt.Close()

	buff := bytes.NewBufferString("foo")
	require.NoError(t, bkt.Upload(context.Background(), "foo/bar/buz1", buff))
	require.NoError(t, bkt.Upload(context.Background(), "foo/bar/buz2", buff))
	require.NoError(t, bkt.Upload(context.Background(), "foo/ba/buzz3", buff))
	require.NoError(t, bkt.Upload(context.Background(), "foo/buzz4", buff))
	require.NoError(t, bkt.Upload(context.Background(), "foo/buzz5", buff))
	require.NoError(t, bkt.Upload(context.Background(), "foo6", buff))

	for _, tc := range []testIterCase{
		{
			prefix:   "foo/",
			expected: []string{"foo/ba/", "foo/bar/", "foo/buzz4", "foo/buzz5"},
			options:  []objstore.IterOption{},
		},
		{
			prefix:   "foo/",
			expected: []string{"foo/ba/buzz3", "foo/bar/buz1", "foo/bar/buz2", "foo/buzz4", "foo/buzz5"},
			options:  []objstore.IterOption{objstore.WithRecursiveIter()},
		},
		{
			prefix:   "foo/ba",
			expected: []string{"foo/ba/buzz3"},
			options:  []objstore.IterOption{objstore.WithRecursiveIter()},
		},
		{
			prefix:   "foo/ba/",
			expected: []string{"foo/ba/buzz3"},
			options:  []objstore.IterOption{objstore.WithRecursiveIter()},
		},
		{
			prefix:  "foo/b",
			options: []objstore.IterOption{objstore.WithRecursiveIter()},
		},
		{
			prefix:   "foo",
			expected: []string{"foo/ba/", "foo/bar/", "foo/buzz4", "foo/buzz5"},
			options:  []objstore.IterOption{},
		},
		{
			prefix:   "foo",
			expected: []string{"foo/ba/buzz3", "foo/bar/buz1", "foo/bar/buz2", "foo/buzz4", "foo/buzz5"},
			options:  []objstore.IterOption{objstore.WithRecursiveIter()},
		},
		{
			prefix:  "fo",
			options: []objstore.IterOption{},
		},
		{
			prefix:  "fo",
			options: []objstore.IterOption{objstore.WithRecursiveIter()},
		},
		{
			prefix:   "",
			expected: []string{"foo/", "foo6"},
			options:  []objstore.IterOption{},
		},
		{
			prefix:   "",
			expected: []string{"foo/ba/buzz3", "foo/bar/buz1", "foo/bar/buz2", "foo/buzz4", "foo/buzz5", "foo6"},
			options:  []objstore.IterOption{objstore.WithRecursiveIter()},
		},
	} {
		t.Run(tc.name(), func(t *testing.T) {
			var keys []string
			err = bkt.Iter(context.Background(), tc.prefix, func(key string) error {
				keys = append(keys, key)
				return nil
			}, tc.options...)
			require.NoError(t, err)
			require.Equal(t, tc.expected, keys)
		})
	}
}

func TestUpload(t *testing.T) {
	// upload starts an Upload and returns once it has consumed the first write,
	// so it is past creating its file and is blocked waiting for more content.
	upload := func(t *testing.T) (*Bucket, *io.PipeWriter, <-chan error) {
		bkt, err := NewBucket(t.TempDir())
		require.NoError(t, err)
		t.Cleanup(func() { _ = bkt.Close() })
		pr, pw := io.Pipe()
		done := make(chan error, 1)
		go func() { done <- bkt.Upload(t.Context(), "dir/object", pr) }()
		_, err = pw.Write([]byte("partial"))
		require.NoError(t, err)
		return bkt, pw, done
	}
	listed := func(t *testing.T, bkt *Bucket) []string {
		var keys []string
		require.NoError(t, bkt.Iter(t.Context(), "", func(key string) error {
			keys = append(keys, key)
			return nil
		}, objstore.WithRecursiveIter()))
		return keys
	}

	t.Run("in flight", func(t *testing.T) {
		bkt, pw, done := upload(t)
		exists, err := bkt.Exists(t.Context(), "dir/object")
		require.NoError(t, err)
		require.False(t, exists)

		_, err = pw.Write([]byte(" content"))
		require.NoError(t, err)
		require.NoError(t, pw.Close())
		require.NoError(t, <-done)

		r, err := bkt.Get(t.Context(), "dir/object")
		require.NoError(t, err)
		defer r.Close()
		data, err := io.ReadAll(r)
		require.NoError(t, err)
		require.Equal(t, "partial content", string(data))
		require.Equal(t, []string{"dir/object"}, listed(t, bkt))
	})

	t.Run("failed", func(t *testing.T) {
		bkt, pw, done := upload(t)
		require.NoError(t, pw.CloseWithError(errors.New("boom")))
		require.ErrorContains(t, <-done, "boom")
		require.Empty(t, listed(t, bkt))
	})

	t.Run("concurrent upload of the same key", func(t *testing.T) {
		bkt, pw, done := upload(t)
		require.NoError(t, bkt.Upload(t.Context(), "dir/object", bytes.NewReader([]byte("other"))))

		_, err := pw.Write([]byte(" content"))
		require.NoError(t, err)
		require.NoError(t, pw.Close())
		require.NoError(t, <-done)

		r, err := bkt.Get(t.Context(), "dir/object")
		require.NoError(t, err)
		defer r.Close()
		data, err := io.ReadAll(r)
		require.NoError(t, err)
		require.Equal(t, "partial content", string(data))
	})
}

func TestUpload_StaleSwapFileDoesNotBlockKey(t *testing.T) {
	dir := t.TempDir()
	bkt, err := NewBucket(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = bkt.Close() })
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "dir"), 0o755))
	// Left behind by a crash during an upload with thanos-io/objstore#178.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "dir", "object.swap"), []byte("partial"), 0o644))

	require.NoError(t, bkt.Upload(t.Context(), "dir/object", bytes.NewReader([]byte("content"))))
}

func TestUpload_Conditional(t *testing.T) {
	bkt, err := NewBucket(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = bkt.Close() })
	upload := func(content string, opts ...objstore.ObjectUploadOption) error {
		return bkt.Upload(t.Context(), "dir/object", bytes.NewReader([]byte(content)), opts...)
	}
	content := func() string {
		r, err := bkt.Get(t.Context(), "dir/object")
		require.NoError(t, err)
		defer r.Close()
		data, err := io.ReadAll(r)
		require.NoError(t, err)
		return string(data)
	}

	require.NoError(t, upload("v1", objstore.WithIfNotExists()))
	err = upload("v2", objstore.WithIfNotExists())
	require.True(t, bkt.IsConditionNotMetErr(err), "got %v", err)
	require.Equal(t, "v1", content())

	attrs, err := bkt.Attributes(t.Context(), "dir/object")
	require.NoError(t, err)
	require.NotNil(t, attrs.Version)
	require.NoError(t, upload("v2", objstore.WithIfMatch(attrs.Version)))
	err = upload("v3", objstore.WithIfMatch(attrs.Version))
	require.True(t, bkt.IsConditionNotMetErr(err), "got %v", err)
	require.Equal(t, "v2", content())
}
