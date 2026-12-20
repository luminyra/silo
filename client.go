package silo

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/luminyra/resil"
)

// request describes one S3 call.
type request struct {
	method string
	key    string // object key; empty for the bucket
	query  url.Values
	header http.Header
	body   io.Reader // nil for none
	size   int64     // length of body
	hash   string    // hex SHA-256 of body; empty for UNSIGNED-PAYLOAD
}

// replayBody lets a retry wait for a transport that keeps reading after
// RoundTrip returns. The caller retains ownership of the underlying reader.
type replayBody struct {
	io.Reader
	closed chan struct{}
	once   sync.Once
}

func (b *replayBody) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

// maxBody bounds an XML result that is read into memory.
const maxBody = 16 << 20

// do performs r, retrying transient failures, and passes each response
// with a 2xx status to handle, which must close its body unless it keeps
// the response. Any other status becomes an *Error. A failure of handle
// is retried if it is transient.
func (c *Client) do(ctx context.Context, r request, handle func(*http.Response) error) error {
	// A body can be sent again only if it can be rewound.
	replay := r.body == nil
	var start int64
	if s, ok := r.body.(io.Seeker); ok {
		if pos, err := s.Seek(0, io.SeekCurrent); err == nil {
			start, replay = pos, true
		}
	}
	ra, random := r.body.(io.ReaderAt)
	var previous *replayBody
	err := c.retry.Do(ctx, func(ctx context.Context) error {
		attempt := r
		if replay && r.size > 0 && r.body != nil {
			if random {
				attempt.body = io.NewSectionReader(ra, start, r.size)
			} else {
				if previous != nil {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-previous.closed:
					}
					if _, err := r.body.(io.Seeker).Seek(start, io.SeekStart); err != nil {
						return resil.Stop(err)
					}
				}
				previous = &replayBody{Reader: r.body, closed: make(chan struct{})}
				attempt.body = previous
			}
		}
		resp, err := c.roundTrip(ctx, attempt)
		if err == nil {
			err = handle(resp)
		}
		if err != nil && !replay && !resil.IsStop(err) {
			return resil.Stop(err)
		}
		return err
	})
	if resil.IsStop(err) {
		// Every Stop is applied last, on the error that op returns.
		return errors.Unwrap(err)
	}
	return err
}

func (c *Client) roundTrip(ctx context.Context, r request) (*http.Response, error) {
	u := &url.URL{Scheme: c.scheme, Host: c.host, Path: c.prefix + r.key, RawPath: c.prefix + uriEncode(r.key, false)}
	u.RawQuery = canonicalQuery(r.query)
	req, err := http.NewRequestWithContext(ctx, r.method, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header = make(http.Header, len(r.header)+6)
	maps.Copy(req.Header, r.header)
	payload := r.hash
	if r.body != nil {
		// NopCloser keeps the transport from closing the caller's reader,
		// such as an *os.File.
		if b, ok := r.body.(*replayBody); ok {
			req.Body = b
		} else {
			req.Body = io.NopCloser(r.body)
		}
		req.ContentLength = r.size
		if r.size == 0 {
			req.Body = http.NoBody
		}
		if payload == "" {
			payload = unsignedPayload
		}
	} else if payload == "" {
		payload = emptyHash
	}
	c.signer.authorize(req, payload, c.now().UTC())
	// Set after signing: proxies such as Cloudflare's rewrite it. Asking
	// for identity also stops the transport from decompressing objects
	// stored with Content-Encoding: gzip.
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", "luminyra-silo")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		return nil, responseError(resp, r.key)
	}
	return resp, nil
}

// send performs r and returns the response, whose body the caller must
// close.
func (c *Client) send(ctx context.Context, r request) (*http.Response, error) {
	var resp *http.Response
	err := c.do(ctx, r, func(res *http.Response) error {
		resp = res
		return nil
	})
	return resp, err
}

// call performs r and decodes its XML result into out, unless out is nil.
// A 200 answer whose body is an error document, which S3 sends for a
// failed copy or completion, is an *Error and is retried like one.
func (c *Client) call(ctx context.Context, r request, out any) (http.Header, error) {
	var header http.Header
	err := c.do(ctx, r, func(resp *http.Response) error {
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
		if err != nil {
			return err
		}
		if e := parseError(body, resp.StatusCode, r.key); e != nil {
			return e
		}
		if out != nil {
			if err := xml.Unmarshal(body, out); err != nil {
				return resil.Stop(fmt.Errorf("silo: decode %s result: %w", r.method, err))
			}
		}
		header = resp.Header
		return nil
	})
	return header, err
}

// PutOptions sets the metadata of a new object. S3 stores the headers and
// returns them when the object is fetched.
type PutOptions struct {
	ContentType        string
	ContentDisposition string // see Attachment
	ContentEncoding    string
	CacheControl       string
	// Metadata becomes x-amz-meta-* headers. S3 lowercases the names.
	// Names and values must be printable ASCII.
	Metadata map[string]string
	// ChecksumSHA256, the Base64-encoded SHA-256 of the body, makes the
	// service reject a body that does not match.
	ChecksumSHA256 string
}

func (o PutOptions) header() (http.Header, error) {
	h := make(http.Header, 5+len(o.Metadata))
	set := func(name, v string) {
		if v != "" {
			h.Set(name, v)
		}
	}
	set("Content-Type", o.ContentType)
	set("Content-Disposition", o.ContentDisposition)
	set("Content-Encoding", o.ContentEncoding)
	set("Cache-Control", o.CacheControl)
	set("X-Amz-Checksum-Sha256", o.ChecksumSHA256)
	for k, v := range o.Metadata {
		if !printable(k, false) || !printable(v, true) {
			return nil, fmt.Errorf("silo: metadata %q must be printable ASCII", k)
		}
		h.Set("X-Amz-Meta-"+k, v)
	}
	for _, values := range h {
		if !printable(values[0], true) {
			return nil, errors.New("silo: header values must be printable ASCII; see Attachment for file names")
		}
	}
	return h, nil
}

// printable reports whether s is printable ASCII, and a token without
// spaces or separators unless value is set.
func printable(s string, value bool) bool {
	if !value && s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < ' ' || c > '~' || (!value && strings.IndexByte(" \"(),/:;<=>?@[\\]{}", c) >= 0) {
			return false
		}
	}
	return true
}

// emptyBody returns body, or an empty reader for a nil body of size 0. A
// nil body of a positive size has nothing to send and is refused.
func emptyBody(body io.Reader, size int64, op string) (io.Reader, error) {
	if body != nil {
		return body, nil
	}
	if size > 0 {
		return nil, fmt.Errorf("silo: %s has a nil body of %d bytes", op, size)
	}
	return bytes.NewReader(nil), nil
}

// Put stores size bytes from body at key and returns the object's ETag.
// The body streams unsigned (UNSIGNED-PAYLOAD), so use HTTPS and set
// ChecksumSHA256 for end-to-end integrity. A body that implements
// io.Seeker, such as *os.File or *bytes.Reader, is retried after a
// transient failure; others are sent once. A nil body is empty, so size
// must then be 0. For a size that is unknown in advance or above 5 GiB, use
// CreateUpload.
func (c *Client) Put(ctx context.Context, key string, body io.Reader, size int64, opts PutOptions) (string, error) {
	if err := checkKey(key); err != nil {
		return "", err
	}
	if size < 0 {
		return "", errors.New("silo: Put needs the size of the body; use CreateUpload for a stream of unknown length")
	}
	h, err := opts.header()
	if err != nil {
		return "", err
	}
	if body, err = emptyBody(body, size, "Put"); err != nil {
		return "", err
	}
	header, err := c.call(ctx, request{method: http.MethodPut, key: key, header: h, body: body, size: size}, nil)
	if err != nil {
		return "", err
	}
	return unquote(header.Get("ETag")), nil
}

// Info describes an object.
type Info struct {
	Key  string
	Size int64 // whole object size, also for a ranged Get
	// ETag identifies the content, without quotes. For a single-part
	// upload it is usually the hex MD5 of the body.
	ETag         string
	LastModified time.Time
	// The fields below are filled by Head and Get, not by List.
	ContentType        string
	ContentDisposition string
	ContentEncoding    string
	CacheControl       string
	Metadata           map[string]string // x-amz-meta-* headers, names lowercased
	// Dir marks a common prefix that List returned in place of the objects
	// under it, when ListOptions.Delimiter is set. Only Key is set.
	Dir bool
}

func infoFrom(key string, h http.Header) Info {
	info := Info{
		Key:                key,
		ETag:               unquote(h.Get("ETag")),
		ContentType:        h.Get("Content-Type"),
		ContentDisposition: h.Get("Content-Disposition"),
		ContentEncoding:    h.Get("Content-Encoding"),
		CacheControl:       h.Get("Cache-Control"),
	}
	info.Size, _ = strconv.ParseInt(h.Get("Content-Length"), 10, 64)
	if cr := h.Get("Content-Range"); cr != "" {
		if i := strings.LastIndexByte(cr, '/'); i >= 0 {
			if n, err := strconv.ParseInt(cr[i+1:], 10, 64); err == nil {
				info.Size = n
			}
		}
	}
	info.LastModified, _ = http.ParseTime(h.Get("Last-Modified"))
	for name, values := range h {
		if len(name) > len("X-Amz-Meta-") && strings.EqualFold(name[:len("X-Amz-Meta-")], "X-Amz-Meta-") {
			if info.Metadata == nil {
				info.Metadata = make(map[string]string)
			}
			info.Metadata[strings.ToLower(name[len("X-Amz-Meta-"):])] = values[0]
		}
	}
	return info
}

func unquote(etag string) string {
	return strings.TrimPrefix(strings.TrimSuffix(etag, `"`), `"`)
}

// Head returns an object's metadata. A missing object matches ErrNotFound.
func (c *Client) Head(ctx context.Context, key string) (Info, error) {
	if err := checkKey(key); err != nil {
		return Info{}, err
	}
	resp, err := c.send(ctx, request{method: http.MethodHead, key: key})
	if err != nil {
		return Info{}, err
	}
	resp.Body.Close()
	return infoFrom(key, resp.Header), nil
}

// GetOptions selects part of an object or makes Get conditional.
type GetOptions struct {
	// Offset and Length select a byte range. Length zero reads to the end.
	Offset, Length int64
	// IfMatch fails with ErrPreconditionFailed unless the object's ETag is
	// this one, so the pieces of a resumed download come from one version.
	IfMatch string
	// IfNoneMatch fails with ErrNotModified if the object's ETag is this
	// one.
	IfNoneMatch string
}

// Object is an object being read. Close its Body.
type Object struct {
	Info
	Body io.ReadCloser
}

// Get starts reading an object. The caller must close the returned
// object's Body, and keep ctx alive until it has read it. A missing object
// matches ErrNotFound. Get retries until the response headers arrive;
// reading the body is not retried.
func (c *Client) Get(ctx context.Context, key string, opts GetOptions) (*Object, error) {
	if err := checkKey(key); err != nil {
		return nil, err
	}
	if opts.Offset < 0 || opts.Length < 0 {
		return nil, errors.New("silo: negative range")
	}
	h := make(http.Header, 3)
	if opts.Offset > 0 || opts.Length > 0 {
		r := "bytes=" + strconv.FormatInt(opts.Offset, 10) + "-"
		if opts.Length > 0 {
			r += strconv.FormatInt(opts.Offset+opts.Length-1, 10)
		}
		h.Set("Range", r)
	}
	if opts.IfMatch != "" {
		h.Set("If-Match", quote(opts.IfMatch))
	}
	if opts.IfNoneMatch != "" {
		h.Set("If-None-Match", quote(opts.IfNoneMatch))
	}
	resp, err := c.send(ctx, request{method: http.MethodGet, key: key, header: h})
	if err != nil {
		return nil, err
	}
	return &Object{Info: infoFrom(key, resp.Header), Body: resp.Body}, nil
}

func quote(etag string) string {
	if etag == "*" || strings.HasPrefix(etag, `"`) || strings.HasPrefix(etag, `W/"`) {
		return etag
	}
	return `"` + etag + `"`
}

// Delete removes an object. Deleting a missing object succeeds.
func (c *Client) Delete(ctx context.Context, key string) error {
	if err := checkKey(key); err != nil {
		return err
	}
	_, err := c.call(ctx, request{method: http.MethodDelete, key: key}, nil)
	return err
}

type copyResult struct {
	ETag string `xml:"ETag"`
}

// Copy copies the object at src to dst in the same bucket, with its
// metadata, and returns the new ETag. The service copies objects up to
// 5 GiB in one request.
func (c *Client) Copy(ctx context.Context, dst, src string) (string, error) {
	if err := checkKey(dst); err != nil {
		return "", err
	}
	if err := checkKey(src); err != nil {
		return "", err
	}
	h := http.Header{"X-Amz-Copy-Source": {"/" + c.bucket + "/" + uriEncode(src, false)}}
	var res copyResult
	if _, err := c.call(ctx, request{method: http.MethodPut, key: dst, header: h}, &res); err != nil {
		return "", err
	}
	return unquote(res.ETag), nil
}

// ListOptions selects the objects that List returns.
type ListOptions struct {
	// Prefix restricts the listing to keys that begin with it.
	Prefix string
	// Delimiter, usually "/", groups the keys that contain it after the
	// prefix into one Info with Dir set, like a directory.
	Delimiter string
	// StartAfter lists the keys after this one. Pass the last key of a
	// previous listing to resume it.
	StartAfter string
}

type listResult struct {
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
	Contents              []struct {
		Key          string    `xml:"Key"`
		LastModified time.Time `xml:"LastModified"`
		ETag         string    `xml:"ETag"`
		Size         int64     `xml:"Size"`
	} `xml:"Contents"`
	CommonPrefixes []struct {
		Prefix string `xml:"Prefix"`
	} `xml:"CommonPrefixes"`
}

// List returns the objects in the bucket in key order, fetching pages of
// up to 1000 keys as the loop asks for them. On failure it yields the
// error and stops.
func (c *Client) List(ctx context.Context, opts ListOptions) iter.Seq2[Info, error] {
	return func(yield func(Info, error) bool) {
		q := url.Values{"list-type": {"2"}}
		set := func(k, v string) {
			if v != "" {
				q.Set(k, v)
			}
		}
		set("prefix", opts.Prefix)
		set("delimiter", opts.Delimiter)
		set("start-after", opts.StartAfter)
		for {
			var page listResult
			if _, err := c.call(ctx, request{method: http.MethodGet, query: q}, &page); err != nil {
				yield(Info{}, err)
				return
			}
			items := make([]Info, 0, len(page.Contents)+len(page.CommonPrefixes))
			for _, o := range page.Contents {
				items = append(items, Info{Key: o.Key, Size: o.Size, ETag: unquote(o.ETag), LastModified: o.LastModified})
			}
			for _, p := range page.CommonPrefixes {
				items = append(items, Info{Key: p.Prefix, Dir: true})
			}
			slices.SortStableFunc(items, func(a, b Info) int { return strings.Compare(a.Key, b.Key) })
			for _, info := range items {
				if !yield(info, nil) {
					return
				}
			}
			if !page.IsTruncated || page.NextContinuationToken == "" {
				return
			}
			q.Set("continuation-token", page.NextContinuationToken)
		}
	}
}
