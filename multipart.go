package silo

import (
	"bytes"
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"
)

// Multipart upload limits.
const (
	// MinPartSize is the smallest size of every part but the last.
	MinPartSize = 5 << 20
	// MaxParts is the most parts an upload may have.
	MaxParts = 10000
)

// Upload is a multipart upload in progress: an object assembled from parts
// of at least MinPartSize bytes, except the last, uploaded in any order and
// in parallel. Complete it or Abort it: until then the service keeps, and
// bills, the parts. A bucket lifecycle rule that aborts incomplete
// multipart uploads after a day or so cleans up abandoned ones.
//
// An Upload is a small value. Return Key and ID to a client that uploads
// the parts with presigned URLs, and rebuild the Upload with
// Client.Upload when it reports back.
type Upload struct {
	Key string
	ID  string
	c   *Client
}

// Part is an uploaded part, which Complete needs.
type Part struct {
	Number int    `json:"number" xml:"PartNumber"`
	ETag   string `json:"etag" xml:"ETag"`
	Size   int64  `json:"size,omitempty" xml:"Size"`
}

type initiateResult struct {
	UploadID string `xml:"UploadId"`
}

// CreateUpload starts a multipart upload to key. opts sets the metadata of
// the object that Complete creates.
func (c *Client) CreateUpload(ctx context.Context, key string, opts PutOptions) (Upload, error) {
	if err := checkKey(key); err != nil {
		return Upload{}, err
	}
	h, err := opts.header()
	if err != nil {
		return Upload{}, err
	}
	// The whole-object checksum does not apply to a multipart upload.
	h.Del("X-Amz-Checksum-Sha256")
	var res initiateResult
	if _, err := c.call(ctx, request{method: http.MethodPost, key: key, query: url.Values{"uploads": {""}}, header: h}, &res); err != nil {
		return Upload{}, err
	}
	if res.UploadID == "" {
		return Upload{}, errors.New("silo: CreateMultipartUpload returned no upload ID")
	}
	return Upload{Key: key, ID: res.UploadID, c: c}, nil
}

// Upload returns the multipart upload with the given key and ID, as
// CreateUpload returned them, so another request can continue it.
func (c *Client) Upload(key, id string) Upload {
	return Upload{Key: key, ID: id, c: c}
}

func (u Upload) check(number int) error {
	if u.c == nil || u.ID == "" {
		return errors.New("silo: Upload has no client or ID; use Client.CreateUpload or Client.Upload")
	}
	if err := checkKey(u.Key); err != nil {
		return err
	}
	if number < 1 || number > MaxParts {
		return fmt.Errorf("silo: part number %d is outside 1 to %d", number, MaxParts)
	}
	return nil
}

func (u Upload) partQuery(number int) url.Values {
	return url.Values{"partNumber": {strconv.Itoa(number)}, "uploadId": {u.ID}}
}

// PutPart uploads size bytes from body as part number, from 1 to MaxParts.
// Uploading a number again replaces that part. Like Client.Put, it retries
// a body that implements io.Seeker, and takes a nil body as empty, of size 0.
func (u Upload) PutPart(ctx context.Context, number int, body io.Reader, size int64) (Part, error) {
	if err := u.check(number); err != nil {
		return Part{}, err
	}
	if size < 0 {
		return Part{}, errors.New("silo: PutPart needs the size of the part")
	}
	body, err := emptyBody(body, size, "PutPart")
	if err != nil {
		return Part{}, err
	}
	header, err := u.c.call(ctx, request{method: http.MethodPut, key: u.Key, query: u.partQuery(number), body: body, size: size}, nil)
	if err != nil {
		return Part{}, err
	}
	return Part{Number: number, ETag: unquote(header.Get("ETag")), Size: size}, nil
}

// PresignPart returns a URL that uploads part number, like PresignPut. The
// uploader must report the ETag response header for Complete, which a
// browser can read only if the bucket's CORS rules expose it; otherwise
// use Parts.
func (u Upload) PresignPart(number int, size int64, ttl time.Duration) (Presigned, error) {
	if err := u.check(number); err != nil {
		return Presigned{}, err
	}
	var h http.Header
	if size >= 0 {
		h = http.Header{"Content-Length": {strconv.FormatInt(size, 10)}}
	}
	return u.c.presign(http.MethodPut, u.Key, ttl, u.partQuery(number), h)
}

type listPartsResult struct {
	IsTruncated          bool   `xml:"IsTruncated"`
	NextPartNumberMarker int    `xml:"NextPartNumberMarker"`
	Parts                []Part `xml:"Part"`
}

// Parts lists the parts uploaded so far in part number order, so a server
// can complete an upload whose parts a client sent without trusting the
// ETags the client reports.
func (u Upload) Parts(ctx context.Context) ([]Part, error) {
	if err := u.check(1); err != nil {
		return nil, err
	}
	var parts []Part
	q := url.Values{"uploadId": {u.ID}}
	for {
		var page listPartsResult
		if _, err := u.c.call(ctx, request{method: http.MethodGet, key: u.Key, query: q}, &page); err != nil {
			return nil, err
		}
		for _, p := range page.Parts {
			p.ETag = unquote(p.ETag)
			parts = append(parts, p)
		}
		if !page.IsTruncated || page.NextPartNumberMarker == 0 {
			return parts, nil
		}
		q.Set("part-number-marker", strconv.Itoa(page.NextPartNumberMarker))
	}
}

type completeRequest struct {
	XMLName xml.Name       `xml:"CompleteMultipartUpload"`
	Parts   []completePart `xml:"Part"`
}

type completePart struct {
	Number int    `xml:"PartNumber"`
	ETag   string `xml:"ETag"`
}

type completeResult struct {
	ETag string `xml:"ETag"`
}

// Complete assembles the parts, in part number order, into the object and
// returns its ETag. A part may be left out but not repeated. If a retried
// Complete fails with ErrNotFound, an earlier attempt may have completed
// the upload; Head the key to find out.
func (u Upload) Complete(ctx context.Context, parts []Part) (string, error) {
	if err := u.check(1); err != nil {
		return "", err
	}
	if len(parts) == 0 {
		return "", errors.New("silo: Complete needs at least one part")
	}
	sorted := slices.SortedFunc(slices.Values(parts), func(a, b Part) int { return cmp.Compare(a.Number, b.Number) })
	req := completeRequest{Parts: make([]completePart, len(sorted))}
	for i, p := range sorted {
		if i > 0 && p.Number == sorted[i-1].Number {
			return "", fmt.Errorf("silo: part %d is listed twice", p.Number)
		}
		req.Parts[i] = completePart{Number: p.Number, ETag: quote(unquote(p.ETag))}
	}
	body, err := xml.Marshal(req)
	if err != nil {
		return "", err
	}
	var res completeResult
	_, err = u.c.call(ctx, request{
		method: http.MethodPost, key: u.Key, query: url.Values{"uploadId": {u.ID}},
		header: http.Header{"Content-Type": {"application/xml"}},
		body:   bytes.NewReader(body), size: int64(len(body)), hash: hashHex(body),
	}, &res)
	if err != nil {
		return "", err
	}
	return unquote(res.ETag), nil
}

// Abort discards the upload and its parts. Aborting an upload that no
// longer exists fails with an error matching ErrNotFound.
func (u Upload) Abort(ctx context.Context) error {
	if err := u.check(1); err != nil {
		return err
	}
	_, err := u.c.call(ctx, request{method: http.MethodDelete, key: u.Key, query: url.Values{"uploadId": {u.ID}}}, nil)
	return err
}
