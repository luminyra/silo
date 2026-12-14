//go:build integration

package silo

import (
	"bytes"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// TestIntegration runs the client against a real S3-compatible service.
// scripts/integration.sh starts SeaweedFS and sets SILO_ENDPOINT, SILO_ACCESS_KEY_ID
// and SILO_SECRET_ACCESS_KEY. To test MinIO, R2 or S3, set those yourself,
// with SILO_BUCKET naming an existing bucket, SILO_REGION (auto for R2),
// SILO_PATH_STYLE=false for virtual-hosted addressing and SILO_NO_POST=1
// for R2, which has no POST uploads.
func TestIntegration(t *testing.T) {
	endpoint := os.Getenv("SILO_ENDPOINT")
	if endpoint == "" {
		t.Skip("SILO_ENDPOINT is not set")
	}
	bucket := os.Getenv("SILO_BUCKET")
	create := bucket == ""
	if create {
		bucket = "silo-integration"
	}
	c, err := New(Config{
		Endpoint:        endpoint,
		Region:          os.Getenv("SILO_REGION"),
		Bucket:          bucket,
		AccessKeyID:     os.Getenv("SILO_ACCESS_KEY_ID"),
		SecretAccessKey: os.Getenv("SILO_SECRET_ACCESS_KEY"),
		PathStyle:       os.Getenv("SILO_PATH_STYLE") != "false",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if create {
		// S3 creates a bucket on a signed PUT to its path.
		if _, err := c.call(ctx, request{method: http.MethodPut}, nil); err != nil {
			t.Fatal(err)
		}
	}
	prefix := "silo-test/" + time.Now().UTC().Format("20060102T150405.000000000") + "/"
	t.Cleanup(func() {
		for info, err := range c.List(t.Context(), ListOptions{Prefix: prefix}) {
			if err == nil {
				c.Delete(t.Context(), info.Key)
			}
		}
	})

	t.Run("objects", func(t *testing.T) {
		for _, name := range trickyKeys {
			key := prefix + name
			body := []byte("hello " + name)
			if _, err := c.Put(ctx, key, bytes.NewReader(body), int64(len(body)), PutOptions{
				ContentType: "text/plain", ContentDisposition: Attachment("猫.txt"),
				Metadata: map[string]string{"origin": "chat"}, ChecksumSHA256: base64Sum(body),
			}); err != nil {
				t.Fatalf("Put %q: %v", key, err)
			}
			info, err := c.Head(ctx, key)
			if err != nil || info.Size != int64(len(body)) || info.ContentType != "text/plain" || info.Metadata["origin"] != "chat" {
				t.Errorf("Head %q = %+v, %v", key, info, err)
			}
			obj, err := c.Get(ctx, key, GetOptions{Offset: 1, Length: 4})
			if err != nil {
				t.Fatalf("Get %q: %v", key, err)
			}
			got, _ := io.ReadAll(obj.Body)
			obj.Body.Close()
			if string(got) != string(body[1:5]) {
				t.Errorf("Get %q = %q", key, got)
			}
		}
		if _, err := c.Get(ctx, prefix+"missing", GetOptions{}); !errors.Is(err, ErrNotFound) {
			t.Errorf("missing: %v", err)
		}
		if _, err := c.Copy(ctx, prefix+"copy.txt", prefix+trickyKeys[2]); err != nil {
			t.Errorf("Copy: %v", err)
		}
		n := 0
		for _, err := range c.List(ctx, ListOptions{Prefix: prefix}) {
			if err != nil {
				t.Fatal(err)
			}
			n++
		}
		if n != len(trickyKeys)+1 {
			t.Errorf("listed %d objects", n)
		}
	})

	t.Run("presigned", func(t *testing.T) {
		key := prefix + "presigned/图 1.jpg"
		body := []byte("jpeg bytes")
		put, err := c.PresignPut(key, int64(len(body)), time.Minute, PutOptions{ContentType: "image/jpeg", ChecksumSHA256: base64Sum(body)})
		if err != nil {
			t.Fatal(err)
		}
		if resp := sendPresigned(t, put, body); resp.StatusCode != 200 {
			t.Fatalf("PUT %d: %s", resp.StatusCode, readAll(resp))
		}
		if resp := sendPresigned(t, put, []byte("other size!")); resp.StatusCode != 403 {
			t.Errorf("PUT with another size: %d", resp.StatusCode)
		}
		get, err := c.PresignGet(key, time.Minute, ResponseHeaders{ContentDisposition: Attachment("图 1.jpg")})
		if err != nil {
			t.Fatal(err)
		}
		resp := sendPresigned(t, get, nil)
		if got := readAll(resp); resp.StatusCode != 200 || got != string(body) || resp.Header.Get("Content-Disposition") != Attachment("图 1.jpg") {
			t.Errorf("GET %d %q %q", resp.StatusCode, got, resp.Header.Get("Content-Disposition"))
		}
	})

	t.Run("post", func(t *testing.T) {
		if os.Getenv("SILO_NO_POST") != "" {
			t.Skip("the service does not support POST uploads")
		}
		form, err := c.PresignPost(time.Minute, PostPolicy{KeyPrefix: prefix + "post/", MaxSize: 16, ContentType: "text/plain"})
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		for k, v := range form.Fields {
			w.WriteField(k, v)
		}
		fw, _ := w.CreateFormFile("file", "note.txt")
		fw.Write([]byte("posted"))
		w.Close()
		resp, err := http.Post(form.URL, w.FormDataContentType(), &buf)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 204 {
			t.Fatalf("POST %d: %s", resp.StatusCode, readAll(resp))
		}
		if _, err := c.Head(ctx, prefix+"post/note.txt"); err != nil {
			t.Error(err)
		}
	})

	t.Run("multipart", func(t *testing.T) {
		key := prefix + "multipart.bin"
		u, err := c.CreateUpload(ctx, key, PutOptions{ContentType: "application/octet-stream"})
		if err != nil {
			t.Fatal(err)
		}
		first := bytes.Repeat([]byte("a"), MinPartSize)
		if _, err := u.PutPart(ctx, 1, bytes.NewReader(first), int64(len(first))); err != nil {
			t.Fatal(err)
		}
		last, err := u.PresignPart(2, 3, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if resp := sendPresigned(t, last, []byte("end")); resp.StatusCode != 200 {
			t.Fatalf("part 2: %d %s", resp.StatusCode, readAll(resp))
		}
		parts, err := u.Parts(ctx)
		if err != nil || len(parts) != 2 {
			t.Fatalf("Parts = %+v, %v", parts, err)
		}
		if _, err := u.Complete(ctx, parts); err != nil {
			t.Fatal(err)
		}
		info, err := c.Head(ctx, key)
		if err != nil || info.Size != MinPartSize+3 || !strings.HasSuffix(info.ETag, "-2") {
			t.Errorf("Head = %+v, %v", info, err)
		}

		aborted, err := c.CreateUpload(ctx, prefix+"aborted.bin", PutOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err := aborted.Abort(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := aborted.Parts(ctx); !errors.Is(err, ErrNotFound) {
			t.Errorf("Parts after Abort: %v", err)
		}
	})
}
