package silo

import (
	"net/http"
	"testing"
	"time"
)

func benchClient(b *testing.B) *Client {
	c, err := New(Config{
		Endpoint:        "https://acct.r2.cloudflarestorage.com",
		Region:          "auto",
		Bucket:          "chat-media",
		AccessKeyID:     exampleAccessKey,
		SecretAccessKey: exampleSecret,
		Now:             func() time.Time { return testTime },
	})
	if err != nil {
		b.Fatal(err)
	}
	return c
}

// BenchmarkSignHeader signs a GET request in place, as every client call
// does.
func BenchmarkSignHeader(b *testing.B) {
	s := exampleSigner()
	req, _ := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/rooms/42/photo%201.jpg", nil)
	for b.Loop() {
		req.Header = http.Header{"Range": {"bytes=0-9"}}
		s.authorize(req, emptyHash, exampleTime)
	}
}

// BenchmarkPresignGet presigns a download link with a Content-Disposition
// override.
func BenchmarkPresignGet(b *testing.B) {
	c := benchClient(b)
	resp := ResponseHeaders{ContentDisposition: Attachment("季度报告.pdf")}
	for b.Loop() {
		if _, err := c.PresignGet("rooms/42/8a1e.pdf", time.Hour, resp); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkPresignPut presigns an upload with a fixed size, type and
// checksum.
func BenchmarkPresignPut(b *testing.B) {
	c := benchClient(b)
	opts := PutOptions{ContentType: "image/jpeg", ChecksumSHA256: "n4bQgYhMfWWaL+qgxVrQFaO/TxsrC4Is0V1sFbDwCgg="}
	for b.Loop() {
		if _, err := c.PresignPut("rooms/42/3f9c.jpg", 284_113, 10*time.Minute, opts); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkSigningKey derives the signing key without the daily cache.
func BenchmarkSigningKey(b *testing.B) {
	for b.Loop() {
		s := exampleSigner()
		s.key("20130524")
	}
}
