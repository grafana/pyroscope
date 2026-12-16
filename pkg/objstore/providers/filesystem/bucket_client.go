package filesystem

import (
	"context"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"

	"github.com/thanos-io/objstore"
	"github.com/thanos-io/objstore/providers/filesystem"

	phlareobjstore "github.com/grafana/pyroscope/v2/pkg/objstore"
)

type Bucket struct {
	objstore.Bucket
	rootDir string
}

// NewBucket returns a new filesystem.Bucket.
func NewBucket(rootDir string, middlewares ...func(objstore.Bucket) (objstore.Bucket, error)) (*Bucket, error) {
	var (
		b   objstore.Bucket
		err error
	)
	b, err = filesystem.NewBucket(rootDir)
	if err != nil {
		return nil, err
	}
	for _, wrap := range middlewares {
		b, err = wrap(b)
		if err != nil {
			return nil, err
		}
	}
	return &Bucket{Bucket: b, rootDir: rootDir}, nil
}

// Upload gives the filesystem object store semantics: an object is visible only
// once its content is complete, and concurrent uploads of the same key all
// succeed, the last to finish winning. Each upload writes to a unique temporary
// name and renames it into place. In-flight temporary files are visible to Iter.
//
// Keep this when updating thanos-io/objstore. Older versions write in place, so
// readers see partial objects and overlapping uploads corrupt each other. Newer
// versions (https://github.com/thanos-io/objstore/pull/178) lock each key with a
// fixed <name>.swap file instead: a concurrent upload of the same key fails with
// "upload already in progress", and a .swap left by a crash blocks the key until
// it is deleted. See https://github.com/grafana/mimir/pull/16217.
//
// Conditional uploads go to the embedded bucket under the real name: its .swap
// lock is what makes them atomic, and a temporary name would evaluate the
// condition against the wrong object. Unconditional uploads don't take the
// .swap lock, so they can race an IfMatch or IfNotMatch upload of the same key;
// write such keys only with conditions.
func (b *Bucket) Upload(ctx context.Context, name string, r io.Reader, opts ...objstore.ObjectUploadOption) error {
	if p := objstore.ApplyObjectUploadOptions(opts...); p.IfNotExists || p.Condition != nil {
		return b.Bucket.Upload(ctx, name, r, opts...)
	}
	tmp := name + ".tmp-" + strconv.FormatUint(rand.Uint64(), 36)
	if err := b.Bucket.Upload(ctx, tmp, r, opts...); err != nil {
		_ = os.Remove(filepath.Join(b.rootDir, tmp))
		return err
	}
	return os.Rename(filepath.Join(b.rootDir, tmp), filepath.Join(b.rootDir, name))
}

func (b *Bucket) ReaderAt(ctx context.Context, filename string) (phlareobjstore.ReaderAtCloser, error) {
	f, err := os.Open(filepath.Join(b.rootDir, filename))
	if err != nil {
		return nil, err
	}

	return &FileReaderAt{File: f}, nil
}

// ReaderWithExpectedErrs implements objstore.Bucket.
func (b *Bucket) ReaderWithExpectedErrs(fn phlareobjstore.IsOpFailureExpectedFunc) phlareobjstore.BucketReader {
	return b.WithExpectedErrs(fn)
}

// WithExpectedErrs implements objstore.Bucket.
func (b *Bucket) WithExpectedErrs(fn phlareobjstore.IsOpFailureExpectedFunc) phlareobjstore.Bucket {
	if ib, ok := b.Bucket.(phlareobjstore.InstrumentedBucket); ok {
		return &Bucket{
			rootDir: b.rootDir,
			Bucket:  ib.WithExpectedErrs(fn),
		}
	}
	if ib, ok := b.Bucket.(objstore.InstrumentedBucket); ok {
		return &Bucket{
			rootDir: b.rootDir,
			Bucket:  ib.WithExpectedErrs(func(err error) bool { return fn(err) }),
		}
	}

	return b
}

type FileReaderAt struct {
	*os.File
}

func (b *FileReaderAt) ReadAt(p []byte, off int64) (n int, err error) {
	return b.File.ReadAt(p, off)
}
