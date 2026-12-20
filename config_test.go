package silo

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/luminyra/resil"
	"github.com/luminyra/veto"
)

func TestNewValidates(t *testing.T) {
	_, err := New(Config{Endpoint: "ftp://x", Region: "us east", Bucket: "Bad_Bucket"})
	var v *veto.Error
	if !errors.As(err, &v) {
		t.Fatalf("err = %v", err)
	}
	var fields []string
	for _, violation := range v.Violations {
		fields = append(fields, violation.Field)
	}
	want := "access_key_id secret_access_key endpoint region bucket"
	if got := strings.Join(fields, " "); got != want {
		t.Errorf("fields = %q, want %q", got, want)
	}
	if !strings.HasPrefix(err.Error(), "silo: ") {
		t.Errorf("err = %v", err)
	}
	if (Config{}).Validate() != nil {
		t.Error("zero Config is invalid")
	}
	for _, endpoint := range []string{"http://h/path", "http://h?x=1", "http://u:p@h", "https://", "http://h#f", "::"} {
		if (Config{Endpoint: endpoint}).Validate() == nil {
			t.Errorf("endpoint %q accepted", endpoint)
		}
	}
}

func TestAddressing(t *testing.T) {
	base := Config{Bucket: "media", AccessKeyID: "k", SecretAccessKey: "s"}
	for _, tt := range []struct {
		edit func(*Config)
		want string
	}{
		{func(*Config) {}, "https://media.s3.us-east-1.amazonaws.com/a%20b/c.jpg"},
		{func(c *Config) { c.Region = "eu-west-1" }, "https://media.s3.eu-west-1.amazonaws.com/a%20b/c.jpg"},
		{func(c *Config) { c.Endpoint = "https://acct.r2.cloudflarestorage.com"; c.Region = "auto" }, "https://media.acct.r2.cloudflarestorage.com/a%20b/c.jpg"},
		{func(c *Config) { c.Endpoint = "https://acct.r2.cloudflarestorage.com/"; c.PathStyle = true }, "https://acct.r2.cloudflarestorage.com/media/a%20b/c.jpg"},
		{func(c *Config) { c.Endpoint = "http://localhost:9000" }, "http://localhost:9000/media/a%20b/c.jpg"},
		{func(c *Config) { c.Endpoint = "http://[::1]:9000" }, "http://[::1]:9000/media/a%20b/c.jpg"},
		// A dotted bucket would not match the certificate over HTTPS.
		{func(c *Config) { c.Bucket = "media.example.com" }, "https://s3.us-east-1.amazonaws.com/media.example.com/a%20b/c.jpg"},
		{func(c *Config) { c.Bucket = "media.example.com"; c.Endpoint = "http://storage.test" }, "http://media.example.com.storage.test/a%20b/c.jpg"},
	} {
		cfg := base
		tt.edit(&cfg)
		c, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := c.URL("a b/c.jpg"); got != tt.want {
			t.Errorf("URL = %s, want %s", got, tt.want)
		}
		if c.Bucket() != cfg.Bucket {
			t.Errorf("Bucket = %q", c.Bucket())
		}
	}
}

func TestVirtualHosted(t *testing.T) {
	f := newFake(t)
	c := f.client(t, func(cfg *Config) {
		cfg.Endpoint = "http://storage.test"
		cfg.Client = f.dialer()
	})
	ctx := t.Context()
	if _, err := c.Put(ctx, "dir/a+b.txt", strings.NewReader("v"), 1, PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if host := f.requests[0].Host; host != "media.storage.test" {
		t.Errorf("Host = %q", host)
	}
	for info, err := range c.List(ctx, ListOptions{}) {
		if err != nil || info.Key != "dir/a+b.txt" {
			t.Errorf("List = %+v, %v", info, err)
		}
	}
	p, err := c.PresignGet("dir/a+b.txt", time.Minute, ResponseHeaders{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(p.URL, "http://media.storage.test/dir/a%2Bb.txt?") {
		t.Errorf("URL = %s", p.URL)
	}
	req, _ := http.NewRequestWithContext(ctx, p.Method, p.URL, nil)
	resp, err := f.dialer().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "v" {
		t.Errorf("GET %d %q", resp.StatusCode, body)
	}
}

func TestNewValidatesRetry(t *testing.T) {
	_, err := New(Config{Bucket: "media", AccessKeyID: "k", SecretAccessKey: "s", Retry: &resil.Retry{Multiplier: 0.5}})
	if err == nil || !strings.HasPrefix(err.Error(), "silo: Retry: ") {
		t.Errorf("err = %v", err)
	}
}

func TestDefaults(t *testing.T) {
	c, err := New(Config{Bucket: "media", AccessKeyID: "k", SecretAccessKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if c.http != http.DefaultClient || c.now == nil || c.retry.Retryable == nil || c.signer.region != DefaultRegion {
		t.Errorf("defaults not applied: %+v", c)
	}
}

func TestSigningKeyCache(t *testing.T) {
	s := exampleSigner()
	k1 := s.key("20130524")
	if &s.key("20130524")[0] != &k1[0] {
		t.Error("key derived again on the same day")
	}
	k2 := s.key("20130525")
	if string(k1) == string(k2) {
		t.Error("same key on another day")
	}
}

func TestCanonicalHelpers(t *testing.T) {
	if got := uriEncode("a b/ü~-._*", false); got != "a%20b/%C3%BC~-._%2A" {
		t.Errorf("uriEncode = %q", got)
	}
	if got := uriEncode("a/b", true); got != "a%2Fb" {
		t.Errorf("uriEncode slash = %q", got)
	}
	if got := canonicalQuery(map[string][]string{"b": {"2", "1"}, "a": {"x y"}, "A": {""}}); got != "A=&a=x%20y&b=1&b=2" {
		t.Errorf("canonicalQuery = %q", got)
	}
	s := exampleSigner()
	got := s.sign("GET", "/", "", http.Header{"X-Amz-Meta-A": {"  two   spaces\there  ", "b"}}, emptyHash, exampleTime)
	if !strings.Contains(got.canonicalRequest, "x-amz-meta-a:two spaces here,b\n") {
		t.Errorf("canonical request:\n%s", got.canonicalRequest)
	}
}
