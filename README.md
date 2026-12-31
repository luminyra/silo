<img align="right" src="https://images.luminyra.dev/luminyra/github/silo/logo-v5.webp" alt="A storage silo with a parcel passing through its hatch." width="96" height="96">

# silo

[![Go Reference](https://pkg.go.dev/badge/github.com/luminyra/silo.svg)](https://pkg.go.dev/github.com/luminyra/silo)
[![CI](https://github.com/luminyra/silo/actions/workflows/ci.yml/badge.svg)](https://github.com/luminyra/silo/actions/workflows/ci.yml)
[![Go Report Card](https://goreportcard.com/badge/github.com/luminyra/silo)](https://goreportcard.com/report/github.com/luminyra/silo)
[![Go 1.27+](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/doc/devel/release)

silo stores objects in S3-compatible storage, such as Amazon S3, Cloudflare R2 and MinIO. It signs requests with AWS Signature Version 4 itself, on the standard library, and presigns URLs so that clients upload and download directly while your messages carry only an object key.

- **Direct uploads.** Presign a PUT whose size, content type, metadata and checksum are fixed by the signature, a download link that saves under the original file name, or a POST form with a size range.
- **Streaming client.** Put, Get with ranges and conditions, Head, Delete, Copy, and List as a Go iterator that fetches pages as you loop.
- **Large files.** Multipart uploads from the server, or from a client with a presigned URL per part, completed from the parts the service lists.
- **Small and checked.** One `Config` that `conf` fills from the environment with the secrets hidden, typed errors that match `errors.Is`, retries through `resil`, and signatures verified against the examples in the S3 documentation.

<p align="center">
  <img src="https://images.luminyra.dev/luminyra/github/silo/cover-v4.webp" alt="Two grain silos share an overhead loading structure." width="640">
</p>

## Contents

- [When to use it](#when-to-use-it) · [Install](#install) · [Getting started](#getting-started)
- [Common tasks](#common-tasks) · [How it works](#how-it-works) · [API at a glance](#api-at-a-glance) · [Development](#development)

## When to use it

Use silo when a service keeps user content, such as chat images, voice messages and file attachments, in one bucket of an S3-compatible store, and wants clients to move the bytes themselves. It covers the object operations a service needs, not bucket administration: create buckets, CORS rules and lifecycle rules with the provider's console or infrastructure tooling. If you need the whole S3 API, use the AWS SDK.

## Install

```sh
go get github.com/luminyra/silo
```

Requires Go 1.27 or later. The module imports the standard library and three Luminyra modules, `errs`, `resil` and `veto`.

## Getting started

A chat service lets the app upload a photo straight to R2, then sends a message that names the key.

```go
package main

import (
	"log"
	"time"

	"github.com/luminyra/silo"
)

func main() {
	storage, err := silo.New(silo.Config{
		Endpoint:        "https://<account>.r2.cloudflarestorage.com",
		Region:          "auto",
		Bucket:          "chat-media",
		AccessKeyID:     "<access key ID>",
		SecretAccessKey: "<secret access key>",
	})
	if err != nil {
		log.Fatal(err)
	}

	// The server picks the key and fixes the size and type.
	upload, err := storage.PresignPut("rooms/42/3f9c.jpg", 284_113, 10*time.Minute, silo.PutOptions{
		ContentType: "image/jpeg",
	})
	if err != nil {
		log.Fatal(err)
	}
	// Return upload as JSON: {"method":"PUT","url":"https://…","headers":{…},"expires":"…"}.
	// The app sends its PUT with those headers and then posts the message.
	log.Println(upload.URL)
}
```

The zero `Config` values mean us-east-1, AWS's endpoint for the region, virtual-hosted addressing, `http.DefaultClient` and three attempts for transient failures.

## Common tasks

### Configure a provider

| Provider | Endpoint | Region | PathStyle |
| --- | --- | --- | --- |
| Amazon S3 | empty | the bucket's region | `false` |
| Cloudflare R2 | `https://<account>.r2.cloudflarestorage.com` | `auto` | either |
| MinIO | `http://localhost:9000` | `us-east-1` unless configured | `true` |
| Alibaba Cloud OSS | `https://s3.oss-<region>.aliyuncs.com` | `<region>`, such as `cn-shanghai` | `false` |

An endpoint that is an IP address or `localhost` always uses path-style addressing, `host/bucket/key`. Otherwise the bucket goes in the host name, `bucket.host/key`. Over HTTPS, a bucket name that contains dots also uses path style, because in the host name it would not match the provider's certificate.

The struct tags let `conf` load the settings:

```go
type Settings struct {
	Storage silo.Config `toml:"storage" env:"STORAGE"`
}
```

That reads `STORAGE_ENDPOINT`, `STORAGE_REGION`, `STORAGE_BUCKET`, `STORAGE_ACCESS_KEY_ID`, `STORAGE_SECRET_ACCESS_KEY`, `STORAGE_SESSION_TOKEN` and `STORAGE_PATH_STYLE`. The secret key and session token are tagged `secret:"true"`, so `conf.Redact` and the flag help hide them. `Config.Validate` reports a malformed endpoint, region or bucket name when the configuration loads, and `New` also reports missing required settings. `Client`, `Retry` and `Now` are set in code.

### Let a client upload directly

<p align="center"><a href="https://images.luminyra.dev/luminyra/github/silo/demo-v4.webp"><img src="https://images.luminyra.dev/luminyra/github/silo/demo-v4.webp" alt="The app server signs a URL. The client sends file bytes directly to object storage with PUT." width="760"></a></p>

```go
put, err := storage.PresignPut(key, size, 10*time.Minute, silo.PutOptions{
	ContentType:    "audio/ogg",
	Metadata:       map[string]string{"sender": userID},
	ChecksumSHA256: checksum, // Base64 SHA-256 the app computed, optional
})
```

The signature covers `Content-Length` when `size` is zero or more, and every header that `PutOptions` sets, so the service refuses an upload of another size or type, and with a checksum, other content. The client must send each header in `Presigned.Header`; browsers set `Content-Length` themselves. Pass a negative size to allow any length. Expiry defaults to 15 minutes when the ttl is zero and may not exceed seven days. With temporary credentials the URL also stops working when the session token expires.

To bound the size to a range instead, presign a browser form:

```go
form, err := storage.PresignPost(10*time.Minute, silo.PostPolicy{
	KeyPrefix: "rooms/42/",
	MaxSize:   20 << 20,
})
// POST multipart/form-data to form.URL with form.Fields, then the file field.
```

R2 does not support POST uploads; use `PresignPut` there.

### Put a gateway in front of the storage

When clients cannot reach the storage, or should not see it, set `PublicURL` to an address of your gateway:

```go
storage, err := silo.New(silo.Config{
	Endpoint:  "https://s3.oss-cn-shanghai-internal.aliyuncs.com",
	PublicURL: "https://files.example.com/media",
	Region:    "cn-shanghai",
	Bucket:    "chat-media",
	// ...
})
```

Presigned URLs then begin with `https://files.example.com/media/`, followed by the key. They are signed for `chat-media.s3.oss-cn-shanghai-internal.aliyuncs.com`, so the gateway sends that `Host`, drops `/media` from the path, and leaves the rest of the path, the query and the signed headers alone. It needs no credentials: the storage checks each signature.

### Share a download link

```go
link, err := storage.PresignGet(key, time.Hour, silo.ResponseHeaders{
	ContentDisposition: silo.Attachment("季度报告.pdf"),
})
```

`Attachment` encodes a non-ASCII name as RFC 8187 requires, so the browser saves `季度报告.pdf`. `ResponseHeaders` can also override the content type and caching of the response. `PresignHead` and `PresignDelete` sign the other methods.

### Store and fetch on the server

```go
etag, err := storage.Put(ctx, key, file, size, silo.PutOptions{ContentType: "image/png"})

obj, err := storage.Get(ctx, key, silo.GetOptions{Offset: 0, Length: 1 << 20})
if errors.Is(err, silo.ErrNotFound) {
	// the message refers to a deleted file
}
defer obj.Body.Close()
```

`Put` streams the body with `UNSIGNED-PAYLOAD` and needs its size up front. Use HTTPS, and set `ChecksumSHA256` when the integrity of the bytes matters. `Head` returns the metadata, `Copy(ctx, dst, src)` copies within the bucket and `Delete` succeeds for a missing object. `GetOptions.IfMatch` keeps a resumed download on one version; `IfNoneMatch` answers `ErrNotModified` for a cached copy.

```go
for info, err := range storage.List(ctx, silo.ListOptions{Prefix: "rooms/42/", Delimiter: "/"}) {
	if err != nil {
		return err
	}
	fmt.Println(info.Key, info.Size, info.Dir)
}
```

`List` yields keys in order and fetches pages of up to 1000 as the loop asks for them. With a delimiter, the keys under each common prefix come back as one `Info` with `Dir` set. To resume a listing in a later request, pass the last key as `StartAfter`.

### Upload large files in parts

```go
upload, err := storage.CreateUpload(ctx, key, silo.PutOptions{ContentType: "video/mp4"})
// Return upload.Key and upload.ID, and one presigned URL per part:
part, err := upload.PresignPart(1, silo.MinPartSize, time.Hour)

// Later, when the client reports that it is done:
u := storage.Upload(key, id)
parts, err := u.Parts(ctx) // what the service received, not what the client claims
etag, err := u.Complete(ctx, parts)
```

Every part but the last must be at least 5 MiB, and an upload has at most 10,000 parts. On the server, `PutPart` uploads a part from a reader. `Abort` discards an upload. Until an upload is completed or aborted the service keeps, and bills, its parts, so add a bucket lifecycle rule that aborts incomplete multipart uploads after a day or so. To read the `ETag` of a presigned part upload, a browser needs the bucket's CORS rules to expose that header; `Parts` avoids the need.

### Handle errors

A failed request returns an `*Error` with the HTTP status, the S3 error code, the message and the request ID. It matches these variables with `errors.Is`:

| Variable | Matches |
| --- | --- |
| `ErrNotFound` | `NoSuchKey`, `NoSuchVersion`, `NoSuchUpload`, and a 404 to `Head` |
| `ErrNoSuchBucket` | `NoSuchBucket` |
| `ErrAccessDenied` | every 403, such as `AccessDenied`, `SignatureDoesNotMatch` and `RequestTimeTooSkewed` |
| `ErrPreconditionFailed` | 412 and `ConditionalRequestConflict` |
| `ErrNotModified` | 304 |

`ErrInvalidKey` reports an empty key, one longer than 1024 bytes or one that is not UTF-8, before any request is sent. `*Error` has no `HTTPStatus` method on purpose: a 403 from storage means the service is misconfigured, so `trans` answers 500 unless you map the error yourself, for example `ErrNotFound` to 404.

Transient failures are retried with `resil.Retry`: transport errors, 429, 5xx, and the codes `SlowDown`, `RequestTimeout` and `InternalError`, including those that S3 reports inside a 200 answer to a copy or a completion. A request body is sent again only if it implements `io.Seeker`, such as `*os.File` or `*bytes.Reader`. For seekable bodies with `io.ReaderAt`, each attempt reads an independent section starting at the original offset. Other seekable bodies are rewound only after the previous transport closes its request body. Set `Config.Retry` to change the policy, or to `&resil.Retry{Attempts: 1}` to turn retries off.

## How it works

Each request is signed with Signature Version 4 for the service `s3`. The canonical request holds the method, the path with each byte outside `A-Z a-z 0-9 - . _ ~` percent-encoded once and slashes kept, the query sorted by encoded name and value, the signed headers in lowercase with their values trimmed, and the payload hash. Its SHA-256 goes into the string to sign with the timestamp and the scope `date/region/s3/aws4_request`, which is signed with a key derived from the secret, date, region and service. The key is derived once a day and cached. The client builds the URL from the same encoded path and query, so what is sent is what was signed.

A server-side request signs `host`, `x-amz-date`, `x-amz-content-sha256`, `x-amz-security-token` with temporary credentials, and the headers that silo sets, such as `Range` and `Content-Type`. Small XML bodies carry their SHA-256; object bodies stream as `UNSIGNED-PAYLOAD`. `Accept-Encoding: identity` is sent unsigned, because proxies such as Cloudflare rewrite it, and so that Go's transport does not decompress an object stored with `Content-Encoding: gzip`. A presigned URL carries the credentials in `X-Amz-*` query parameters, signs `host` and the headers listed in `Presigned.Header`, and always uses `UNSIGNED-PAYLOAD`. A POST form signs its Base64 policy document, which lists the bucket, the key or key prefix, the size range and every form field.

The client reads result documents of up to 16 MiB and error documents of up to 64 KiB. `Get` returns the response body for you to stream and close.

## API at a glance

| Task | API |
| --- | --- |
| Configure and connect | `Config`, `Config.Validate`, `New`, `Client.Bucket`, `Client.URL` |
| Presign requests | `Client.PresignPut`, `PresignGet`, `PresignHead`, `PresignDelete`, `Presigned`, `ResponseHeaders`, `Attachment` |
| Presign a browser form | `Client.PresignPost`, `PostPolicy`, `PostForm` |
| Store and fetch | `Client.Put`, `Get`, `Head`, `Delete`, `Copy`, `PutOptions`, `GetOptions`, `Object`, `Info` |
| List objects | `Client.List`, `ListOptions` |
| Upload in parts | `Client.CreateUpload`, `Client.Upload`, `Upload.PutPart`, `PresignPart`, `Parts`, `Complete`, `Abort`, `Part` |
| Handle errors | `Error`, `ErrNotFound`, `ErrNoSuchBucket`, `ErrAccessDenied`, `ErrPreconditionFailed`, `ErrNotModified`, `ErrInvalidKey` |

## Development

`make check` checks formatting and module metadata, builds and vets the module, runs shuffled race tests, enforces 95% library statement coverage, fuzzes the encoding of object keys into URLs and runs the examples. The module and its tests depend only on the Go standard library and Luminyra packages.

The signer is tested against every worked example in the S3 API Reference: the GET Object, PUT Object, GET Bucket Lifecycle and List Objects examples of [header signing](https://docs.aws.amazon.com/AmazonS3/latest/API/sig-v4-header-based-auth.html), the [presigned URL](https://docs.aws.amazon.com/AmazonS3/latest/API/sigv4-query-string-auth.html) example and the [POST policy](https://docs.aws.amazon.com/AmazonS3/latest/API/sigv4-post-example.html) example, comparing the canonical request, the string to sign and the signature. The vectors are in [vectors_test.go](vectors_test.go). The client tests run against an in-memory S3 emulator that verifies each signature from the request as it arrived, with keys full of spaces, reserved characters, non-ASCII text and repeated slashes.

Run `make integration` to run the client, presigned URLs, POST forms and multipart uploads against a disposable SeaweedFS S3 gateway in Docker, which verifies signatures with its own implementation. Set `SILO_ENDPOINT` and the other variables described in [integration_test.go](integration_test.go) to run the same tests against MinIO, R2 or S3. Use `make bench` to measure header signing, presigning and key derivation.

## Versioning

silo follows [semantic versioning](https://semver.org/). Minor releases before v1.0 may change the API. Changes are listed in the [changelog](CHANGELOG.md).

## Contributing

Questions, bug reports and pull requests are welcome. See the [contributing guide](https://github.com/luminyra/.github/blob/main/CONTRIBUTING.md) and [security policy](https://github.com/luminyra/.github/blob/main/SECURITY.md).

silo is released under the [MIT License](LICENSE).
