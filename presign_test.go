package silo

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// sendPresigned sends p as an HTTP client that holds no credentials would.
func sendPresigned(t *testing.T, p Presigned, body []byte) *http.Response {
	t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(t.Context(), p.Method, p.URL, r)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range p.Header {
		if k != "Content-Length" { // net/http sets it from the body
			req.Header.Set(k, v)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestPresignPutGetHeadDelete(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	for _, key := range trickyKeys {
		t.Run(key, func(t *testing.T) {
			body := []byte("voice message for " + key)
			put, err := c.PresignPut(key, int64(len(body)), 10*time.Minute, PutOptions{
				ContentType:    "audio/ogg",
				Metadata:       map[string]string{"sender": "u1"},
				ChecksumSHA256: base64Sum(body),
			})
			if err != nil {
				t.Fatal(err)
			}
			wantHeader := map[string]string{
				"Content-Type":          "audio/ogg",
				"Content-Length":        strconv.Itoa(len(body)),
				"X-Amz-Meta-Sender":     "u1",
				"X-Amz-Checksum-Sha256": base64Sum(body),
			}
			if put.Method != "PUT" || !put.Expires.Equal(testTime.Add(10*time.Minute)) || !equalMaps(put.Header, wantHeader) {
				t.Errorf("Presigned = %+v", put)
			}
			if resp := sendPresigned(t, put, body); resp.StatusCode != 200 {
				t.Fatalf("PUT status %d: %s", resp.StatusCode, readAll(resp))
			}
			if o := f.objects[key]; o == nil || !bytes.Equal(o.data, body) || o.header.Get("X-Amz-Meta-Sender") != "u1" {
				t.Fatalf("stored %+v", o)
			}

			get, err := c.PresignGet(key, 0, ResponseHeaders{ContentDisposition: Attachment("语音.ogg"), ContentType: "audio/ogg", CacheControl: "private"})
			if err != nil {
				t.Fatal(err)
			}
			if !get.Expires.Equal(testTime.Add(DefaultExpiry)) {
				t.Errorf("Expires = %v", get.Expires)
			}
			resp := sendPresigned(t, get, nil)
			if got := readAll(resp); resp.StatusCode != 200 || got != string(body) ||
				resp.Header.Get("Content-Disposition") != Attachment("语音.ogg") || resp.Header.Get("Cache-Control") != "private" {
				t.Errorf("GET %d %q %v", resp.StatusCode, got, resp.Header)
			}

			head, err := c.PresignHead(key, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if resp := sendPresigned(t, head, nil); resp.StatusCode != 200 || resp.Header.Get("Content-Length") != strconv.Itoa(len(body)) {
				t.Errorf("HEAD %d", resp.StatusCode)
			}

			del, err := c.PresignDelete(key, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if resp := sendPresigned(t, del, nil); resp.StatusCode != 204 || f.objects[key] != nil {
				t.Errorf("DELETE %d", resp.StatusCode)
			}
		})
	}
}

func equalMaps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func readAll(resp *http.Response) string {
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func TestPresignPutIsBound(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	body := []byte("12345")
	put, err := c.PresignPut("avatar.png", 5, time.Minute, PutOptions{ContentType: "image/png", ChecksumSHA256: base64Sum(body)})
	if err != nil {
		t.Fatal(err)
	}
	// Another length breaks the signature.
	if resp := sendPresigned(t, put, []byte("123456")); resp.StatusCode != 403 {
		t.Errorf("longer body: status %d", resp.StatusCode)
	}
	// So does another content type.
	other := put
	other.Header = map[string]string{"Content-Type": "text/html", "X-Amz-Checksum-Sha256": base64Sum(body)}
	if resp := sendPresigned(t, other, body); resp.StatusCode != 403 {
		t.Errorf("other type: status %d", resp.StatusCode)
	}
	// Other content of the same length fails the checksum.
	if resp := sendPresigned(t, put, []byte("54321")); resp.StatusCode != 400 {
		t.Errorf("other content: status %d", resp.StatusCode)
	}
	// After expiry the URL is refused.
	f.now = testTime.Add(2 * time.Minute)
	if resp := sendPresigned(t, put, body); resp.StatusCode != 403 {
		t.Errorf("expired: status %d", resp.StatusCode)
	}

	// A negative size leaves the length open.
	f.now = testTime
	open, err := c.PresignPut("any.bin", -1, time.Minute, PutOptions{})
	if err != nil || open.Header != nil {
		t.Fatalf("PresignPut = %+v, %v", open, err)
	}
	if resp := sendPresigned(t, open, []byte("any length")); resp.StatusCode != 200 {
		t.Errorf("open length: status %d", resp.StatusCode)
	}
}

func TestPresignErrors(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	for _, ttl := range []time.Duration{-time.Second, time.Millisecond, MaxExpiry + time.Second} {
		if _, err := c.PresignGet("k", ttl, ResponseHeaders{}); err == nil {
			t.Errorf("ttl %v accepted", ttl)
		}
		if _, err := c.PresignPost(ttl, PostPolicy{Key: "k"}); err == nil {
			t.Errorf("POST ttl %v accepted", ttl)
		}
	}
	if p, err := c.PresignGet("k", MaxExpiry, ResponseHeaders{}); err != nil || !strings.Contains(p.URL, "X-Amz-Expires=604800") {
		t.Errorf("MaxExpiry: %v %v", p.URL, err)
	}
	if p, err := c.PresignGet("k", 1500*time.Millisecond, ResponseHeaders{}); err != nil || !strings.Contains(p.URL, "X-Amz-Expires=1&") {
		t.Errorf("fraction: %v %v", p.URL, err)
	}
	if _, err := c.PresignGet("", time.Minute, ResponseHeaders{}); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("empty key: %v", err)
	}
	if _, err := c.PresignPut("k", 1, time.Minute, PutOptions{Metadata: map[string]string{"a b": "c"}}); err == nil {
		t.Error("bad metadata accepted")
	}
}

func TestPresignedJSON(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	p, err := c.PresignPut("k", 3, time.Minute, PutOptions{ContentType: "image/webp"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(p)
	for _, want := range []string{`"method":"PUT"`, `"headers":{"Content-Length":"3","Content-Type":"image/webp"}`, `"expires":"2026-12-14T10:31:00Z"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("%s lacks %s", b, want)
		}
	}
}

func TestAttachment(t *testing.T) {
	for name, want := range map[string]string{
		"":           "attachment",
		"report.pdf": "attachment; filename=report.pdf",
		"a b.txt":    `attachment; filename="a b.txt"`,
		"报告.pdf":     "attachment; filename*=utf-8''%E6%8A%A5%E5%91%8A.pdf",
	} {
		if got := Attachment(name); got != want {
			t.Errorf("Attachment(%q) = %q, want %q", name, got, want)
		}
	}
}

// postForm submits form with a file named name holding data.
func postForm(t *testing.T, form PostForm, name string, data []byte, edit func(map[string]string)) *http.Response {
	t.Helper()
	fields := make(map[string]string, len(form.Fields))
	maps.Copy(fields, form.Fields)
	if edit != nil {
		edit(fields)
	}
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range fields {
		w.WriteField(k, v)
	}
	fw, _ := w.CreateFormFile("file", name)
	fw.Write(data)
	w.Close()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, form.URL, &buf)
	req.Header.Set("Content-Type", w.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestPresignPost(t *testing.T) {
	f := newFake(t)
	f.signer.token = "tok"
	c := f.client(t, func(cfg *Config) { cfg.SessionToken = "tok" })
	form, err := c.PresignPost(time.Hour, PostPolicy{
		KeyPrefix:   "u1/",
		ContentType: "image/jpeg",
		MinSize:     2,
		MaxSize:     10,
		Metadata:    map[string]string{"chat": "c9"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if form.URL != f.srv.URL+"/media/" || form.Fields["key"] != "u1/${filename}" || !form.Expires.Equal(testTime.Add(time.Hour)) ||
		form.Fields["x-amz-security-token"] != "tok" || form.Fields["x-amz-meta-chat"] != "c9" {
		t.Errorf("form = %+v", form)
	}
	raw, _ := base64.StdEncoding.DecodeString(form.Fields["policy"])
	const wantPolicy = `{"conditions":[{"bucket":"media"},["content-length-range",2,10],["starts-with","$key","u1/"],` +
		`{"Content-Type":"image/jpeg"},{"x-amz-algorithm":"AWS4-HMAC-SHA256"},` +
		`{"x-amz-credential":"AKIDTEST/20261214/auto/s3/aws4_request"},{"x-amz-date":"20261214T103000Z"},` +
		`{"x-amz-meta-chat":"c9"},{"x-amz-security-token":"tok"}],"expiration":"2026-12-14T11:30:00.000Z"}`
	if string(raw) != wantPolicy {
		t.Errorf("policy:\n%s\nwant:\n%s", raw, wantPolicy)
	}

	if resp := postForm(t, form, "cat.jpg", []byte("jpegdata"), nil); resp.StatusCode != 204 {
		t.Fatalf("status %d: %s", resp.StatusCode, readAll(resp))
	}
	if o := f.objects["u1/cat.jpg"]; o == nil || string(o.data) != "jpegdata" {
		t.Fatalf("stored %+v", o)
	}
	if resp := postForm(t, form, "big.jpg", []byte("01234567890"), nil); resp.StatusCode != 400 {
		t.Errorf("too large: status %d", resp.StatusCode)
	}
	if resp := postForm(t, form, "x.jpg", []byte("ok!"), func(m map[string]string) { m["key"] = "u2/x.jpg" }); resp.StatusCode != 403 {
		t.Errorf("other prefix: status %d", resp.StatusCode)
	}
	if resp := postForm(t, form, "x.jpg", []byte("ok!"), func(m map[string]string) { m["Content-Type"] = "text/html" }); resp.StatusCode != 403 {
		t.Errorf("other type: status %d", resp.StatusCode)
	}

	exact, err := c.PresignPost(0, PostPolicy{Key: "u1/exact.bin"})
	if err != nil {
		t.Fatal(err)
	}
	if resp := postForm(t, exact, "ignored", []byte("x"), nil); resp.StatusCode != 204 || f.objects["u1/exact.bin"] == nil {
		t.Errorf("exact key: status %d", resp.StatusCode)
	}
	if resp := postForm(t, exact, "ignored", []byte("x"), func(m map[string]string) { m["key"] = "u1/other" }); resp.StatusCode != 403 {
		t.Errorf("exact key changed: status %d", resp.StatusCode)
	}
	f.now = testTime.Add(time.Hour)
	if resp := postForm(t, exact, "ignored", []byte("x"), nil); resp.StatusCode != 403 {
		t.Errorf("expired: status %d", resp.StatusCode)
	}
}

func TestPresignPostErrors(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	for _, p := range []PostPolicy{
		{},
		{Key: "a", KeyPrefix: "b"},
		{Key: "a", MinSize: -1},
		{Key: "a", MinSize: 10, MaxSize: 5},
		{Key: "a", Metadata: map[string]string{"x": "\n"}},
		{KeyPrefix: strings.Repeat("k", 1020)},
	} {
		if _, err := c.PresignPost(time.Minute, p); err == nil {
			t.Errorf("accepted %+v", p)
		}
	}
}
