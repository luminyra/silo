package silo

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestMultipart(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	ctx := t.Context()
	key := "videos/clip 1.mp4"
	u, err := c.CreateUpload(ctx, key, PutOptions{ContentType: "video/mp4", ChecksumSHA256: "ignored"})
	if err != nil {
		t.Fatal(err)
	}
	if u.Key != key || u.ID == "" {
		t.Fatalf("Upload = %+v", u)
	}
	chunks := []string{"aaaa", "bbbb", "cc"}
	var parts []Part
	// Upload out of order; Complete sorts.
	for _, i := range []int{2, 0, 1} {
		p, err := u.PutPart(ctx, i+1, strings.NewReader(chunks[i]), int64(len(chunks[i])))
		if err != nil {
			t.Fatal(err)
		}
		if p.Number != i+1 || p.ETag != md5Hex([]byte(chunks[i])) || p.Size != int64(len(chunks[i])) {
			t.Errorf("Part = %+v", p)
		}
		parts = append(parts, p)
	}
	listed, err := c.Upload(key, u.ID).Parts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 3 || listed[0].Number != 1 || listed[2].Number != 3 || listed[1].ETag != md5Hex([]byte("bbbb")) || listed[2].Size != 2 {
		t.Errorf("Parts = %+v", listed)
	}
	etag, err := c.Upload(key, u.ID).Complete(ctx, parts)
	if err != nil {
		t.Fatal(err)
	}
	if etag != md5Hex([]byte("aaaabbbbcc"))+"-3" {
		t.Errorf("ETag = %q", etag)
	}
	obj, err := c.Get(ctx, key, GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(obj.Body)
	obj.Body.Close()
	if string(got) != "aaaabbbbcc" {
		t.Errorf("object = %q", got)
	}
	// The upload is gone.
	if err := u.Abort(ctx); !errors.Is(err, ErrNotFound) {
		t.Errorf("Abort after Complete: %v", err)
	}
}

func TestMultipartPresigned(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	ctx := t.Context()
	u, err := c.CreateUpload(ctx, "big.zip", PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var parts []Part
	for i, chunk := range []string{"part-one", "part-two"} {
		p, err := u.PresignPart(i+1, int64(len(chunk)), time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(p.URL, "partNumber="+string(rune('1'+i))) || !strings.Contains(p.URL, "uploadId="+u.ID) {
			t.Errorf("URL = %s", p.URL)
		}
		resp := sendPresigned(t, p, []byte(chunk))
		if resp.StatusCode != 200 {
			t.Fatalf("status %d: %s", resp.StatusCode, readAll(resp))
		}
		// A client reports the quoted header as it is.
		parts = append(parts, Part{Number: i + 1, ETag: resp.Header.Get("ETag")})
	}
	open, err := u.PresignPart(3, -1, time.Hour)
	if err != nil || open.Header != nil {
		t.Fatalf("open part = %+v, %v", open, err)
	}
	if _, err := u.Complete(ctx, parts); err != nil {
		t.Fatal(err)
	}
	if string(f.objects["big.zip"].data) != "part-onepart-two" {
		t.Errorf("object = %q", f.objects["big.zip"].data)
	}
}

func TestMultipartErrors(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	ctx := t.Context()
	u, err := c.CreateUpload(ctx, "k", PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	p, err := u.PutPart(ctx, 1, bytes.NewReader([]byte("x")), 1)
	if err != nil {
		t.Fatal(err)
	}
	// An unknown part is reported inside a 200 response.
	if _, err := u.Complete(ctx, []Part{p, {Number: 2, ETag: "nope"}}); err == nil || !strings.Contains(err.Error(), "InvalidPart") {
		t.Errorf("unknown part: %v", err)
	}
	if _, err := u.Complete(ctx, []Part{p, p}); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Errorf("repeated part: %v", err)
	}
	if _, err := u.Complete(ctx, nil); err == nil {
		t.Error("no parts accepted")
	}
	for _, n := range []int{0, MaxParts + 1} {
		if _, err := u.PutPart(ctx, n, strings.NewReader("x"), 1); err == nil {
			t.Errorf("part %d accepted", n)
		}
		if _, err := u.PresignPart(n, 1, time.Minute); err == nil {
			t.Errorf("presigned part %d accepted", n)
		}
	}
	if _, err := u.PutPart(ctx, 1, strings.NewReader("x"), -1); err == nil {
		t.Error("negative size accepted")
	}
	sent := len(f.requests)
	if _, err := u.PutPart(ctx, 1, nil, 5); err == nil {
		t.Error("nil body of 5 bytes accepted")
	}
	if len(f.requests) != sent {
		t.Error("nil body of 5 bytes sent")
	}
	if err := u.Abort(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := u.PutPart(ctx, 1, strings.NewReader("x"), 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("after Abort: %v", err)
	}
	if _, err := u.Parts(ctx); !errors.Is(err, ErrNotFound) {
		t.Errorf("Parts after Abort: %v", err)
	}

	var zero Upload
	if _, err := zero.Parts(ctx); err == nil {
		t.Error("zero Upload accepted")
	}
	if _, err := c.Upload("", "id").Complete(ctx, []Part{p}); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("empty key: %v", err)
	}
	if _, err := c.CreateUpload(ctx, "", PutOptions{}); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("CreateUpload empty key: %v", err)
	}
	if _, err := c.CreateUpload(ctx, "k", PutOptions{Metadata: map[string]string{"a b": "c"}}); err == nil {
		t.Error("bad metadata accepted")
	}
	if _, err := c.Upload("k", "gone").Complete(ctx, []Part{p}); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown upload: %v", err)
	}
	if err := zero.Abort(ctx); err == nil {
		t.Error("zero Upload aborted")
	}

	f.fail = func(r *http.Request) (int, string, bool) {
		return 200, "<InitiateMultipartUploadResult></InitiateMultipartUploadResult>", true
	}
	if _, err := c.CreateUpload(ctx, "k", PutOptions{}); err == nil {
		t.Error("missing upload ID accepted")
	}
	f.fail = func(r *http.Request) (int, string, bool) { return 403, "", true }
	if _, err := c.CreateUpload(ctx, "k", PutOptions{}); !errors.Is(err, ErrAccessDenied) {
		t.Errorf("CreateUpload: %v", err)
	}
}
