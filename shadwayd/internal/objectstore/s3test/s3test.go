// Package s3test is a fake S3-compatible bucket for tests. It serves the four
// verbs the client uses, verifies SigV4 signatures against the configured
// secret (so a signing regression fails here, not against a real bucket), and
// honors presigned GETs.
package s3test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Server is the fake bucket. Objects are keyed by "bucket/key".
type Server struct {
	// AccessKey and SecretKey are the credentials the fake accepts.
	AccessKey, SecretKey string
	// Region is the region signatures must be scoped to.
	Region string

	srv     *httptest.Server
	mu      sync.Mutex
	objects map[string]object
	// Requests records every verified request, for assertions.
	Requests []string
}

type object struct {
	body        []byte
	contentType string
}

// New starts the fake. Close it when done.
func New(accessKey, secretKey, region string) *Server {
	s := &Server{AccessKey: accessKey, SecretKey: secretKey, Region: region, objects: make(map[string]object)}
	s.srv = httptest.NewServer(http.HandlerFunc(s.handle))
	return s
}

// URL is the endpoint to configure the client with.
func (s *Server) URL() string { return s.srv.URL }

// Close stops the server.
func (s *Server) Close() { s.srv.Close() }

// Object returns a stored object's bytes and content type, for assertions.
func (s *Server) Object(bucket, key string) ([]byte, string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objects[bucket+"/"+key]
	return o.body, o.contentType, ok
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	if !s.verify(w, r) {
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	s.mu.Lock()
	s.Requests = append(s.Requests, r.Method+" "+path)
	s.mu.Unlock()

	switch r.Method {
	case http.MethodPut:
		body, err := io.ReadAll(r.Body)
		if err != nil || int64(len(body)) != r.ContentLength {
			http.Error(w, "BadDigest", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.objects[path] = object{body: body, contentType: r.Header.Get("Content-Type")}
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	case http.MethodGet, http.MethodHead:
		s.mu.Lock()
		o, ok := s.objects[path]
		s.mu.Unlock()
		if !ok {
			http.Error(w, "NoSuchKey", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(o.body)))
		if o.contentType != "" {
			w.Header().Set("Content-Type", o.contentType)
		}
		if cd := r.URL.Query().Get("response-content-disposition"); cd != "" {
			w.Header().Set("Content-Disposition", cd)
		}
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			w.Write(o.body)
		}
	case http.MethodDelete:
		s.mu.Lock()
		delete(s.objects, path)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "MethodNotAllowed", http.StatusMethodNotAllowed)
	}
}

// verify checks either a presigned query or an Authorization header by
// recomputing the SigV4 signature. It writes a 403 and returns false on any
// mismatch.
func (s *Server) verify(w http.ResponseWriter, r *http.Request) bool {
	q := r.URL.Query()
	var (
		credential, signedHeaders, given, amzDate string
		presigned                                 bool
	)
	if q.Get("X-Amz-Signature") != "" {
		presigned = true
		credential, signedHeaders, given, amzDate = q.Get("X-Amz-Credential"), q.Get("X-Amz-SignedHeaders"), q.Get("X-Amz-Signature"), q.Get("X-Amz-Date")
		exp, err := strconv.Atoi(q.Get("X-Amz-Expires"))
		issued, terr := time.Parse("20060102T150405Z", amzDate)
		if err != nil || terr != nil || time.Now().After(issued.Add(time.Duration(exp)*time.Second)) {
			http.Error(w, "AccessDenied: expired", http.StatusForbidden)
			return false
		}
		q.Del("X-Amz-Signature")
	} else {
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") {
			http.Error(w, "AccessDenied: no signature", http.StatusForbidden)
			return false
		}
		for part := range strings.SplitSeq(strings.TrimPrefix(auth, "AWS4-HMAC-SHA256 "), ",") {
			k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
			switch k {
			case "Credential":
				credential = v
			case "SignedHeaders":
				signedHeaders = v
			case "Signature":
				given = v
			}
		}
		amzDate = r.Header.Get("X-Amz-Date")
	}
	access, scope, ok := strings.Cut(credential, "/")
	if !ok || access != s.AccessKey || !strings.HasSuffix(scope, "/"+s.Region+"/s3/aws4_request") {
		http.Error(w, "AccessDenied: credential", http.StatusForbidden)
		return false
	}

	var hdrs strings.Builder
	for h := range strings.SplitSeq(signedHeaders, ";") {
		v := r.Header.Get(h)
		if h == "host" {
			v = r.Host
		}
		hdrs.WriteString(h + ":" + strings.TrimSpace(v) + "\n")
	}
	payload := "UNSIGNED-PAYLOAD"
	if !presigned {
		payload = r.Header.Get("X-Amz-Content-Sha256")
	}
	canonical := strings.Join([]string{
		r.Method, canonicalPath(r.URL.Path), canonicalQuery(q), hdrs.String(), signedHeaders, payload,
	}, "\n")
	sum := sha256.Sum256([]byte(canonical))
	toSign := strings.Join([]string{"AWS4-HMAC-SHA256", amzDate, scope, hex.EncodeToString(sum[:])}, "\n")
	day := scope[:strings.Index(scope, "/")]
	k := mac([]byte("AWS4"+s.SecretKey), day)
	k = mac(k, s.Region)
	k = mac(k, "s3")
	k = mac(k, "aws4_request")
	want := hex.EncodeToString(mac(k, toSign))
	if !hmac.Equal([]byte(want), []byte(given)) {
		http.Error(w, "SignatureDoesNotMatch", http.StatusForbidden)
		return false
	}
	return true
}

func canonicalPath(p string) string {
	segs := strings.Split(p, "/")
	for i, seg := range segs {
		unescaped, err := url.PathUnescape(seg)
		if err != nil {
			unescaped = seg
		}
		segs[i] = escape(unescaped)
	}
	return strings.Join(segs, "/")
}

func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		for _, v := range vals {
			parts = append(parts, escape(k)+"="+escape(v))
		}
	}
	return strings.Join(parts, "&")
}

func escape(s string) string {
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

func mac(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}
