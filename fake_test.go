package silo

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeS3 emulates the parts of the S3 API that the client uses, keeping
// objects in memory. It verifies every signature from the request as it
// arrived, so a mismatch between what the client signs and what it sends
// fails like it would against S3.
type fakeS3 struct {
	t       *testing.T
	srv     *httptest.Server
	bucket  string
	signer  *signer
	now     time.Time
	page    int // keys per list page
	mu      sync.Mutex
	objects map[string]*fakeObject
	uploads map[string]map[int][]byte
	seq     int
	// fail, when it returns true, answers the request with status and
	// body instead.
	fail     func(r *http.Request) (status int, body string, ok bool)
	requests []*http.Request
}

type fakeObject struct {
	data     []byte
	header   http.Header
	etag     string
	modified time.Time
}

var testTime = time.Date(2026, time.December, 14, 10, 30, 0, 0, time.UTC)

const (
	testBucket = "media"
	testKey    = "AKIDTEST"
	testSecret = "secret/key+test"
)

func newFake(t *testing.T) *fakeS3 {
	t.Helper()
	f := &fakeS3{
		t:       t,
		bucket:  testBucket,
		signer:  &signer{accessKey: testKey, secret: testSecret, region: "auto"},
		now:     testTime,
		page:    1000,
		objects: map[string]*fakeObject{},
		uploads: map[string]map[int][]byte{},
	}
	f.srv = httptest.NewServer(f)
	t.Cleanup(f.srv.Close)
	return f
}

// client returns a path-style client for the fake, which listens on
// 127.0.0.1.
func (f *fakeS3) client(t *testing.T, edit ...func(*Config)) *Client {
	t.Helper()
	cfg := Config{
		Endpoint:        f.srv.URL,
		Region:          "auto",
		Bucket:          f.bucket,
		AccessKeyID:     testKey,
		SecretAccessKey: testSecret,
		Retry:           fastRetry(),
		Now:             func() time.Time { return testTime },
	}
	for _, e := range edit {
		e(&cfg)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// dialer sends every connection to the fake, whatever the host name, to
// test virtual-hosted addressing.
func (f *fakeS3) dialer() *http.Client {
	addr := f.srv.Listener.Addr().String()
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	}}
}

func xmlError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("X-Amz-Request-Id", "REQ123")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>`+"\n"+`<Error><Code>%s</Code><Message>%s</Message><RequestId>REQ123</RequestId></Error>`, code, msg)
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r)
	if f.fail != nil {
		if status, body, ok := f.fail(r); ok {
			w.WriteHeader(status)
			io.WriteString(w, body)
			return
		}
	}
	rawPath, _, _ := strings.Cut(r.RequestURI, "?")
	// The client sends a canonical query; a presigned URL appends the
	// signature to one.
	pq := r.URL.Query()
	pq.Del("X-Amz-Signature")
	if query, _, _ := strings.Cut(r.URL.RawQuery, "&X-Amz-Signature="); query != canonicalQuery(pq) {
		f.t.Errorf("query %q is not canonical", r.URL.RawQuery)
	}

	// Resolve the bucket and key from the host or the path.
	var bucket, key string
	if host, _, _ := strings.Cut(r.Host, ":"); host != "127.0.0.1" {
		bucket, _, _ = strings.Cut(host, ".")
		key = strings.TrimPrefix(r.URL.Path, "/")
	} else {
		bucket, key, _ = strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	}
	if bucket != f.bucket {
		xmlError(w, http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist")
		return
	}
	if r.Method == http.MethodPost && key == "" {
		f.postObject(w, r)
		return
	}
	if !f.verify(w, r, rawPath) {
		return
	}
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodGet && key == "":
		f.list(w, q)
	case r.Method == http.MethodPost && q.Has("uploads"):
		f.seq++
		id := "upload-" + strconv.Itoa(f.seq)
		f.uploads[id] = map[int][]byte{}
		fmt.Fprintf(w, `<InitiateMultipartUploadResult><Bucket>%s</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, bucket, key, id)
	case q.Has("uploadId"):
		f.multipart(w, r, key, q)
	case r.Method == http.MethodPut && r.Header.Get("X-Amz-Copy-Source") != "":
		src, err := url.PathUnescape(r.Header.Get("X-Amz-Copy-Source"))
		if err != nil || !strings.HasPrefix(src, "/"+f.bucket+"/") {
			xmlError(w, http.StatusBadRequest, "InvalidArgument", "bad copy source")
			return
		}
		o, ok := f.objects[strings.TrimPrefix(src, "/"+f.bucket+"/")]
		if !ok {
			xmlError(w, http.StatusNotFound, "NoSuchKey", "The specified key does not exist.")
			return
		}
		cp := *o
		f.objects[key] = &cp
		fmt.Fprintf(w, `<CopyObjectResult><LastModified>2026-12-14T10:30:00.000Z</LastModified><ETag>"%s"</ETag></CopyObjectResult>`, o.etag)
	case r.Method == http.MethodPut:
		data, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		if r.Header.Get("Content-Length") == "" && r.ContentLength < 0 {
			xmlError(w, http.StatusLengthRequired, "MissingContentLength", "length required")
			return
		}
		if sum := r.Header.Get("X-Amz-Checksum-Sha256"); sum != "" {
			if sum != base64Sum(data) {
				xmlError(w, http.StatusBadRequest, "BadDigest", "checksum mismatch")
				return
			}
		}
		o := &fakeObject{data: data, header: http.Header{}, etag: md5Hex(data), modified: f.now}
		for name, v := range r.Header {
			if strings.HasPrefix(name, "X-Amz-Meta-") || slices.Contains([]string{"Content-Type", "Content-Disposition", "Content-Encoding", "Cache-Control"}, name) {
				o.header[name] = v
			}
		}
		f.objects[key] = o
		w.Header().Set("ETag", `"`+o.etag+`"`)
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		f.get(w, r, key)
	case r.Method == http.MethodDelete:
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		xmlError(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "method not allowed")
	}
}

// verify checks the request's header or query signature.
func (f *fakeS3) verify(w http.ResponseWriter, r *http.Request, rawPath string) bool {
	q := r.URL.Query()
	if q.Has("X-Amz-Signature") {
		date, _ := time.Parse(amzDateFormat, q.Get("X-Amz-Date"))
		expires, _ := strconv.Atoi(q.Get("X-Amz-Expires"))
		if f.now.After(date.Add(time.Duration(expires) * time.Second)) {
			xmlError(w, http.StatusForbidden, "AccessDenied", "Request has expired")
			return false
		}
		if q.Get("X-Amz-Security-Token") != f.signer.token {
			xmlError(w, http.StatusForbidden, "InvalidToken", "token mismatch")
			return false
		}
		sig := q.Get("X-Amz-Signature")
		q.Del("X-Amz-Signature")
		h := f.signedHeaders(r, strings.Split(q.Get("X-Amz-SignedHeaders"), ";"))
		got := f.signer.sign(r.Method, rawPath, canonicalQuery(q), h, unsignedPayload, date)
		if got.signature != sig {
			xmlError(w, http.StatusForbidden, "SignatureDoesNotMatch", "presigned signature mismatch")
			return false
		}
		return true
	}
	auth := r.Header.Get("Authorization")
	var cred, signedList, sig string
	for part := range strings.SplitSeq(strings.TrimPrefix(auth, algorithm+" "), ",") {
		k, v, _ := strings.Cut(part, "=")
		switch k {
		case "Credential":
			cred = v
		case "SignedHeaders":
			signedList = v
		case "Signature":
			sig = v
		}
	}
	if !strings.HasPrefix(cred, f.signer.accessKey+"/") {
		xmlError(w, http.StatusForbidden, "InvalidAccessKeyId", "unknown key")
		return false
	}
	if r.Header.Get("X-Amz-Security-Token") != f.signer.token {
		xmlError(w, http.StatusForbidden, "InvalidToken", "token mismatch")
		return false
	}
	date, _ := time.Parse(amzDateFormat, r.Header.Get("X-Amz-Date"))
	payload := r.Header.Get("X-Amz-Content-Sha256")
	if payload != unsignedPayload {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if hashHex(body) != payload {
			xmlError(w, http.StatusBadRequest, "XAmzContentSHA256Mismatch", "payload hash mismatch")
			return false
		}
	}
	names := strings.Split(signedList, ";")
	for _, required := range []string{"host", "x-amz-date", "x-amz-content-sha256"} {
		if !slices.Contains(names, required) {
			f.t.Errorf("%s is not signed", required)
		}
	}
	got := f.signer.sign(r.Method, rawPath, canonicalQuery(q), f.signedHeaders(r, names), payload, date)
	if got.signature != sig {
		xmlError(w, http.StatusForbidden, "SignatureDoesNotMatch", "The request signature we calculated does not match")
		return false
	}
	return true
}

func (f *fakeS3) signedHeaders(r *http.Request, names []string) http.Header {
	h := http.Header{}
	for _, name := range names {
		switch name {
		case "host":
			h.Set("Host", r.Host)
		case "content-length":
			h.Set("Content-Length", strconv.FormatInt(r.ContentLength, 10))
		default:
			h[name] = r.Header.Values(name)
		}
	}
	return h
}

func (f *fakeS3) get(w http.ResponseWriter, r *http.Request, key string) {
	o, ok := f.objects[key]
	if !ok {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		xmlError(w, http.StatusNotFound, "NoSuchKey", "The specified key does not exist.")
		return
	}
	if m := r.Header.Get("If-Match"); m != "" && m != `"`+o.etag+`"` {
		xmlError(w, http.StatusPreconditionFailed, "PreconditionFailed", "At least one of the preconditions you specified did not hold.")
		return
	}
	if m := r.Header.Get("If-None-Match"); m != "" && m == `"`+o.etag+`"` {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h := w.Header()
	maps.Copy(h, o.header)
	q := r.URL.Query()
	for param, name := range map[string]string{"response-content-type": "Content-Type", "response-content-disposition": "Content-Disposition", "response-cache-control": "Cache-Control"} {
		if v := q.Get(param); v != "" {
			h.Set(name, v)
		}
	}
	h.Set("ETag", `"`+o.etag+`"`)
	h.Set("Last-Modified", o.modified.Format(http.TimeFormat))
	data := o.data
	status := http.StatusOK
	if rg := r.Header.Get("Range"); rg != "" {
		spec := strings.TrimPrefix(rg, "bytes=")
		from, to, _ := strings.Cut(spec, "-")
		start, _ := strconv.Atoi(from)
		end := len(data) - 1
		if to != "" {
			end, _ = strconv.Atoi(to)
		}
		if start >= len(data) {
			xmlError(w, http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "The requested range is not satisfiable")
			return
		}
		end = min(end, len(data)-1)
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		data = data[start : end+1]
		status = http.StatusPartialContent
	}
	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	if r.Method == http.MethodGet {
		w.Write(data)
	}
}

func (f *fakeS3) list(w http.ResponseWriter, q url.Values) {
	if q.Get("list-type") != "2" {
		xmlError(w, http.StatusBadRequest, "InvalidArgument", "list-type")
		return
	}
	prefix, delim := q.Get("prefix"), q.Get("delimiter")
	after := max(q.Get("start-after"), q.Get("continuation-token"))
	type entry struct {
		name string
		dir  bool
	}
	var entries []entry
	seen := map[string]bool{}
	for _, k := range slices.Sorted(maps.Keys(f.objects)) {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		e := entry{name: k}
		if delim != "" {
			if i := strings.Index(k[len(prefix):], delim); i >= 0 {
				e = entry{name: k[:len(prefix)+i+len(delim)], dir: true}
			}
		}
		if e.name <= after || seen[e.name] {
			continue
		}
		seen[e.name] = true
		entries = append(entries, e)
	}
	truncated := len(entries) > f.page
	if truncated {
		entries = entries[:f.page]
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
	fmt.Fprintf(&b, "<IsTruncated>%t</IsTruncated>", truncated)
	if truncated {
		fmt.Fprintf(&b, "<NextContinuationToken>%s</NextContinuationToken>", xmlEscape(entries[len(entries)-1].name))
	}
	// S3 lists the objects first and the common prefixes after them.
	for _, e := range entries {
		if o := f.objects[e.name]; !e.dir {
			fmt.Fprintf(&b, `<Contents><Key>%s</Key><LastModified>2026-12-14T10:30:00.000Z</LastModified><ETag>"%s"</ETag><Size>%d</Size></Contents>`, xmlEscape(e.name), o.etag, len(o.data))
		}
	}
	for _, e := range entries {
		if e.dir {
			fmt.Fprintf(&b, "<CommonPrefixes><Prefix>%s</Prefix></CommonPrefixes>", xmlEscape(e.name))
		}
	}
	b.WriteString("</ListBucketResult>")
	io.WriteString(w, b.String())
}

func xmlEscape(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

func (f *fakeS3) multipart(w http.ResponseWriter, r *http.Request, key string, q url.Values) {
	id := q.Get("uploadId")
	parts, ok := f.uploads[id]
	if !ok {
		xmlError(w, http.StatusNotFound, "NoSuchUpload", "The specified upload does not exist.")
		return
	}
	switch r.Method {
	case http.MethodPut:
		n, _ := strconv.Atoi(q.Get("partNumber"))
		data, _ := io.ReadAll(r.Body)
		parts[n] = data
		w.Header().Set("ETag", `"`+md5Hex(data)+`"`)
	case http.MethodGet:
		marker, _ := strconv.Atoi(q.Get("part-number-marker"))
		var numbers []int
		for _, n := range slices.Sorted(maps.Keys(parts)) {
			if n > marker {
				numbers = append(numbers, n)
			}
		}
		truncated := len(numbers) > 2
		if truncated {
			numbers = numbers[:2]
		}
		fmt.Fprintf(w, "<ListPartsResult><IsTruncated>%t</IsTruncated>", truncated)
		if truncated {
			fmt.Fprintf(w, "<NextPartNumberMarker>%d</NextPartNumberMarker>", numbers[len(numbers)-1])
		}
		for _, n := range numbers {
			fmt.Fprintf(w, `<Part><PartNumber>%d</PartNumber><ETag>"%s"</ETag><Size>%d</Size></Part>`, n, md5Hex(parts[n]), len(parts[n]))
		}
		io.WriteString(w, "</ListPartsResult>")
	case http.MethodPost:
		var req completeRequest
		if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
			xmlError(w, http.StatusBadRequest, "MalformedXML", err.Error())
			return
		}
		var data []byte
		for i, p := range req.Parts {
			part, ok := parts[p.Number]
			if !ok || p.ETag != `"`+md5Hex(part)+`"` || (i > 0 && p.Number <= req.Parts[i-1].Number) {
				// S3 reports this inside a 200 response.
				w.WriteHeader(http.StatusOK)
				io.WriteString(w, `<Error><Code>InvalidPart</Code><Message>One or more of the specified parts could not be found.</Message></Error>`)
				return
			}
			data = append(data, part...)
		}
		delete(f.uploads, id)
		etag := md5Hex(data) + "-" + strconv.Itoa(len(req.Parts))
		f.objects[key] = &fakeObject{data: data, header: http.Header{}, etag: etag, modified: f.now}
		fmt.Fprintf(w, `<CompleteMultipartUploadResult><Key>%s</Key><ETag>"%s"</ETag></CompleteMultipartUploadResult>`, xmlEscape(key), etag)
	case http.MethodDelete:
		delete(f.uploads, id)
		w.WriteHeader(http.StatusNoContent)
	}
}

// postObject handles a browser POST upload, checking the policy.
func (f *fakeS3) postObject(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		xmlError(w, http.StatusBadRequest, "MalformedPOSTRequest", err.Error())
		return
	}
	field := func(name string) string { return r.FormValue(name) }
	policy := field("policy")
	date, _ := time.Parse(amzDateFormat, field("x-amz-date"))
	if f.signer.signPolicy(policy, date) != field("x-amz-signature") {
		xmlError(w, http.StatusForbidden, "SignatureDoesNotMatch", "policy signature")
		return
	}
	raw, _ := base64.StdEncoding.DecodeString(policy)
	var doc struct {
		Expiration string            `json:"expiration"`
		Conditions []json.RawMessage `json:"conditions"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		xmlError(w, http.StatusBadRequest, "InvalidPolicyDocument", err.Error())
		return
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		xmlError(w, http.StatusBadRequest, "MalformedPOSTRequest", "no file")
		return
	}
	data, _ := io.ReadAll(file)
	key := field("key")
	if exp, _ := time.Parse("2006-01-02T15:04:05.000Z", doc.Expiration); f.now.After(exp) {
		xmlError(w, http.StatusForbidden, "AccessDenied", "Invalid according to Policy: Policy expired.")
		return
	}
	for _, c := range doc.Conditions {
		var eq map[string]string
		if json.Unmarshal(c, &eq) == nil {
			for name, v := range eq {
				got := field(name)
				if name == "bucket" {
					got = f.bucket
				}
				if got != v {
					xmlError(w, http.StatusForbidden, "AccessDenied", "Invalid according to Policy: "+name)
					return
				}
			}
			continue
		}
		var arr []any
		json.Unmarshal(c, &arr)
		switch arr[0] {
		case "content-length-range":
			if n := float64(len(data)); n < arr[1].(float64) || n > arr[2].(float64) {
				xmlError(w, http.StatusBadRequest, "EntityTooLarge", "size outside the policy range")
				return
			}
		case "eq":
			if key != arr[2] {
				xmlError(w, http.StatusForbidden, "AccessDenied", "Invalid according to Policy: key")
				return
			}
		case "starts-with":
			if !strings.HasPrefix(key, arr[2].(string)) {
				xmlError(w, http.StatusForbidden, "AccessDenied", "Invalid according to Policy: key prefix")
				return
			}
		}
	}
	_, header, _ := r.FormFile("file")
	key = strings.ReplaceAll(key, "${filename}", header.Filename)
	f.objects[key] = &fakeObject{data: data, header: http.Header{"Content-Type": {field("Content-Type")}}, etag: md5Hex(data), modified: f.now}
	w.WriteHeader(http.StatusNoContent)
}

func md5Hex(b []byte) string {
	sum := md5.Sum(b)
	return hex.EncodeToString(sum[:])
}
