package silo

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Signature Version 4, as Amazon S3 specifies it: the canonical request
// hashes into the string to sign, which is signed with a key derived from
// the secret, the date, the region and the service.
const (
	algorithm       = "AWS4-HMAC-SHA256"
	service         = "s3"
	amzDateFormat   = "20060102T150405Z"
	dayFormat       = "20060102"
	unsignedPayload = "UNSIGNED-PAYLOAD"
	// emptyHash is the hex SHA-256 of an empty payload.
	emptyHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

// signer holds credentials and caches the signing key of the current day.
type signer struct {
	accessKey string
	secret    string
	token     string
	region    string
	day       atomic.Pointer[dayKey]
}

type dayKey struct {
	day string
	key []byte
}

// key returns the signing key for day, a yyyymmdd date, deriving it once a
// day: HMAC(HMAC(HMAC(HMAC("AWS4"+secret, day), region), "s3"), "aws4_request").
func (s *signer) key(day string) []byte {
	if k := s.day.Load(); k != nil && k.day == day {
		return k.key
	}
	k := hmacSHA256([]byte("AWS4"+s.secret), day)
	k = hmacSHA256(k, s.region)
	k = hmacSHA256(k, service)
	k = hmacSHA256(k, "aws4_request")
	s.day.Store(&dayKey{day: day, key: k})
	return k
}

// scope returns the credential scope, day/region/s3/aws4_request.
func (s *signer) scope(day string) string {
	return day + "/" + s.region + "/" + service + "/aws4_request"
}

// signed is the outcome of signing one request, with the intermediate
// strings that the AWS examples publish.
type signed struct {
	canonicalRequest string
	stringToSign     string
	signedHeaders    string
	signature        string
}

// sign signs a request. path is the URI-encoded path, query the canonical
// query string, and header the headers to sign, including host. payload is
// the hex SHA-256 of the body, or UNSIGNED-PAYLOAD.
func (s *signer) sign(method, path, query string, header http.Header, payload string, t time.Time) signed {
	type field struct {
		name   string
		values []string
	}
	fields := make([]field, 0, len(header))
	for name, values := range header {
		fields = append(fields, field{strings.ToLower(name), values})
	}
	slices.SortFunc(fields, func(a, b field) int { return strings.Compare(a.name, b.name) })

	var b strings.Builder
	b.Grow(256)
	b.WriteString(method)
	b.WriteByte('\n')
	b.WriteString(path)
	b.WriteByte('\n')
	b.WriteString(query)
	b.WriteByte('\n')
	var names strings.Builder
	for i, f := range fields {
		if i > 0 {
			names.WriteByte(';')
		}
		names.WriteString(f.name)
		b.WriteString(f.name)
		b.WriteByte(':')
		for i, v := range f.values {
			if i > 0 {
				b.WriteByte(',')
			}
			writeHeaderValue(&b, v)
		}
		b.WriteByte('\n')
	}
	b.WriteByte('\n')
	signedHeaders := names.String()
	b.WriteString(signedHeaders)
	b.WriteByte('\n')
	b.WriteString(payload)
	creq := b.String()

	day := t.Format(dayFormat)
	sum := sha256.Sum256([]byte(creq))
	sts := algorithm + "\n" + t.Format(amzDateFormat) + "\n" + s.scope(day) + "\n" + hex.EncodeToString(sum[:])
	sig := hex.EncodeToString(hmacSHA256(s.key(day), sts))
	return signed{canonicalRequest: creq, stringToSign: sts, signedHeaders: signedHeaders, signature: sig}
}

// authorize signs req in place with an Authorization header. req.Header
// holds exactly the headers to sign; Host comes from req.URL. It adds
// X-Amz-Date, X-Amz-Content-Sha256 and, with a session token,
// X-Amz-Security-Token before signing.
func (s *signer) authorize(req *http.Request, payload string, t time.Time) {
	h := req.Header
	h.Set("X-Amz-Date", t.Format(amzDateFormat))
	h.Set("X-Amz-Content-Sha256", payload)
	if s.token != "" {
		h.Set("X-Amz-Security-Token", s.token)
	}
	h.Set("Host", req.URL.Host)
	sig := s.sign(req.Method, req.URL.EscapedPath(), req.URL.RawQuery, h, payload, t)
	h.Del("Host")
	h.Set("Authorization", algorithm+" Credential="+s.accessKey+"/"+s.scope(t.Format(dayFormat))+
		",SignedHeaders="+sig.signedHeaders+",Signature="+sig.signature)
}

// presign returns the query string of a presigned URL: query plus the
// X-Amz-* authentication parameters, in canonical order, followed by
// X-Amz-Signature. header holds the headers to sign besides host.
func (s *signer) presign(method, host, path string, query url.Values, header http.Header, t time.Time, expires time.Duration) string {
	day := t.Format(dayFormat)
	h := make(http.Header, len(header)+1)
	for name, values := range header {
		h[http.CanonicalHeaderKey(name)] = values
	}
	h.Set("Host", host)
	names := make([]string, 0, len(h))
	for name := range h {
		names = append(names, strings.ToLower(name))
	}
	slices.Sort(names)

	q := make(url.Values, len(query)+6)
	maps.Copy(q, query)
	q.Set("X-Amz-Algorithm", algorithm)
	q.Set("X-Amz-Credential", s.accessKey+"/"+s.scope(day))
	q.Set("X-Amz-Date", t.Format(amzDateFormat))
	q.Set("X-Amz-Expires", strconv.FormatInt(int64(expires/time.Second), 10))
	q.Set("X-Amz-SignedHeaders", strings.Join(names, ";"))
	if s.token != "" {
		q.Set("X-Amz-Security-Token", s.token)
	}
	cq := canonicalQuery(q)
	sig := s.sign(method, path, cq, h, unsignedPayload, t)
	return cq + "&X-Amz-Signature=" + sig.signature
}

// signPolicy signs a Base64-encoded POST policy, which is itself the
// string to sign.
func (s *signer) signPolicy(policy string, t time.Time) string {
	return hex.EncodeToString(hmacSHA256(s.key(t.Format(dayFormat)), policy))
}

// writeHeaderValue writes v trimmed, with each run of spaces collapsed to
// one, as the canonical headers require.
func writeHeaderValue(b *strings.Builder, v string) {
	v = strings.TrimSpace(v)
	space := false
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c == ' ' || c == '\t' {
			space = true
			continue
		}
		if space {
			b.WriteByte(' ')
			space = false
		}
		b.WriteByte(c)
	}
}

// canonicalQuery encodes q with every name and value URI-encoded, sorted
// by name and then value, so the result is both the canonical query string
// and a valid URL query.
func canonicalQuery(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	type pair struct{ k, v string }
	pairs := make([]pair, 0, len(q))
	for k, vs := range q {
		ek := uriEncode(k, true)
		for _, v := range vs {
			pairs = append(pairs, pair{ek, uriEncode(v, true)})
		}
	}
	slices.SortFunc(pairs, func(a, b pair) int {
		if c := strings.Compare(a.k, b.k); c != 0 {
			return c
		}
		return strings.Compare(a.v, b.v)
	})
	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(p.k)
		b.WriteByte('=')
		b.WriteString(p.v)
	}
	return b.String()
}

// uriEncode percent-encodes every byte of s except the unreserved
// characters A-Z, a-z, 0-9, '-', '.', '_' and '~', with uppercase hex, as
// SigV4 requires. A '/' is kept unless encodeSlash is set, so an object
// key keeps its segments.
func uriEncode(s string, encodeSlash bool) string {
	n := 0
	for i := 0; i < len(s); i++ {
		if !unreserved(s[i]) && (encodeSlash || s[i] != '/') {
			n++
		}
	}
	if n == 0 {
		return s
	}
	const hexDigits = "0123456789ABCDEF"
	b := make([]byte, 0, len(s)+2*n)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if unreserved(c) || (!encodeSlash && c == '/') {
			b = append(b, c)
			continue
		}
		b = append(b, '%', hexDigits[c>>4], hexDigits[c&15])
	}
	return string(b)
}

func unreserved(c byte) bool {
	return 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' ||
		c == '-' || c == '.' || c == '_' || c == '~'
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

// hashHex returns the hex SHA-256 of b.
func hashHex(b []byte) string {
	if len(b) == 0 {
		return emptyHash
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
