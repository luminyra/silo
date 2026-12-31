# Changelog

All notable changes to this project are documented in this file. The format
is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this
project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.3.0] - 2026-12-31

Released as `v0.3.0`.

### Added

- `Config.PublicURL` puts another address in presigned URLs and forms, which stay signed for `Endpoint`. A gateway at that address can pass clients on to storage that only the inside of a network reaches.

## [0.2.2] - 2026-12-29

Released as `v0.2.2`.

### Dependencies

- [`silo`](https://github.com/luminyra/silo/compare/v0.2.1...v0.2.2) updates its Go module dependencies, including `resil v0.8.1`, `veto v0.4.1`.

## [0.2.1] - 2026-12-20

Released as `v0.2.1`.

### Fixed

- A bucket name with dots over HTTPS uses path-style addressing, since in the host name it does not match the provider's wildcard certificate and TLS fails.
- `Upload.PutPart` and `Client.Put` refuse a nil body with a positive size before sending anything. `PutPart` used to send it as an empty part; a nil body of size 0 is empty for both.

## [0.2.0] - 2026-12-16

Released as `v0.2.0`.

### Changed

- Configuration structs carry `toml` tags instead of `yaml` tags, so services load them from TOML files with `github.com/luminyra/codec/toml` and `conf`. YAML configuration files no longer fill them. The README examples use TOML.

## [0.1.1] - 2026-12-15

Released as `v0.1.1`.

- Upload retries no longer rewind a body while the previous HTTP request is still reading it.


## [0.1.0] - 2026-12-14

Released as `v0.1.0`.

### Added

- AWS Signature Version 4 for S3 on the standard library, verified against the header, presigned URL and POST policy examples in the S3 API Reference.
- `Config` and `New` for one bucket on Amazon S3, Cloudflare R2, MinIO or another S3-compatible service, with path-style or virtual-hosted addressing, session tokens and tags for github.com/luminyra/conf.
- Presigned PUT, GET, HEAD and DELETE URLs; a PUT can fix the size, content type, metadata and SHA-256 checksum, and a GET can override response headers. `Attachment` builds a Content-Disposition for any file name.
- Presigned POST forms with a key or key prefix, a content type and a size range.
- `Put`, `Get` with ranges and conditions, `Head`, `Delete`, `Copy`, and `List` as an iterator over ListObjectsV2 pages.
- Multipart uploads with `CreateUpload`, `PutPart`, `PresignPart`, `Parts`, `Complete` and `Abort`.
- `*Error` with the S3 error code, matching `ErrNotFound`, `ErrNoSuchBucket`, `ErrAccessDenied`, `ErrPreconditionFailed` and `ErrNotModified`; retries of transient failures with github.com/luminyra/resil.
- Requires Go 1.27 or later.
