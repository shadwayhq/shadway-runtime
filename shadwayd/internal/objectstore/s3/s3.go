// Package s3 is an objectstore.Store over any S3-compatible endpoint, including
// Supabase Storage's S3 gateway. It speaks the four verbs the artifact store
// needs and signs them with SigV4 by hand: the AWS SDK is a large vendor
// dependency for a protocol surface this small, and shadwayd's dependency
// guard keeps vendor SDKs out of the service.
package s3

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore"
)

// Config locates and authenticates the bucket.
type Config struct {
	// Endpoint is the service base URL, e.g.
	// https://<ref>.storage.supabase.co/storage/v1/s3 or https://s3.amazonaws.com.
	// Requests use path-style addressing (endpoint/bucket/key), which every
	// S3-compatible gateway accepts and virtual-host style does not.
	Endpoint  string
	Bucket    string
	Region    string
	AccessKey string
	SecretKey string
	// HTTPClient is optional; the default client is used when nil.
	HTTPClient *http.Client
	// Now is optional and exists so tests can pin the signing time.
	Now func() time.Time
}

// Store is the client. Construct it with New.
type Store struct {
	base   *url.URL
	bucket string
	region string
	access string
	secret string
	client *http.Client
	now    func() time.Time
}

var _ objectstore.Store = (*Store)(nil)

// unsignedPayload is the SigV4 marker for a body the signature does not cover.
// Bodies are streamed (a 100 MiB PDF is not hashed twice); integrity is the
// artifact store's job via its own sha256, and transport is TLS.
const unsignedPayload = "UNSIGNED-PAYLOAD"

// New validates the config and returns a client.
func New(c Config) (*Store, error) {
	if c.Endpoint == "" || c.Bucket == "" || c.AccessKey == "" || c.SecretKey == "" {
		return nil, errors.New("s3: Endpoint, Bucket, AccessKey, and SecretKey are required")
	}
	base, err := url.Parse(c.Endpoint)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return nil, fmt.Errorf("s3: endpoint %q is not an absolute URL", c.Endpoint)
	}
	base.Path = strings.TrimRight(base.Path, "/")
	s := &Store{
		base: base, bucket: c.Bucket, region: c.Region, access: c.AccessKey, secret: c.SecretKey,
		client: c.HTTPClient, now: c.Now,
	}
	if s.region == "" {
		s.region = "us-east-1"
	}
	if s.client == nil {
		s.client = &http.Client{Timeout: 2 * time.Minute}
	}
	if s.now == nil {
		s.now = time.Now
	}
	return s, nil
}

// Put uploads the body with a single PUT. Size must match what r yields.
func (s *Store) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, s.objectURL(key), r)
	if err != nil {
		return fmt.Errorf("s3: build put %s: %w", key, err)
	}
	req.ContentLength = size
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := s.do(req)
	if err != nil {
		return fmt.Errorf("s3: put %s: %w", key, err)
	}
	defer resp.Body.Close()
	return statusError("put", key, resp)
}

// Get streams the object.
func (s *Store) Get(ctx context.Context, key string) (objectstore.Object, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.objectURL(key), nil)
	if err != nil {
		return objectstore.Object{}, fmt.Errorf("s3: build get %s: %w", key, err)
	}
	resp, err := s.do(req)
	if err != nil {
		return objectstore.Object{}, fmt.Errorf("s3: get %s: %w", key, err)
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return objectstore.Object{}, objectstore.ErrNotFound
	}
	if err := statusError("get", key, resp); err != nil {
		resp.Body.Close()
		return objectstore.Object{}, err
	}
	return objectstore.Object{Body: resp.Body, Size: resp.ContentLength}, nil
}

// Stat issues a HEAD and returns the content length.
func (s *Store) Stat(ctx context.Context, key string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, s.objectURL(key), nil)
	if err != nil {
		return 0, fmt.Errorf("s3: build head %s: %w", key, err)
	}
	resp, err := s.do(req)
	if err != nil {
		return 0, fmt.Errorf("s3: head %s: %w", key, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return 0, objectstore.ErrNotFound
	}
	if err := statusError("head", key, resp); err != nil {
		return 0, err
	}
	return resp.ContentLength, nil
}

// Delete removes the object. S3 answers 204 for an absent key too, so a
// repeated delete is not an error.
func (s *Store) Delete(ctx context.Context, key string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, s.objectURL(key), nil)
	if err != nil {
		return fmt.Errorf("s3: build delete %s: %w", key, err)
	}
	resp, err := s.do(req)
	if err != nil {
		return fmt.Errorf("s3: delete %s: %w", key, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return statusError("delete", key, resp)
}

// SignedURL returns a presigned GET. filename, when set, becomes the
// Content-Disposition the bucket serves so a browser saves the original name.
func (s *Store) SignedURL(_ context.Context, key string, ttl time.Duration, filename string) (string, error) {
	if ttl <= 0 || ttl > 7*24*time.Hour {
		return "", fmt.Errorf("s3: signed url ttl %s out of range", ttl)
	}
	u, err := url.Parse(s.objectURL(key))
	if err != nil {
		return "", fmt.Errorf("s3: object url for %s: %w", key, err)
	}
	now := s.now().UTC()
	amzDate := now.Format("20060102T150405Z")
	scope := now.Format("20060102") + "/" + s.region + "/s3/aws4_request"
	q := url.Values{}
	q.Set("X-Amz-Algorithm", "AWS4-HMAC-SHA256")
	q.Set("X-Amz-Credential", s.access+"/"+scope)
	q.Set("X-Amz-Date", amzDate)
	q.Set("X-Amz-Expires", strconv.Itoa(int(ttl.Seconds())))
	q.Set("X-Amz-SignedHeaders", "host")
	if filename != "" {
		q.Set("response-content-disposition", `attachment; filename="`+strings.ReplaceAll(filename, `"`, "")+`"`)
	}
	canonical := strings.Join([]string{
		http.MethodGet,
		canonicalPath(u.Path),
		canonicalQuery(q),
		"host:" + u.Host + "\n",
		"host",
		unsignedPayload,
	}, "\n")
	q.Set("X-Amz-Signature", s.sign(now, scope, canonical))
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// do signs and sends one request.
func (s *Store) do(req *http.Request) (*http.Response, error) {
	now := s.now().UTC()
	amzDate := now.Format("20060102T150405Z")
	scope := now.Format("20060102") + "/" + s.region + "/s3/aws4_request"
	req.Header.Set("Host", req.URL.Host)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", unsignedPayload)

	signed := []string{"host", "x-amz-content-sha256", "x-amz-date"}
	if req.Header.Get("Content-Type") != "" {
		signed = append(signed, "content-type")
	}
	sort.Strings(signed)
	var hdrs strings.Builder
	for _, h := range signed {
		v := req.Header.Get(h)
		if h == "host" {
			v = req.URL.Host
		}
		hdrs.WriteString(h + ":" + strings.TrimSpace(v) + "\n")
	}
	signedList := strings.Join(signed, ";")
	canonical := strings.Join([]string{
		req.Method,
		canonicalPath(req.URL.Path),
		canonicalQuery(req.URL.Query()),
		hdrs.String(),
		signedList,
		unsignedPayload,
	}, "\n")
	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		s.access, scope, signedList, s.sign(now, scope, canonical)))
	return s.client.Do(req)
}

// sign derives the SigV4 signature for a canonical request.
func (s *Store) sign(now time.Time, scope, canonical string) string {
	sum := sha256.Sum256([]byte(canonical))
	toSign := strings.Join([]string{
		"AWS4-HMAC-SHA256", now.Format("20060102T150405Z"), scope, hex.EncodeToString(sum[:]),
	}, "\n")
	k := hmacSHA256([]byte("AWS4"+s.secret), now.Format("20060102"))
	k = hmacSHA256(k, s.region)
	k = hmacSHA256(k, "s3")
	k = hmacSHA256(k, "aws4_request")
	return hex.EncodeToString(hmacSHA256(k, toSign))
}

func (s *Store) objectURL(key string) string {
	// Escape each segment but keep the slashes: S3 keys are hierarchical in
	// the URL even though the bucket is flat.
	segs := strings.Split(key, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return s.base.String() + "/" + url.PathEscape(s.bucket) + "/" + strings.Join(segs, "/")
}

// canonicalPath re-encodes a path the way SigV4 expects (each segment
// URI-encoded, slashes kept).
func canonicalPath(p string) string {
	if p == "" {
		return "/"
	}
	segs := strings.Split(p, "/")
	for i, seg := range segs {
		unescaped, err := url.PathUnescape(seg)
		if err != nil {
			unescaped = seg
		}
		segs[i] = awsEscape(unescaped)
	}
	return strings.Join(segs, "/")
}

func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		for _, v := range vals {
			parts = append(parts, awsEscape(k)+"="+awsEscape(v))
		}
	}
	return strings.Join(parts, "&")
}

// awsEscape is RFC 3986 percent-encoding with the unreserved set AWS uses;
// url.QueryEscape differs on space and tilde.
func awsEscape(s string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9', c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&15])
		}
	}
	return b.String()
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

func statusError(verb, key string, resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return fmt.Errorf("s3: %s %s: status %d: %s", verb, key, resp.StatusCode, strings.TrimSpace(string(body)))
}
