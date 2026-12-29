package s3

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/flagext"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore/providers/s3"
	"go.uber.org/atomic"
)

func TestUploadReturnsWhileCredentialRefreshIsStuck(t *testing.T) {
	release := make(chan struct{})
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(sts.Close)
	t.Cleanup(func() { close(release) })

	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(storage.Close)

	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("token"), 0o600))
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", tokenFile)
	t.Setenv("AWS_ROLE_ARN", "arn:aws:iam::000000000000:role/test")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	for _, name := range []string{"AWS_ACCESS_KEY_ID", "AWS_ACCESS_KEY", "AWS_SECRET_ACCESS_KEY", "AWS_SECRET_KEY", "AWS_SESSION_TOKEN"} {
		t.Setenv(name, "")
	}

	cfg := s3.DefaultConfig
	cfg.Bucket = "test"
	cfg.Endpoint = strings.TrimPrefix(storage.URL, "http://")
	cfg.Region = "us-east-1"
	cfg.Insecure = true
	cfg.STSEndpoint = sts.URL
	bucket, err := s3.NewBucketWithConfig(log.NewNopLogger(), cfg, "test", nil)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- bucket.Upload(ctx, "object", strings.NewReader("data")) }()

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("upload did not return after its context expired")
	}
}

func TestSTSEndpoint(t *testing.T) {
	var action atomic.String
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		action.Store(r.Form.Get("Action"))
		_, _ = fmt.Fprintf(w, `<AssumeRoleWithWebIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <AssumeRoleWithWebIdentityResult>
    <Credentials>
      <AccessKeyId>sts-access-key</AccessKeyId>
      <SecretAccessKey>sts-secret-key</SecretAccessKey>
      <SessionToken>sts-session-token</SessionToken>
      <Expiration>%s</Expiration>
    </Credentials>
  </AssumeRoleWithWebIdentityResult>
</AssumeRoleWithWebIdentityResponse>`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	}))
	t.Cleanup(sts.Close)

	var authorization, sessionToken atomic.String
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization.Store(r.Header.Get("Authorization"))
		sessionToken.Store(r.Header.Get("X-Amz-Security-Token"))
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(storage.Close)

	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("token"), 0o600))
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", tokenFile)
	t.Setenv("AWS_ROLE_ARN", "arn:aws:iam::000000000000:role/test")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	for _, name := range []string{"AWS_ACCESS_KEY_ID", "AWS_ACCESS_KEY", "AWS_SECRET_ACCESS_KEY", "AWS_SECRET_KEY", "AWS_SESSION_TOKEN"} {
		t.Setenv(name, "")
	}

	var cfg Config
	flagext.DefaultValues(&cfg)
	cfg.BucketName = "test"
	cfg.Endpoint = strings.TrimPrefix(storage.URL, "http://")
	cfg.Region = "us-east-1"
	cfg.Insecure = true
	cfg.STSEndpoint = sts.URL
	require.NoError(t, cfg.Validate())

	bucket, err := NewBucketClient(cfg, "test", log.NewNopLogger())
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, bucket.Upload(ctx, "object", strings.NewReader("data")))

	require.Equal(t, "AssumeRoleWithWebIdentity", action.Load())
	require.Contains(t, authorization.Load(), "Credential=sts-access-key/")
	require.Equal(t, "sts-session-token", sessionToken.Load())
}

func TestConfig_ValidateSTSEndpoint(t *testing.T) {
	for _, tt := range []struct {
		endpoint string
		wantErr  error
	}{
		{endpoint: ""},
		{endpoint: "https://sts.example.com"},
		{endpoint: "http://sts.example.com:4223/sts/tenant"},
		{endpoint: "sts.example.com", wantErr: errInvalidSTSEndpoint},
		{endpoint: "sts.example.com:4223", wantErr: errInvalidSTSEndpoint},
		{endpoint: "ftp://sts.example.com", wantErr: errInvalidSTSEndpoint},
		{endpoint: "https://", wantErr: errInvalidSTSEndpoint},
	} {
		t.Run(tt.endpoint, func(t *testing.T) {
			var cfg Config
			flagext.DefaultValues(&cfg)
			cfg.STSEndpoint = tt.endpoint
			require.ErrorIs(t, cfg.Validate(), tt.wantErr)
		})
	}
}
