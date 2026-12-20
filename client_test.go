package silo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luminyra/resil"
)

func fastRetry() *resil.Retry {
	return &resil.Retry{Delay: time.Millisecond, MaxDelay: time.Millisecond}
}

func base64Sum(b []byte) string {
	sum := sha256.Sum256(b)
	return base64.StdEncoding.EncodeToString(sum[:])
}

// trickyKeys need URI encoding: reserved characters, spaces, non-ASCII
// text, repeated slashes and characters that url.PathEscape keeps.
var trickyKeys = []string{
	"plain.txt",
	"photos/2026/12/cat.jpg",
	"a b/c+d%e&f=g.txt",
	"聊天/图片/猫.png",
	"weird/~!$'()*,;:@[]#?.bin",
	"double//slash//x",
	"emoji/😀.gif",
}

func TestPutGetHeadDelete(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	ctx := t.Context()
	for _, key := range trickyKeys {
		t.Run(key, func(t *testing.T) {
			body := []byte("hello " + key)
			etag, err := c.Put(ctx, key, bytes.NewReader(body), int64(len(body)), PutOptions{
				ContentType:        "text/plain",
				ContentDisposition: Attachment("猫.txt"),
				CacheControl:       "max-age=60",
				ContentEncoding:    "identity",
				Metadata:           map[string]string{"Origin": "chat-42"},
				ChecksumSHA256:     base64Sum(body),
			})
			if err != nil {
				t.Fatal(err)
			}
			if etag != md5Hex(body) {
				t.Errorf("ETag = %q", etag)
			}
			info, err := c.Head(ctx, key)
			if err != nil {
				t.Fatal(err)
			}
			want := Info{
				Key: key, Size: int64(len(body)), ETag: etag, LastModified: testTime,
				ContentType: "text/plain", ContentDisposition: Attachment("猫.txt"),
				ContentEncoding: "identity", CacheControl: "max-age=60",
				Metadata: map[string]string{"origin": "chat-42"},
			}
			if !equalInfo(info, want) {
				t.Errorf("Head = %+v\nwant %+v", info, want)
			}
			obj, err := c.Get(ctx, key, GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			got, _ := io.ReadAll(obj.Body)
			obj.Body.Close()
			if !bytes.Equal(got, body) || !equalInfo(obj.Info, want) {
				t.Errorf("Get = %q %+v", got, obj.Info)
			}
			if err := c.Delete(ctx, key); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Head(ctx, key); !errors.Is(err, ErrNotFound) {
				t.Errorf("Head after Delete = %v", err)
			}
		})
	}
}

func equalInfo(a, b Info) bool {
	if len(a.Metadata) != len(b.Metadata) {
		return false
	}
	for k, v := range a.Metadata {
		if b.Metadata[k] != v {
			return false
		}
	}
	a.Metadata, b.Metadata = nil, nil
	return a.Key == b.Key && a.Size == b.Size && a.ETag == b.ETag && a.LastModified.Equal(b.LastModified) &&
		a.ContentType == b.ContentType && a.ContentDisposition == b.ContentDisposition &&
		a.ContentEncoding == b.ContentEncoding && a.CacheControl == b.CacheControl && a.Dir == b.Dir
}

func TestPutEmptyAndNilBody(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	if _, err := c.Put(t.Context(), "empty", nil, 0, PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if o := f.objects["empty"]; o == nil || len(o.data) != 0 {
		t.Fatalf("object = %+v", o)
	}
}

func TestPutChecksumMismatch(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	_, err := c.Put(t.Context(), "k", strings.NewReader("abc"), 3, PutOptions{ChecksumSHA256: base64Sum([]byte("xyz"))})
	var e *Error
	if !errors.As(err, &e) || e.Code != "BadDigest" || e.StatusCode != 400 || e.Key != "k" || e.RequestID != "REQ123" {
		t.Fatalf("err = %#v", err)
	}
	if got := e.Error(); got != "silo: k: BadDigest (400): checksum mismatch" {
		t.Errorf("Error() = %q", got)
	}
}

func TestPutRejectsBadInput(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	ctx := t.Context()
	if _, err := c.Put(ctx, "", strings.NewReader(""), 0, PutOptions{}); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("empty key: %v", err)
	}
	if _, err := c.Put(ctx, strings.Repeat("k", 1025), strings.NewReader(""), 0, PutOptions{}); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("long key: %v", err)
	}
	if _, err := c.Put(ctx, "bad\xff", strings.NewReader(""), 0, PutOptions{}); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("invalid UTF-8: %v", err)
	}
	if _, err := c.Put(ctx, "k", strings.NewReader(""), -1, PutOptions{}); err == nil {
		t.Error("negative size accepted")
	}
	if _, err := c.Put(ctx, "k", nil, 5, PutOptions{}); err == nil {
		t.Error("nil body of 5 bytes accepted")
	}
	for _, opts := range []PutOptions{
		{Metadata: map[string]string{"bad name": "v"}},
		{Metadata: map[string]string{"": "v"}},
		{Metadata: map[string]string{"k": "非ASCII"}},
		{ContentDisposition: "attachment; filename=\"猫.txt\""},
	} {
		if _, err := c.Put(ctx, "k", strings.NewReader(""), 0, opts); err == nil {
			t.Errorf("Put accepted %+v", opts)
		}
	}
	if len(f.requests) != 0 {
		t.Errorf("sent %d requests", len(f.requests))
	}
}

func TestGetRangeAndConditions(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	ctx := t.Context()
	etag, err := c.Put(ctx, "voice.ogg", strings.NewReader("0123456789"), 10, PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	read := func(opts GetOptions) (string, Info, error) {
		obj, err := c.Get(ctx, "voice.ogg", opts)
		if err != nil {
			return "", Info{}, err
		}
		defer obj.Body.Close()
		b, err := io.ReadAll(obj.Body)
		return string(b), obj.Info, err
	}
	for _, tt := range []struct {
		opts GetOptions
		want string
	}{
		{GetOptions{Offset: 2, Length: 3}, "234"},
		{GetOptions{Offset: 7}, "789"},
		{GetOptions{Length: 2}, "01"},
		{GetOptions{IfMatch: etag}, "0123456789"},
		{GetOptions{IfMatch: `"` + etag + `"`}, "0123456789"},
		{GetOptions{IfNoneMatch: "other"}, "0123456789"},
	} {
		got, info, err := read(tt.opts)
		if err != nil || got != tt.want || info.Size != 10 {
			t.Errorf("Get(%+v) = %q, size %d, %v", tt.opts, got, info.Size, err)
		}
	}
	if _, _, err := read(GetOptions{IfMatch: "stale"}); !errors.Is(err, ErrPreconditionFailed) {
		t.Errorf("IfMatch: %v", err)
	}
	if _, _, err := read(GetOptions{IfNoneMatch: etag}); !errors.Is(err, ErrNotModified) {
		t.Errorf("IfNoneMatch: %v", err)
	}
	if _, _, err := read(GetOptions{Offset: 50}); err == nil || !strings.Contains(err.Error(), "InvalidRange") {
		t.Errorf("past the end: %v", err)
	}
	if _, _, err := read(GetOptions{Offset: -1}); err == nil {
		t.Error("negative offset accepted")
	}
	if _, err := c.Get(ctx, "", GetOptions{}); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("empty key: %v", err)
	}
	if _, err := c.Get(ctx, "missing", GetOptions{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
	if got := quote("*"); got != "*" {
		t.Errorf("quote(*) = %q", got)
	}
}

func TestCopy(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	ctx := t.Context()
	src := "uploads/tmp/a b+c.jpg"
	if _, err := c.Put(ctx, src, strings.NewReader("img"), 3, PutOptions{ContentType: "image/jpeg"}); err != nil {
		t.Fatal(err)
	}
	etag, err := c.Copy(ctx, "media/final.jpg", src)
	if err != nil || etag != md5Hex([]byte("img")) {
		t.Fatalf("Copy = %q, %v", etag, err)
	}
	if info, err := c.Head(ctx, "media/final.jpg"); err != nil || info.ContentType != "image/jpeg" {
		t.Errorf("Head = %+v, %v", info, err)
	}
	if _, err := c.Copy(ctx, "x", "missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing source: %v", err)
	}
	if _, err := c.Copy(ctx, "", src); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("empty destination: %v", err)
	}
	if _, err := c.Copy(ctx, "x", ""); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("empty source: %v", err)
	}
}

func TestCopyErrorInsideOK(t *testing.T) {
	f := newFake(t)
	c := f.client(t, func(cfg *Config) { cfg.Retry = &resil.Retry{Attempts: 2, Delay: time.Millisecond} })
	calls := 0
	f.fail = func(r *http.Request) (int, string, bool) {
		calls++
		return 200, `<?xml version="1.0"?><Error><Code>InternalError</Code><Message>We encountered an internal error.</Message></Error>`, true
	}
	_, err := c.Copy(t.Context(), "dst", "src")
	var e *Error
	if !errors.As(err, &e) || e.Code != "InternalError" || e.StatusCode != 200 {
		t.Fatalf("err = %v", err)
	}
	if calls != 2 {
		t.Errorf("calls = %d, want 2", calls)
	}
}

func TestDecodeFailure(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	calls := 0
	f.fail = func(r *http.Request) (int, string, bool) {
		calls++
		return 200, "<CopyObjectResult><ETag>", true
	}
	if _, err := c.Copy(t.Context(), "dst", "src"); err == nil || !strings.Contains(err.Error(), "decode") || resil.IsStop(err) {
		t.Fatalf("err = %v", err)
	}
	if calls != 1 {
		t.Errorf("calls = %d", calls)
	}
}

func TestList(t *testing.T) {
	f := newFake(t)
	f.page = 2
	c := f.client(t)
	ctx := t.Context()
	keys := []string{"chat/1/a.jpg", "chat/1/b.jpg", "chat/2/c.ogg", "chat/z.txt", "other/x", "chat/1/c d.png"}
	for _, k := range keys {
		if _, err := c.Put(ctx, k, strings.NewReader(k), int64(len(k)), PutOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	collect := func(opts ListOptions) []string {
		var got []string
		for info, err := range c.List(ctx, opts) {
			if err != nil {
				t.Fatal(err)
			}
			s := info.Key
			if info.Dir {
				s += " (dir)"
			} else if info.Size != int64(len(info.Key)) || info.ETag != md5Hex([]byte(info.Key)) || !info.LastModified.Equal(testTime) {
				t.Errorf("info = %+v", info)
			}
			got = append(got, s)
		}
		return got
	}
	check := func(got []string, want ...string) {
		t.Helper()
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("got  %q\nwant %q", got, want)
		}
	}
	check(collect(ListOptions{}), "chat/1/a.jpg", "chat/1/b.jpg", "chat/1/c d.png", "chat/2/c.ogg", "chat/z.txt", "other/x")
	check(collect(ListOptions{Prefix: "chat/1/"}), "chat/1/a.jpg", "chat/1/b.jpg", "chat/1/c d.png")
	check(collect(ListOptions{Prefix: "chat/", Delimiter: "/"}), "chat/1/ (dir)", "chat/2/ (dir)", "chat/z.txt")
	check(collect(ListOptions{StartAfter: "chat/z.txt"}), "other/x")

	// Stop early: only the first page is fetched.
	f.requests = nil
	for range c.List(ctx, ListOptions{}) {
		break
	}
	if len(f.requests) != 1 {
		t.Errorf("requests = %d", len(f.requests))
	}
}

func TestListError(t *testing.T) {
	f := newFake(t)
	c := f.client(t, func(cfg *Config) { cfg.Bucket = "missing" })
	n := 0
	for info, err := range c.List(t.Context(), ListOptions{}) {
		n++
		if !errors.Is(err, ErrNoSuchBucket) || info.Key != "" {
			t.Errorf("yielded %+v, %v", info, err)
		}
	}
	if n != 1 {
		t.Errorf("yielded %d times", n)
	}
}

func TestAccessDenied(t *testing.T) {
	f := newFake(t)
	for name, edit := range map[string]func(*Config){
		"secret": func(cfg *Config) { cfg.SecretAccessKey = "wrong" },
		"key":    func(cfg *Config) { cfg.AccessKeyID = "OTHER" },
		"token":  func(cfg *Config) { cfg.SessionToken = "token" },
	} {
		c := f.client(t, edit)
		_, err := c.Put(t.Context(), "k", strings.NewReader("v"), 1, PutOptions{})
		if !errors.Is(err, ErrAccessDenied) || errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestSessionToken(t *testing.T) {
	f := newFake(t)
	f.signer.token = "session/token=="
	c := f.client(t, func(cfg *Config) { cfg.SessionToken = "session/token==" })
	if _, err := c.Put(t.Context(), "k", strings.NewReader("v"), 1, PutOptions{}); err != nil {
		t.Fatal(err)
	}
	p, err := c.PresignGet("k", time.Minute, ResponseHeaders{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p.URL, "X-Amz-Security-Token=session%2Ftoken%3D%3D") {
		t.Errorf("URL = %s", p.URL)
	}
	if resp := sendPresigned(t, p, nil); resp.StatusCode != 200 {
		t.Errorf("status %d", resp.StatusCode)
	}
}

func TestRetry(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	fails := 0
	f.fail = func(r *http.Request) (int, string, bool) {
		if fails < 2 {
			fails++
			io.Copy(io.Discard, r.Body)
			return 503, `<Error><Code>SlowDown</Code><Message>Please reduce your request rate.</Message></Error>`, true
		}
		return 0, "", false
	}
	// A seekable body is rewound and sent again.
	body := strings.NewReader("prefix-data")
	body.Seek(7, io.SeekStart)
	if _, err := c.Put(t.Context(), "k", body, 4, PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := string(f.objects["k"].data); got != "data" || fails != 2 {
		t.Errorf("stored %q after %d failures", got, fails)
	}

	// A plain reader is sent once.
	fails = 0
	_, err := c.Put(t.Context(), "k2", io.MultiReader(strings.NewReader("v")), 1, PutOptions{})
	var e *Error
	if !errors.As(err, &e) || e.Code != "SlowDown" || fails != 1 || resil.IsStop(err) {
		t.Errorf("err = %v after %d failures", err, fails)
	}

	// Retries can be turned off.
	fails = 0
	c = f.client(t, func(cfg *Config) { cfg.Retry = &resil.Retry{Attempts: 1} })
	if _, err := c.Head(t.Context(), "k"); err == nil || fails != 1 {
		t.Errorf("err = %v after %d failures", err, fails)
	}
}

type failingSeeker struct{ io.Reader }

func (failingSeeker) Seek(offset int64, whence int) (int64, error) {
	if whence == io.SeekCurrent {
		return 0, nil
	}
	return 0, errors.New("cannot seek")
}

func TestRetrySeekFailure(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	f.fail = func(r *http.Request) (int, string, bool) {
		return 500, "", true
	}
	_, err := c.Put(t.Context(), "k", failingSeeker{strings.NewReader("v")}, 1, PutOptions{})
	if err == nil || err.Error() != "cannot seek" {
		t.Errorf("err = %v", err)
	}
}

func TestTransient(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want bool
	}{
		{&Error{StatusCode: 503, Code: "ServiceUnavailable"}, true},
		{&Error{StatusCode: 500, Code: "Whatever"}, true},
		{&Error{StatusCode: 429, Code: "TooManyRequests"}, true},
		{&Error{StatusCode: 400, Code: "RequestTimeout"}, true},
		{&Error{StatusCode: 404, Code: "NoSuchKey"}, false},
		{errors.New("connection reset"), true},
		{context.Canceled, false},
		{context.DeadlineExceeded, false},
	} {
		if got := transient(tt.err); got != tt.want {
			t.Errorf("transient(%v) = %v", tt.err, got)
		}
	}
}

func TestCanceled(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.Head(ctx, "k"); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	if len(f.requests) != 0 {
		t.Errorf("requests = %d", len(f.requests))
	}
}

func TestErrorMatching(t *testing.T) {
	for _, tt := range []struct {
		e    *Error
		want []error
	}{
		{&Error{StatusCode: 404, Code: "NoSuchKey"}, []error{ErrNotFound}},
		{&Error{StatusCode: 404, Code: "NoSuchUpload"}, []error{ErrNotFound}},
		{&Error{StatusCode: 404, Code: "NotFound"}, []error{ErrNotFound}},
		{&Error{StatusCode: 404, Code: "NoSuchBucket"}, []error{ErrNoSuchBucket}},
		{&Error{StatusCode: 403, Code: "SignatureDoesNotMatch"}, []error{ErrAccessDenied}},
		{&Error{StatusCode: 412, Code: "PreconditionFailed"}, []error{ErrPreconditionFailed}},
		{&Error{StatusCode: 409, Code: "ConditionalRequestConflict"}, []error{ErrPreconditionFailed}},
		{&Error{StatusCode: 304, Code: "NotModified"}, []error{ErrNotModified}},
		{&Error{StatusCode: 400, Code: "InvalidArgument"}, nil},
	} {
		for _, target := range []error{ErrNotFound, ErrNoSuchBucket, ErrAccessDenied, ErrPreconditionFailed, ErrNotModified, ErrInvalidKey} {
			want := false
			for _, w := range tt.want {
				want = want || w == target
			}
			if got := errors.Is(tt.e, target); got != want {
				t.Errorf("errors.Is(%s, %v) = %v", tt.e.Code, target, got)
			}
		}
	}
	if got := (&Error{StatusCode: 404, Code: "NotFound"}).Error(); got != "silo: NotFound (404)" {
		t.Errorf("Error() = %q", got)
	}
}

func TestResponseErrorWithoutDocument(t *testing.T) {
	f := newFake(t)
	c := f.client(t, func(cfg *Config) { cfg.Retry = &resil.Retry{Attempts: 1} })
	for status, code := range map[int]string{403: "Forbidden", 412: "PreconditionFailed", 502: "Bad Gateway", 404: "NotFound"} {
		f.fail = func(r *http.Request) (int, string, bool) { return status, "<html>proxy</html>", true }
		_, err := c.Head(t.Context(), "k")
		var e *Error
		if !errors.As(err, &e) || e.Code != code || e.StatusCode != status {
			t.Errorf("%d: %v", status, err)
		}
	}
	f.fail = func(r *http.Request) (int, string, bool) { return 400, "<Error><Code>X</Code>", true }
	if _, err := c.Head(t.Context(), "k"); err == nil || !strings.Contains(err.Error(), "Bad Request") {
		t.Errorf("malformed document: %v", err)
	}
}

func TestTransportError(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	f.srv.Close()
	if _, err := c.Head(t.Context(), "k"); err == nil {
		t.Fatal("no error")
	}
	bad := f.client(t, func(cfg *Config) { cfg.Endpoint = "http://127.0.0.1:1" })
	bad.scheme = "ht tp"
	if _, err := bad.Head(t.Context(), "k"); err == nil {
		t.Fatal("no error for a bad URL")
	}
}

// errReader fails after its data.
type errReader struct{ n int }

func (r *errReader) Read(p []byte) (int, error) {
	if r.n == 0 {
		return 0, errors.New("read failed")
	}
	r.n--
	p[0] = '<'
	return 1, nil
}

func TestBodyReadFailure(t *testing.T) {
	f := newFake(t)
	c := f.client(t, func(cfg *Config) {
		cfg.Retry = &resil.Retry{Attempts: 1}
		cfg.Client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(&errReader{n: 1})}, nil
		})}
	})
	if err := c.Delete(t.Context(), "k"); err == nil || err.Error() != "read failed" {
		t.Errorf("err = %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRequestHeaders(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	if _, err := c.Put(t.Context(), "k", strings.NewReader("v"), 1, PutOptions{}); err != nil {
		t.Fatal(err)
	}
	r := f.requests[0]
	if r.Header.Get("Accept-Encoding") != "identity" || r.Header.Get("User-Agent") != "luminyra-silo" ||
		r.ContentLength != 1 || r.Header.Get("X-Amz-Content-Sha256") != unsignedPayload {
		t.Errorf("headers = %v, length %d", r.Header, r.ContentLength)
	}
	if strings.Contains(r.Header.Get("Authorization"), "accept-encoding") {
		t.Error("Accept-Encoding is signed")
	}
}

func TestRetryEarlyResponse(t *testing.T) {
	data := bytes.Repeat([]byte("01234567"), 8<<20)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			io.CopyN(io.Discard, r.Body, 1<<20)
			w.WriteHeader(503)
			io.WriteString(w, "<Error><Code>SlowDown</Code></Error>")
			return
		}
		hash := sha256.New()
		n, err := io.Copy(hash, r.Body)
		want := sha256.Sum256(data)
		if err != nil || n != int64(len(data)) || !bytes.Equal(hash.Sum(nil), want[:]) {
			t.Errorf("retry read %d bytes, err %v", n, err)
		}
	}))
	defer server.Close()
	c := newFake(t).client(t, func(cfg *Config) {
		cfg.Endpoint = server.URL
		cfg.Retry = &resil.Retry{Attempts: 2, Delay: time.Nanosecond}
	})
	if _, err := c.Put(t.Context(), "large", bytes.NewReader(data), int64(len(data)), PutOptions{}); err != nil || calls.Load() != 2 {
		t.Fatalf("calls %d, err %v", calls.Load(), err)
	}
}

func TestRetryWaitsForTransportClose(t *testing.T) {
	calls := 0
	closed := make(chan struct{})
	c := newFake(t).client(t, func(cfg *Config) {
		cfg.Retry = &resil.Retry{Attempts: 2, Delay: time.Nanosecond}
		cfg.Client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				go func() { time.Sleep(30 * time.Millisecond); close(closed); r.Body.Close() }()
				return &http.Response{StatusCode: 503, Body: http.NoBody}, nil
			}
			select {
			case <-closed:
			default:
				t.Error("reused body before Close")
			}
			defer r.Body.Close()
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		})}
	})
	body := struct{ io.ReadSeeker }{strings.NewReader("data")}
	if _, err := c.Put(t.Context(), "k", body, 4, PutOptions{}); err != nil {
		t.Fatal(err)
	}
	<-closed
}
