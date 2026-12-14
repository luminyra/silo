package silo_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/luminyra/silo"
)

// A fixed clock keeps the signatures in the examples stable.
func fixedClock() time.Time { return time.Date(2026, time.December, 14, 9, 0, 0, 0, time.UTC) }

// A chat server lets a client upload a photo straight to R2. It signs a PUT
// for a key it chooses, fixing the size and type, and the message then
// carries only the key.
func Example() {
	storage, err := silo.New(silo.Config{
		Endpoint:        "https://0123abcd.r2.cloudflarestorage.com",
		Region:          "auto",
		Bucket:          "chat-media",
		AccessKeyID:     "AKIDEXAMPLE",
		SecretAccessKey: "secret",
		Now:             fixedClock,
	})
	if err != nil {
		log.Fatal(err)
	}
	upload, err := storage.PresignPut("rooms/42/3f9c.jpg", 284_113, 10*time.Minute, silo.PutOptions{
		ContentType: "image/jpeg",
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(upload.Method)
	fmt.Println(upload.URL)
	fmt.Println(upload.Header)
	// Output:
	// PUT
	// https://chat-media.0123abcd.r2.cloudflarestorage.com/rooms/42/3f9c.jpg?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIDEXAMPLE%2F20261214%2Fauto%2Fs3%2Faws4_request&X-Amz-Date=20261214T090000Z&X-Amz-Expires=600&X-Amz-SignedHeaders=content-length%3Bcontent-type%3Bhost&X-Amz-Signature=bfab1bedd27d937affba81b3798829101fc889601ec8be296f168a151d279e73
	// map[Content-Length:284113 Content-Type:image/jpeg]
}

// A download link that saves the file under its original name.
func ExampleClient_PresignGet() {
	storage, err := silo.New(silo.Config{
		Endpoint:        "http://localhost:9000",
		Bucket:          "chat-media",
		AccessKeyID:     "minioadmin",
		SecretAccessKey: "minioadmin",
		Now:             fixedClock,
	})
	if err != nil {
		log.Fatal(err)
	}
	link, err := storage.PresignGet("rooms/42/8a1e.pdf", time.Hour, silo.ResponseHeaders{
		ContentDisposition: silo.Attachment("季度报告.pdf"),
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(link.URL)
	fmt.Println(link.Expires.Format(time.RFC3339))
	// Output:
	// http://localhost:9000/chat-media/rooms/42/8a1e.pdf?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=minioadmin%2F20261214%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20261214T090000Z&X-Amz-Expires=3600&X-Amz-SignedHeaders=host&response-content-disposition=attachment%3B%20filename%2A%3Dutf-8%27%27%25E5%25AD%25A3%25E5%25BA%25A6%25E6%258A%25A5%25E5%2591%258A.pdf&X-Amz-Signature=4fce51c4fe2b844f7934f5cfb3d711e09952ee252f1820418938f72ec1ae13f5
	// 2026-12-14T10:00:00Z
}

func ExampleAttachment() {
	fmt.Println(silo.Attachment("photo.jpg"))
	fmt.Println(silo.Attachment("会议纪要.docx"))
	// Output:
	// attachment; filename=photo.jpg
	// attachment; filename*=utf-8''%E4%BC%9A%E8%AE%AE%E7%BA%AA%E8%A6%81.docx
}

// stubS3 answers every request with status and body, standing in for the
// storage service.
func stubS3(status int, body string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
}

// A missing object matches ErrNotFound; the *Error has the service's code.
func ExampleClient_Get() {
	srv := stubS3(404, `<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`)
	defer srv.Close()
	storage, err := silo.New(silo.Config{Endpoint: srv.URL, Bucket: "chat-media", AccessKeyID: "k", SecretAccessKey: "s"})
	if err != nil {
		log.Fatal(err)
	}
	obj, err := storage.Get(context.Background(), "rooms/42/gone.ogg", silo.GetOptions{})
	if errors.Is(err, silo.ErrNotFound) {
		fmt.Println("not found:", err)
		return
	}
	if err != nil {
		log.Fatal(err)
	}
	defer obj.Body.Close()
	// Output: not found: silo: rooms/42/gone.ogg: NoSuchKey (404): The specified key does not exist.
}

// List groups keys under a delimiter like directories and fetches further
// pages as the loop asks for them.
func ExampleClient_List() {
	srv := stubS3(200, `<ListBucketResult>
		<IsTruncated>false</IsTruncated>
		<Contents><Key>rooms/42/readme.txt</Key><LastModified>2026-12-14T09:00:00.000Z</LastModified><ETag>"9b2c"</ETag><Size>12</Size></Contents>
		<CommonPrefixes><Prefix>rooms/42/files/</Prefix></CommonPrefixes>
		<CommonPrefixes><Prefix>rooms/42/voice/</Prefix></CommonPrefixes>
	</ListBucketResult>`)
	defer srv.Close()
	storage, err := silo.New(silo.Config{Endpoint: srv.URL, Bucket: "chat-media", AccessKeyID: "k", SecretAccessKey: "s"})
	if err != nil {
		log.Fatal(err)
	}
	for info, err := range storage.List(context.Background(), silo.ListOptions{Prefix: "rooms/42/", Delimiter: "/"}) {
		if err != nil {
			log.Fatal(err)
		}
		if info.Dir {
			fmt.Println(info.Key, "(dir)")
		} else {
			fmt.Println(info.Key, info.Size)
		}
	}
	// Output:
	// rooms/42/files/ (dir)
	// rooms/42/readme.txt 12
	// rooms/42/voice/ (dir)
}

// A client uploads a large video in parts with presigned URLs. The server
// creates the upload, signs each part, and completes the upload from the
// parts the service lists, without trusting the client's report.
func ExampleUpload() {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Has("uploads"):
			io.WriteString(w, `<InitiateMultipartUploadResult><UploadId>VXBsb2FkSUQ</UploadId></InitiateMultipartUploadResult>`)
		case r.Method == http.MethodGet:
			io.WriteString(w, `<ListPartsResult><IsTruncated>false</IsTruncated>
				<Part><PartNumber>1</PartNumber><ETag>"a1"</ETag><Size>5242880</Size></Part>
				<Part><PartNumber>2</PartNumber><ETag>"b2"</ETag><Size>1048576</Size></Part>
			</ListPartsResult>`)
		case r.Method == http.MethodPost:
			io.WriteString(w, `<CompleteMultipartUploadResult><ETag>"c3-2"</ETag></CompleteMultipartUploadResult>`)
		}
	}))
	defer srv.Close()
	storage, err := silo.New(silo.Config{Endpoint: srv.URL, Bucket: "chat-media", AccessKeyID: "k", SecretAccessKey: "s"})
	if err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()

	// Request 1: the client asks to upload 6 MiB.
	upload, err := storage.CreateUpload(ctx, "rooms/42/clip.mp4", silo.PutOptions{ContentType: "video/mp4"})
	if err != nil {
		log.Fatal(err)
	}
	for n, size := range []int64{silo.MinPartSize, 1 << 20} {
		part, err := upload.PresignPart(n+1, size, time.Hour)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(part.Method, strings.Contains(part.URL, "uploadId=VXBsb2FkSUQ"))
	}

	// Request 2: the client reports that it is done.
	parts, err := storage.Upload(upload.Key, upload.ID).Parts(ctx)
	if err != nil {
		log.Fatal(err)
	}
	etag, err := storage.Upload(upload.Key, upload.ID).Complete(ctx, parts)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(len(parts), "parts:", etag)
	// Output:
	// PUT true
	// PUT true
	// 2 parts: c3-2
}

// A signed PUT that the service accepts only for this exact body, content
// type and metadata. The checksum is the Base64 SHA-256 of the body.
func ExampleClient_PresignPut() {
	storage, err := silo.New(silo.Config{
		Endpoint:        "https://0123abcd.r2.cloudflarestorage.com",
		Region:          "auto",
		Bucket:          "chat-media",
		AccessKeyID:     "AKIDEXAMPLE",
		SecretAccessKey: "secret",
		Now:             fixedClock,
	})
	if err != nil {
		log.Fatal(err)
	}
	body := []byte("%PDF-1.7 quarterly report")
	sum := sha256.Sum256(body)
	link, err := storage.PresignPut("rooms/42/report.pdf", int64(len(body)), 10*time.Minute, silo.PutOptions{
		ContentType:    "application/pdf",
		Metadata:       map[string]string{"uploader": "alice", "room": "42"},
		ChecksumSHA256: base64.StdEncoding.EncodeToString(sum[:]),
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(link.Method, link.Expires.Format(time.RFC3339))
	fmt.Println(link.Header)
	// Output:
	// PUT 2026-12-14T09:10:00Z
	// map[Content-Length:25 Content-Type:application/pdf X-Amz-Checksum-Sha256:jdV/SGVgQh20UIPueqentvI8rNX5BViWUahki2x5qa4= X-Amz-Meta-Room:42 X-Amz-Meta-Uploader:alice]
}

// A browser form that uploads a file of at most 5 MiB under a room's prefix,
// with the file's own name as the key. The policy in the form carries both
// limits, and the service enforces them.
func ExampleClient_PresignPost() {
	storage, err := silo.New(silo.Config{
		Endpoint:        "http://localhost:9000",
		Bucket:          "chat-media",
		AccessKeyID:     "minioadmin",
		SecretAccessKey: "minioadmin",
		Now:             fixedClock,
	})
	if err != nil {
		log.Fatal(err)
	}
	form, err := storage.PresignPost(15*time.Minute, silo.PostPolicy{
		KeyPrefix: "rooms/42/",
		MaxSize:   5 << 20,
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(form.URL)
	fmt.Println("key:", form.Fields["key"])

	raw, err := base64.StdEncoding.DecodeString(form.Fields["policy"])
	if err != nil {
		log.Fatal(err)
	}
	var policy struct {
		Conditions []json.RawMessage `json:"conditions"`
	}
	if err := json.Unmarshal(raw, &policy); err != nil {
		log.Fatal(err)
	}
	for _, c := range policy.Conditions {
		if bytes.Contains(c, []byte("content-length-range")) || bytes.Contains(c, []byte("starts-with")) {
			fmt.Println(string(c))
		}
	}
	// Output:
	// http://localhost:9000/chat-media/
	// key: rooms/42/${filename}
	// ["content-length-range",0,5242880]
	// ["starts-with","$key","rooms/42/"]
}

// Put stores the body and returns the object's ETag. The content type is
// sent with the request, so the service stores it with the object.
func ExampleClient_Put() {
	seen := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Method + " " + r.Header.Get("Content-Type")
		w.Header().Set("ETag", `"3f9c0e"`)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	storage, err := silo.New(silo.Config{Endpoint: srv.URL, Bucket: "chat-media", AccessKeyID: "k", SecretAccessKey: "s"})
	if err != nil {
		log.Fatal(err)
	}
	logo := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="8" height="8"/>`)
	etag, err := storage.Put(context.Background(), "rooms/42/logo.svg", bytes.NewReader(logo), int64(len(logo)), silo.PutOptions{
		ContentType: "image/svg+xml",
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("etag:", etag)
	fmt.Println("request:", <-seen)
	// Output:
	// etag: 3f9c0e
	// request: PUT image/svg+xml
}
