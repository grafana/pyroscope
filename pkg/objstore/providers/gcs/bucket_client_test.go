package gcs

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"cloud.google.com/go/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"

	"github.com/grafana/pyroscope/v2/pkg/test/mocks/mockobjstore"
)

type fakeGCS struct {
	mu       sync.Mutex
	requests []string
	media    []byte
}

func (f *fakeGCS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	uploadType := r.URL.Query().Get("uploadType")
	f.mu.Lock()
	f.requests = append(f.requests, uploadType)
	f.mu.Unlock()
	if r.Method != http.MethodPost || uploadType != "multipart" {
		http.Error(w, "only single-request multipart uploads are supported", http.StatusBadRequest)
		return
	}
	media, err := readMultipartMedia(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.media = media
	f.mu.Unlock()
	writeObjectResource(w, r, len(media))
}

func readMultipartMedia(r *http.Request) ([]byte, error) {
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return nil, err
	}
	mr := multipart.NewReader(r.Body, params["boundary"])
	if _, err = mr.NextPart(); err != nil {
		return nil, fmt.Errorf("reading metadata part: %w", err)
	}
	part, err := mr.NextPart()
	if err != nil {
		return nil, fmt.Errorf("reading media part: %w", err)
	}
	return io.ReadAll(part)
}

func writeObjectResource(w http.ResponseWriter, r *http.Request, size int) {
	bucketName := strings.Split(strings.TrimPrefix(r.URL.Path, "/upload/storage/v1/b/"), "/")[0]
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"bucket":%q,"name":%q,"size":"%d"}`, bucketName, r.URL.Query().Get("name"), size)
}

func newTestBucket(t testing.TB, h http.Handler, delegate *mockobjstore.MockBucket) *bucket {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	client, err := storage.NewClient(context.Background(),
		option.WithEndpoint(srv.URL+"/storage/v1/"),
		option.WithoutAuthentication(),
		option.WithHTTPClient(srv.Client()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	b := &bucket{handle: client.Bucket("test-bucket")}
	if delegate != nil {
		b.Bucket = delegate
	}
	return b
}

func TestUploadChunkSize(t *testing.T) {
	const minChunk = googleapi.MinUploadChunkSize
	for _, tc := range []struct {
		size int64
		want int
	}{
		{size: 0, want: minChunk},
		{size: 1, want: minChunk},
		{size: minChunk - 1, want: minChunk},
		{size: minChunk, want: 2 * minChunk},
		{size: 472_000, want: 2 * minChunk},
		{size: googleapi.DefaultUploadChunkSize - 1, want: googleapi.DefaultUploadChunkSize},
	} {
		t.Run(fmt.Sprint(tc.size), func(t *testing.T) {
			assert.Equal(t, tc.want, uploadChunkSize(tc.size))
		})
	}
}

func TestBucket_Upload_KnownSizeUsesSingleRequest(t *testing.T) {
	for _, size := range []int{
		0,
		1,
		googleapi.MinUploadChunkSize - 1,
		googleapi.MinUploadChunkSize,
		472_000,
		googleapi.DefaultUploadChunkSize - 1,
	} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			fake := &fakeGCS{}
			bkt := newTestBucket(t, fake, nil)
			payload := bytes.Repeat([]byte{0xab}, size)

			require.NoError(t, bkt.Upload(context.Background(), "segment.bin", bytes.NewReader(payload)))

			assert.Equal(t, []string{"multipart"}, fake.requests)
			assert.Equal(t, payload, fake.media)
		})
	}
}

func TestBucket_Upload_Delegates(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reader io.Reader
		opts   []objstore.ObjectUploadOption
	}{
		{name: "unknown size", reader: io.MultiReader(strings.NewReader("data"))},
		{name: "default chunk size", reader: &io.LimitedReader{R: strings.NewReader(""), N: googleapi.DefaultUploadChunkSize}},
		{name: "upload options", reader: strings.NewReader("data"), opts: []objstore.ObjectUploadOption{objstore.WithIfNotExists()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			delegate := mockobjstore.NewMockBucket(t)
			bkt := newTestBucket(t, http.NotFoundHandler(), delegate)
			args := []any{context.Background(), "obj", tc.reader}
			for range tc.opts {
				args = append(args, mock.Anything)
			}
			delegate.On("Upload", args...).Return(nil).Once()

			require.NoError(t, bkt.Upload(context.Background(), "obj", tc.reader, tc.opts...))
		})
	}
}

type drainGCS struct{}

func (drainGCS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n, _ := io.Copy(io.Discard, r.Body)
	writeObjectResource(w, r, int(n))
}

func BenchmarkBucket_Upload(b *testing.B) {
	ctx := context.Background()
	bkt := newTestBucket(b, drainGCS{}, nil)
	for _, size := range []int{64 << 10, 472_000, 4 << 20} {
		payload := bytes.Repeat([]byte{0xab}, size)
		b.Run(fmt.Sprintf("size=%d/chunk=default", size), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(size))
			for b.Loop() {
				if err := bkt.upload(ctx, "segment.bin", bytes.NewReader(payload), googleapi.DefaultUploadChunkSize); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("size=%d/chunk=sized", size), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(size))
			for b.Loop() {
				if err := bkt.Upload(ctx, "segment.bin", bytes.NewReader(payload)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
