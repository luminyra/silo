package silo

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
	"time"
)

// A gateway without credentials passes presigned requests on to storage that
// clients do not reach, and the signatures hold.
func TestPublicURL(t *testing.T) {
	f := newFake(t)
	target, err := url.Parse(f.client(t).URL("x"))
	if err != nil {
		t.Fatal(err)
	}
	root := strings.TrimSuffix(target.Path, "x")
	gateway := httptest.NewServer(http.StripPrefix("/media", &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.Out.URL.Scheme, r.Out.URL.Host, r.Out.Host = target.Scheme, target.Host, target.Host
		r.Out.URL.RawPath = root + strings.TrimPrefix(r.In.URL.EscapedPath(), "/")
		r.Out.URL.Path = root + strings.TrimPrefix(r.In.URL.Path, "/")
	}}))
	t.Cleanup(gateway.Close)

	for _, public := range []string{gateway.URL + "/media", gateway.URL + "/media/"} {
		c := f.client(t, func(cfg *Config) { cfg.PublicURL = public })
		for _, key := range trickyKeys {
			body := []byte("photo " + key)
			put, err := c.PresignPut(key, int64(len(body)), time.Minute, PutOptions{ContentType: "image/png", ChecksumSHA256: base64Sum(body)})
			if err != nil || !strings.HasPrefix(put.URL, gateway.URL+"/media/"+uriEncode(key, false)+"?") {
				t.Fatal(put.URL, err)
			}
			if resp := sendPresigned(t, put, body); resp.StatusCode != http.StatusOK {
				t.Errorf("PUT %q: %s", key, resp.Status)
			}
			get, err := c.PresignGet(key, time.Minute, ResponseHeaders{})
			if err != nil {
				t.Fatal(err)
			}
			if resp := sendPresigned(t, get, nil); resp.StatusCode != http.StatusOK {
				t.Errorf("GET %q: %s", key, resp.Status)
			}
			if resp := sendPresigned(t, Presigned{Method: http.MethodGet, URL: strings.Replace(get.URL, "Signature=", "Signature=0", 1)}, nil); resp.StatusCode == http.StatusOK {
				t.Errorf("GET %q with a false signature: %s", key, resp.Status)
			}
		}
	}

	c := mustNew(t, Config{Endpoint: "https://s3.example.com", Bucket: "media", AccessKeyID: "a", SecretAccessKey: "s", PublicURL: "https://files.example.com"})
	form, err := c.PresignPost(time.Minute, PostPolicy{Key: "k"})
	if err != nil || form.URL != "https://files.example.com/" {
		t.Error(form.URL, err)
	}
	if u := c.URL("k"); u != "https://media.s3.example.com/k" {
		t.Error("URL is the storage's own:", u)
	}
}

func TestPublicURLValidates(t *testing.T) {
	for _, bad := range []string{"files.example.com", "ftp://files.example.com", "https://", "https://u:p@files.example.com", "https://files.example.com/?a=b", "https://files.example.com/#a"} {
		if err := (Config{Bucket: "media", PublicURL: bad}).Validate(); err == nil || !strings.Contains(err.Error(), "public_url") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func mustNew(t *testing.T, cfg Config) *Client {
	t.Helper()
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
