package silo

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"
)

// FuzzObjectURL checks that every valid key survives the trip through a
// request URL: net/http sends the path that was signed, and the server
// decodes the key that was meant.
func FuzzObjectURL(f *testing.F) {
	for _, k := range trickyKeys {
		f.Add(k)
	}
	f.Add("%2F/..%2e/./a")
	c, err := New(Config{Endpoint: "http://localhost:9000", Bucket: "media", AccessKeyID: "k", SecretAccessKey: "s"})
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, key string) {
		if checkKey(key) != nil {
			return
		}
		req, err := http.NewRequest(http.MethodGet, c.URL(key), nil)
		if err != nil {
			t.Fatalf("URL(%q): %v", key, err)
		}
		if got, want := req.URL.EscapedPath(), "/media/"+uriEncode(key, false); got != want {
			t.Errorf("sent path %q, signed %q", got, want)
		}
		if got := strings.TrimPrefix(req.URL.Path, "/media/"); got != key {
			t.Errorf("decoded key %q, want %q", got, key)
		}
		if !utf8.ValidString(req.URL.Path) {
			t.Error("invalid UTF-8")
		}
		q := url.Values{"k": {key}}
		if parsed, err := url.ParseQuery(canonicalQuery(q)); err != nil || parsed.Get("k") != key {
			t.Errorf("query round trip: %q, %v", parsed.Get("k"), err)
		}
	})
}
