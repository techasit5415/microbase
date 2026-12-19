package storage

import (
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestS3PresignURLAndLocalFallback(t *testing.T) {
	s3, err := NewS3Storage(S3Config{
		Enabled:        true,
		Endpoint:       "https://s3.example.com",
		Bucket:         "media",
		Region:         "us-east-1",
		AccessKey:      "AKIAEXAMPLE",
		SecretKey:      "secret-example-key",
		ForcePathStyle: true,
	})
	if err != nil {
		t.Fatalf("NewS3Storage failed: %v", err)
	}

	signed, err := s3.PresignURL("PUT", "buckets/avatars/u1.png", 10*time.Minute)
	if err != nil {
		t.Fatalf("PresignURL PUT failed: %v", err)
	}
	u, err := url.Parse(signed)
	if err != nil {
		t.Fatalf("parse signed URL failed: %v", err)
	}
	q := u.Query()
	if q.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" || q.Get("X-Amz-Signature") == "" || q.Get("X-Amz-Expires") != "600" {
		t.Fatalf("missing SigV4 query params: %s", signed)
	}
	if !strings.Contains(u.Path, "/media/buckets/avatars/u1.png") {
		t.Fatalf("unexpected path: %s", u.Path)
	}

	if _, err := s3.PresignURL("DELETE", "buckets/avatars/u1.png", time.Minute); err == nil {
		t.Fatal("expected error for unsupported DELETE presign method")
	}

	sw := NewSwitchableStorage(t.TempDir(), nil)
	if _, err := sw.PresignURL("GET", "file.txt", time.Minute); !errors.Is(err, ErrPresignUnsupported) {
		t.Fatalf("expected ErrPresignUnsupported on local storage, got %v", err)
	}
}
