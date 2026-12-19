package storage

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

var ErrPresignUnsupported = errors.New("presigned urls require s3 storage backend")

// PresignURL generates an AWS Signature V4 query-string presigned URL for GET or PUT.
func (s *S3Storage) PresignURL(method, key string, expires time.Duration) (string, error) {
	method = strings.ToUpper(strings.TrimSpace(method))
	if method != http.MethodGet && method != http.MethodPut {
		return "", errors.New("presign method must be GET or PUT")
	}
	if expires <= 0 {
		expires = 5 * time.Minute
	}
	if expires > time.Hour {
		expires = time.Hour
	}

	rawURL, host, err := s.objectURL(key)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}

	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	credentialScope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, s.cfg.Region)

	q := u.Query()
	q.Set("X-Amz-Algorithm", "AWS4-HMAC-SHA256")
	q.Set("X-Amz-Credential", s.cfg.AccessKey+"/"+credentialScope)
	q.Set("X-Amz-Date", amzDate)
	q.Set("X-Amz-Expires", strconv.Itoa(int(expires.Seconds())))
	q.Set("X-Amz-SignedHeaders", "host")

	canonicalQuery := encodeCanonicalQuery(q)
	canonicalURI := u.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	canonicalHeaders := "host:" + host + "\n"
	canonicalRequest := strings.Join([]string{
		method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders,
		"host",
		"UNSIGNED-PAYLOAD",
	}, "\n")

	reqHash := sha256.Sum256([]byte(canonicalRequest))
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		credentialScope,
		hex.EncodeToString(reqHash[:]),
	}, "\n")

	signingKey := presignSigningKey(s.cfg.SecretKey, dateStamp, s.cfg.Region, "s3")
	mac := hmac.New(sha256.New, signingKey)
	mac.Write([]byte(stringToSign))
	sig := hex.EncodeToString(mac.Sum(nil))

	u.RawQuery = canonicalQuery + "&X-Amz-Signature=" + sig
	return u.String(), nil
}

// PresignURL delegates to S3Storage when S3 is active; returns ErrPresignUnsupported on local disk.
func (s *SwitchableStorage) PresignURL(method, key string, expires time.Duration) (string, error) {
	if s3, ok := s.active().(*S3Storage); ok {
		return s3.PresignURL(method, key, expires)
	}
	return "", ErrPresignUnsupported
}

func encodeCanonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		vals := q[k]
		sort.Strings(vals)
		for _, v := range vals {
			parts = append(parts, awsPercentEncode(k)+"="+awsPercentEncode(v))
		}
	}
	return strings.Join(parts, "&")
}

func awsPercentEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func presignSigningKey(secret, dateStamp, region, service string) []byte {
	kDate := presignHMAC([]byte("AWS4"+secret), dateStamp)
	kRegion := presignHMAC(kDate, region)
	kService := presignHMAC(kRegion, service)
	return presignHMAC(kService, "aws4_request")
}

func presignHMAC(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}
