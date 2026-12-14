package silo

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"
)

// Expiry limits of presigned URLs and POST forms.
const (
	// DefaultExpiry applies when a presign method is given a zero ttl.
	DefaultExpiry = 15 * time.Minute
	// MaxExpiry is the longest validity S3 accepts for a presigned URL.
	MaxExpiry = 7 * 24 * time.Hour
)

// Presigned is a request that anyone holding it can send until it expires,
// without credentials. Send Method to URL with every header in Header,
// since those are signed. Its JSON form suits an API response to a mobile
// or browser client.
type Presigned struct {
	Method string `json:"method"`
	URL    string `json:"url"`
	// Header lists the headers that are signed and must be sent with these
	// exact values. A browser sets Content-Length itself.
	Header  map[string]string `json:"headers,omitempty"`
	Expires time.Time         `json:"expires"`
}

// ResponseHeaders override the headers of a presigned GET's response, for
// example to make a browser save the object under its original name.
type ResponseHeaders struct {
	ContentType        string
	ContentDisposition string // see Attachment
	CacheControl       string
	ContentLanguage    string
	ContentEncoding    string
	Expires            string
}

func (r ResponseHeaders) query() url.Values {
	q := url.Values{}
	set := func(k, v string) {
		if v != "" {
			q.Set(k, v)
		}
	}
	set("response-content-type", r.ContentType)
	set("response-content-disposition", r.ContentDisposition)
	set("response-cache-control", r.CacheControl)
	set("response-content-language", r.ContentLanguage)
	set("response-content-encoding", r.ContentEncoding)
	set("response-expires", r.Expires)
	return q
}

// Attachment returns a Content-Disposition value that makes a browser
// download the response as a file named name, encoding a name that is not
// ASCII as RFC 6266 and RFC 8187 describe:
//
//	silo.Attachment("报告.pdf") // attachment; filename*=utf-8''%E6%8A%A5%E5%91%8A.pdf
func Attachment(name string) string {
	if name == "" {
		return "attachment"
	}
	return mime.FormatMediaType("attachment", map[string]string{"filename": name})
}

// PresignGet returns a URL that downloads the object at key until ttl
// elapses. Zero ttl means DefaultExpiry.
func (c *Client) PresignGet(key string, ttl time.Duration, resp ResponseHeaders) (Presigned, error) {
	return c.presign(http.MethodGet, key, ttl, resp.query(), nil)
}

// PresignHead returns a URL that reads the metadata of the object at key.
func (c *Client) PresignHead(key string, ttl time.Duration) (Presigned, error) {
	return c.presign(http.MethodHead, key, ttl, nil, nil)
}

// PresignDelete returns a URL that deletes the object at key.
func (c *Client) PresignDelete(key string, ttl time.Duration) (Presigned, error) {
	return c.presign(http.MethodDelete, key, ttl, nil, nil)
}

// PresignPut returns a URL that uploads an object to key. When size is
// zero or more it is signed as Content-Length, so the service refuses a
// body of any other length; a negative size allows any length up to 5 GiB.
// The headers that opts sets are signed too, so the uploader cannot change
// the content type or metadata. With opts.ChecksumSHA256 the service also
// refuses other content.
func (c *Client) PresignPut(key string, size int64, ttl time.Duration, opts PutOptions) (Presigned, error) {
	h, err := opts.header()
	if err != nil {
		return Presigned{}, err
	}
	if size >= 0 {
		h.Set("Content-Length", strconv.FormatInt(size, 10))
	}
	return c.presign(http.MethodPut, key, ttl, nil, h)
}

func (c *Client) presign(method, key string, ttl time.Duration, query url.Values, header http.Header) (Presigned, error) {
	if err := checkKey(key); err != nil {
		return Presigned{}, err
	}
	ttl, err := expiry(ttl)
	if err != nil {
		return Presigned{}, err
	}
	now := c.now().UTC().Truncate(time.Second)
	path := c.prefix + uriEncode(key, false)
	q := c.signer.presign(method, c.host, path, query, header, now, ttl)
	p := Presigned{Method: method, URL: c.scheme + "://" + c.host + path + "?" + q, Expires: now.Add(ttl)}
	if len(header) > 0 {
		p.Header = make(map[string]string, len(header))
		for name, values := range header {
			p.Header[name] = values[0]
		}
	}
	return p, nil
}

func expiry(ttl time.Duration) (time.Duration, error) {
	switch {
	case ttl == 0:
		return DefaultExpiry, nil
	case ttl < time.Second || ttl > MaxExpiry:
		return 0, fmt.Errorf("silo: expiry %v must be between 1s and %v", ttl, MaxExpiry)
	}
	return ttl.Truncate(time.Second), nil
}

// PostPolicy restricts what a browser may upload with a presigned POST
// form. Set Key or KeyPrefix. Cloudflare R2 does not support POST uploads;
// use PresignPut there.
type PostPolicy struct {
	// Key is the exact key of the upload.
	Key string
	// KeyPrefix lets the form choose any key that begins with it. The
	// form's key field defaults to KeyPrefix + "${filename}", which the
	// service replaces with the uploaded file's name.
	KeyPrefix string
	// ContentType, when set, is the only content type accepted.
	ContentType string
	// MinSize and MaxSize bound the upload's size in bytes. MaxSize zero
	// means 5 GiB.
	MinSize, MaxSize int64
	// Metadata becomes x-amz-meta-* fields that the form must carry.
	Metadata map[string]string
}

// PostForm is a presigned POST upload: a multipart/form-data POST to URL
// with every field in Fields, followed by the file in a field named file.
type PostForm struct {
	URL     string            `json:"url"`
	Fields  map[string]string `json:"fields"`
	Expires time.Time         `json:"expires"`
}

// maxObject is the largest object a single upload may create.
const maxObject = 5 << 30

// PresignPost returns a POST form that uploads one object under policy
// until ttl elapses. Unlike PresignPut, it can bound the size to a range.
func (c *Client) PresignPost(ttl time.Duration, policy PostPolicy) (PostForm, error) {
	ttl, err := expiry(ttl)
	if err != nil {
		return PostForm{}, err
	}
	key := policy.Key
	if (key == "") == (policy.KeyPrefix == "") {
		return PostForm{}, errors.New("silo: PostPolicy needs exactly one of Key and KeyPrefix")
	}
	if key == "" {
		key = policy.KeyPrefix + "${filename}"
	}
	if err := checkKey(key); err != nil {
		return PostForm{}, err
	}
	maxSize := policy.MaxSize
	if maxSize == 0 {
		maxSize = maxObject
	}
	if policy.MinSize < 0 || maxSize < policy.MinSize {
		return PostForm{}, errors.New("silo: PostPolicy size range is empty")
	}
	now := c.now().UTC().Truncate(time.Second)
	day := now.Format(dayFormat)
	fields := map[string]string{
		"key":              key,
		"x-amz-algorithm":  algorithm,
		"x-amz-credential": c.signer.accessKey + "/" + c.signer.scope(day),
		"x-amz-date":       now.Format(amzDateFormat),
	}
	if c.signer.token != "" {
		fields["x-amz-security-token"] = c.signer.token
	}
	if policy.ContentType != "" {
		fields["Content-Type"] = policy.ContentType
	}
	for k, v := range policy.Metadata {
		if !printable(k, false) || !printable(v, true) {
			return PostForm{}, fmt.Errorf("silo: metadata %q must be printable ASCII", k)
		}
		fields["x-amz-meta-"+k] = v
	}
	conditions := []any{
		map[string]string{"bucket": c.bucket},
		[]any{"content-length-range", policy.MinSize, maxSize},
	}
	if policy.Key != "" {
		conditions = append(conditions, []string{"eq", "$key", policy.Key})
	} else {
		conditions = append(conditions, []string{"starts-with", "$key", policy.KeyPrefix})
	}
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		if name != "key" {
			conditions = append(conditions, map[string]string{name: fields[name]})
		}
	}
	doc, err := json.Marshal(map[string]any{
		"expiration": now.Add(ttl).Format("2006-01-02T15:04:05.000Z"),
		"conditions": conditions,
	})
	if err != nil {
		return PostForm{}, err
	}
	encoded := base64.StdEncoding.EncodeToString(doc)
	fields["policy"] = encoded
	fields["x-amz-signature"] = c.signer.signPolicy(encoded, now)
	return PostForm{URL: c.scheme + "://" + c.host + c.prefix, Fields: fields, Expires: now.Add(ttl)}, nil
}
