// Package silo stores objects in S3-compatible storage, such as Amazon S3,
// Cloudflare R2 and MinIO, with the standard library: it signs requests
// with AWS Signature Version 4 itself.
//
// Create a [Client] for one bucket with [New]. On the server, [Client.Put],
// [Client.Get], [Client.Head], [Client.Delete], [Client.Copy] and
// [Client.List] stream objects, and [Client.CreateUpload] assembles large
// ones from parts.
//
// # Direct uploads
//
// Clients can upload and download without the bytes passing through the
// service: [Client.PresignPut] signs a URL that accepts one upload, with its
// size, content type and checksum fixed by the signature, and
// [Client.PresignGet] signs a download link, optionally with a
// Content-Disposition from [Attachment]. A message then carries only the
// object key. [Upload.PresignPart] signs the parts of a large upload, and
// [Client.PresignPost] a browser form whose size is bounded to a range.
//
// # Errors
//
// A failed request returns an [*Error] with the service's code. It matches
// [ErrNotFound], [ErrNoSuchBucket], [ErrAccessDenied],
// [ErrPreconditionFailed] and [ErrNotModified] with errors.Is. Transient
// failures are retried with github.com/luminyra/resil.
package silo
