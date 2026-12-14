package silo

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/luminyra/errs"
)

// Errors that an *Error matches with errors.Is, according to its code and
// status.
var (
	// ErrNotFound matches a missing object (NoSuchKey), version or
	// multipart upload, and a 404 answer to HEAD, which has no code.
	ErrNotFound = errs.Sentinel("silo: not found", errs.Code.Attr("SILO_NOT_FOUND"))
	// ErrNoSuchBucket matches a missing bucket, which usually means a
	// misconfiguration.
	ErrNoSuchBucket = errs.Sentinel("silo: no such bucket", errs.Code.Attr("SILO_NO_SUCH_BUCKET"))
	// ErrAccessDenied matches every 403, such as AccessDenied,
	// SignatureDoesNotMatch, InvalidAccessKeyId and RequestTimeTooSkewed.
	ErrAccessDenied = errs.Sentinel("silo: access denied", errs.Code.Attr("SILO_ACCESS_DENIED"))
	// ErrPreconditionFailed matches a failed If-Match (412) and a
	// conflicting concurrent conditional request (409
	// ConditionalRequestConflict).
	ErrPreconditionFailed = errs.Sentinel("silo: precondition failed", errs.Code.Attr("SILO_PRECONDITION_FAILED"))
	// ErrNotModified matches a 304 answer to GetOptions.IfNoneMatch.
	ErrNotModified = errs.Sentinel("silo: not modified", errs.Code.Attr("SILO_NOT_MODIFIED"))
)

// ErrInvalidKey reports an object key that S3 refuses: empty, longer than
// 1024 bytes or not UTF-8. Methods return it without sending a request.
var ErrInvalidKey = errs.Sentinel("silo: invalid key", errs.Code.Attr("SILO_INVALID_KEY"))

// Error is an error answer from the storage service, with the fields of
// its XML error document. Use errors.Is with the Err variables for the
// common cases and Code for the rest.
//
// Error deliberately has no HTTPStatus method: a 403 from storage is a
// server misconfiguration, not the end user's fault, so a transport such
// as github.com/luminyra/trans answers 500 unless the caller maps it.
type Error struct {
	StatusCode int    // HTTP status, such as 404; 200 for an error inside a successful copy or completion
	Code       string // S3 error code, such as NoSuchKey
	Message    string // service's description
	Key        string // object key of the request; empty for bucket requests
	RequestID  string // x-amz-request-id, for support requests
}

// Error returns the key, S3 error code, HTTP status and message on one line, such as "silo: photos/a.jpg: NoSuchKey (404)".
func (e *Error) Error() string {
	s := "silo: "
	if e.Key != "" {
		s += e.Key + ": "
	}
	s += e.Code + " (" + strconv.Itoa(e.StatusCode) + ")"
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

// Is reports whether e matches one of the Err variables.
func (e *Error) Is(target error) bool {
	switch target {
	case ErrNotFound:
		switch e.Code {
		case "NoSuchKey", "NoSuchVersion", "NoSuchUpload", "NotFound":
			return true
		}
	case ErrNoSuchBucket:
		return e.Code == "NoSuchBucket"
	case ErrAccessDenied:
		return e.StatusCode == http.StatusForbidden || e.Code == "AccessDenied"
	case ErrPreconditionFailed:
		return e.StatusCode == http.StatusPreconditionFailed || e.Code == "PreconditionFailed" ||
			e.Code == "ConditionalRequestConflict"
	case ErrNotModified:
		return e.StatusCode == http.StatusNotModified
	}
	return false
}

// errorBody is the XML error document.
type errorBody struct {
	XMLName   xml.Name `xml:"Error"`
	Code      string   `xml:"Code"`
	Message   string   `xml:"Message"`
	RequestID string   `xml:"RequestId"`
}

// maxErrorBody bounds the error document that is read.
const maxErrorBody = 64 << 10

// responseError builds the error for a response that is not a success.
func responseError(resp *http.Response, key string) *Error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	e := parseError(body, resp.StatusCode, key)
	if e == nil {
		e = &Error{StatusCode: resp.StatusCode, Key: key}
	}
	if e.Code == "" {
		e.Code = statusCode(resp.StatusCode)
	}
	if e.RequestID == "" {
		e.RequestID = resp.Header.Get("X-Amz-Request-Id")
	}
	return e
}

// parseError decodes body if it is an XML error document.
func parseError(body []byte, status int, key string) *Error {
	if xmlRoot(body) != "Error" {
		return nil
	}
	var doc errorBody
	if xml.Unmarshal(body, &doc) != nil {
		return nil
	}
	return &Error{StatusCode: status, Code: doc.Code, Message: doc.Message, Key: key, RequestID: doc.RequestID}
}

// statusCode names a status for an answer without an error document, as
// to HEAD, using the codes S3 uses.
func statusCode(status int) string {
	switch status {
	case http.StatusNotModified:
		return "NotModified"
	case http.StatusNotFound:
		return "NotFound"
	case http.StatusForbidden:
		return "Forbidden"
	case http.StatusPreconditionFailed:
		return "PreconditionFailed"
	}
	return http.StatusText(status)
}

// xmlRoot returns the local name of the first element of an XML document,
// or "" if it has none.
func xmlRoot(body []byte) string {
	d := xml.NewDecoder(bytes.NewReader(body))
	for {
		tok, err := d.Token()
		if err != nil {
			return ""
		}
		if start, ok := tok.(xml.StartElement); ok {
			return start.Name.Local
		}
	}
}

// transient reports whether err is worth another attempt: a transport
// error other than the caller's cancellation, a 5xx, 429, or a SlowDown,
// RequestTimeout or InternalError code.
func transient(err error) bool {
	if e, ok := errors.AsType[*Error](err); ok {
		switch e.Code {
		case "SlowDown", "RequestTimeout", "InternalError", "ServiceUnavailable":
			return true
		}
		return e.StatusCode == http.StatusTooManyRequests || e.StatusCode >= 500
	}
	return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}
