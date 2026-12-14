package silo

import (
	"maps"
	"net/http"
	"net/url"
	"testing"
	"time"
)

// The vectors below are copied from the Amazon S3 API Reference:
//
//   - "Examples: Signature Calculations" in "Signature Calculations for the
//     Authorization Header: Transferring Payload in a Single Chunk",
//     https://docs.aws.amazon.com/AmazonS3/latest/API/sig-v4-header-based-auth.html
//   - "An Example" in "Authenticating Requests: Using Query Parameters",
//     https://docs.aws.amazon.com/AmazonS3/latest/API/sigv4-query-string-auth.html
//   - "Example: Browser-Based Upload using HTTP POST (Using AWS Signature
//     Version 4)", https://docs.aws.amazon.com/AmazonS3/latest/API/sigv4-post-example.html
//
// They use the documentation's example credentials.
const (
	exampleAccessKey = "AKIAIOSFODNN7EXAMPLE"
	exampleSecret    = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	exampleHost      = "examplebucket.s3.amazonaws.com"
)

var exampleTime = time.Date(2013, time.May, 24, 0, 0, 0, 0, time.UTC)

func exampleSigner() *signer {
	return &signer{accessKey: exampleAccessKey, secret: exampleSecret, region: "us-east-1"}
}

func TestAWSHeaderExamples(t *testing.T) {
	tests := []struct {
		name          string
		method, key   string
		query         url.Values
		header        http.Header
		payload       string
		canonical     string
		stringToSign  string
		authorization string
	}{
		{
			name:   "GET Object",
			method: "GET", key: "test.txt",
			header:  http.Header{"Range": {"bytes=0-9"}},
			payload: emptyHash,
			canonical: "GET\n/test.txt\n\n" +
				"host:examplebucket.s3.amazonaws.com\n" +
				"range:bytes=0-9\n" +
				"x-amz-content-sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855\n" +
				"x-amz-date:20130524T000000Z\n\n" +
				"host;range;x-amz-content-sha256;x-amz-date\n" +
				"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			stringToSign: "AWS4-HMAC-SHA256\n20130524T000000Z\n20130524/us-east-1/s3/aws4_request\n" +
				"7344ae5b7ee6c3e7e6b0fe0640412a37625d1fbfff95c48bbb2dc43964946972",
			authorization: "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request," +
				"SignedHeaders=host;range;x-amz-content-sha256;x-amz-date," +
				"Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41",
		},
		{
			name:   "PUT Object",
			method: "PUT", key: "test$file.text",
			header: http.Header{
				"Date":                {"Fri, 24 May 2013 00:00:00 GMT"},
				"X-Amz-Storage-Class": {"REDUCED_REDUNDANCY"},
			},
			payload: "44ce7dd67c959e0d3524ffac1771dfbba87d2b6b4b4e99e42034a8b803f8b072",
			canonical: "PUT\n/test%24file.text\n\n" +
				"date:Fri, 24 May 2013 00:00:00 GMT\n" +
				"host:examplebucket.s3.amazonaws.com\n" +
				"x-amz-content-sha256:44ce7dd67c959e0d3524ffac1771dfbba87d2b6b4b4e99e42034a8b803f8b072\n" +
				"x-amz-date:20130524T000000Z\n" +
				"x-amz-storage-class:REDUCED_REDUNDANCY\n\n" +
				"date;host;x-amz-content-sha256;x-amz-date;x-amz-storage-class\n" +
				"44ce7dd67c959e0d3524ffac1771dfbba87d2b6b4b4e99e42034a8b803f8b072",
			stringToSign: "AWS4-HMAC-SHA256\n20130524T000000Z\n20130524/us-east-1/s3/aws4_request\n" +
				"9e0e90d9c76de8fa5b200d8c849cd5b8dc7a3be3951ddb7f6a76b4158342019d",
			authorization: "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request," +
				"SignedHeaders=date;host;x-amz-content-sha256;x-amz-date;x-amz-storage-class," +
				"Signature=98ad721746da40c64f1a55b78f14c238d841ea1380cd77a1b5971af0ece108bd",
		},
		{
			name:   "GET Bucket Lifecycle",
			method: "GET",
			query:  url.Values{"lifecycle": {""}}, payload: emptyHash,
			canonical: "GET\n/\nlifecycle=\n" +
				"host:examplebucket.s3.amazonaws.com\n" +
				"x-amz-content-sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855\n" +
				"x-amz-date:20130524T000000Z\n\n" +
				"host;x-amz-content-sha256;x-amz-date\n" +
				"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			stringToSign: "AWS4-HMAC-SHA256\n20130524T000000Z\n20130524/us-east-1/s3/aws4_request\n" +
				"9766c798316ff2757b517bc739a67f6213b4ab36dd5da2f94eaebf79c77395ca",
			authorization: "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request," +
				"SignedHeaders=host;x-amz-content-sha256;x-amz-date," +
				"Signature=fea454ca298b7da1c68078a5d1bdbfbbe0d65c699e0f91ac7a200a0136783543",
		},
		{
			name:   "Get Bucket (List Objects)",
			method: "GET",
			query:  url.Values{"prefix": {"J"}, "max-keys": {"2"}}, payload: emptyHash,
			canonical: "GET\n/\nmax-keys=2&prefix=J\n" +
				"host:examplebucket.s3.amazonaws.com\n" +
				"x-amz-content-sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855\n" +
				"x-amz-date:20130524T000000Z\n\n" +
				"host;x-amz-content-sha256;x-amz-date\n" +
				"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			stringToSign: "AWS4-HMAC-SHA256\n20130524T000000Z\n20130524/us-east-1/s3/aws4_request\n" +
				"df57d21db20da04d7fa30298dd4488ba3a2b47ca3a489c74750e0f1e7df1b9b7",
			authorization: "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request," +
				"SignedHeaders=host;x-amz-content-sha256;x-amz-date," +
				"Signature=34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := exampleSigner()
			path := "/" + uriEncode(tt.key, false)
			query := canonicalQuery(tt.query)

			h := tt.header.Clone()
			if h == nil {
				h = http.Header{}
			}
			h.Set("Host", exampleHost)
			h.Set("X-Amz-Date", "20130524T000000Z")
			h.Set("X-Amz-Content-Sha256", tt.payload)
			got := s.sign(tt.method, path, query, h, tt.payload, exampleTime)
			if got.canonicalRequest != tt.canonical {
				t.Errorf("canonical request:\n%s\nwant:\n%s", got.canonicalRequest, tt.canonical)
			}
			if got.stringToSign != tt.stringToSign {
				t.Errorf("string to sign:\n%s\nwant:\n%s", got.stringToSign, tt.stringToSign)
			}

			// The same request, signed in place as the client signs it.
			u := &url.URL{Scheme: "https", Host: exampleHost, Path: "/" + tt.key, RawPath: path, RawQuery: query}
			req, err := http.NewRequest(tt.method, u.String(), nil)
			if err != nil {
				t.Fatal(err)
			}
			maps.Copy(req.Header, tt.header)
			s.authorize(req, tt.payload, exampleTime)
			if auth := req.Header.Get("Authorization"); auth != tt.authorization {
				t.Errorf("Authorization:\n%s\nwant:\n%s", auth, tt.authorization)
			}
		})
	}
}

func TestAWSPresignExample(t *testing.T) {
	const want = "https://examplebucket.s3.amazonaws.com/test.txt?X-Amz-Algorithm=AWS4-HMAC-SHA256" +
		"&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20130524%2Fus-east-1%2Fs3%2Faws4_request" +
		"&X-Amz-Date=20130524T000000Z&X-Amz-Expires=86400&X-Amz-SignedHeaders=host" +
		"&X-Amz-Signature=aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404"
	const canonical = "GET\n/test.txt\n" +
		"X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20130524%2Fus-east-1%2Fs3%2Faws4_request" +
		"&X-Amz-Date=20130524T000000Z&X-Amz-Expires=86400&X-Amz-SignedHeaders=host\n" +
		"host:examplebucket.s3.amazonaws.com\n\nhost\nUNSIGNED-PAYLOAD"
	const stringToSign = "AWS4-HMAC-SHA256\n20130524T000000Z\n20130524/us-east-1/s3/aws4_request\n" +
		"3bfa292879f6447bbcda7001decf97f4a54dc650c8942174ae0a9121cf58ad04"

	c, err := New(Config{
		Endpoint:        "https://s3.amazonaws.com",
		Bucket:          "examplebucket",
		AccessKeyID:     exampleAccessKey,
		SecretAccessKey: exampleSecret,
		Now:             func() time.Time { return exampleTime },
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := c.PresignGet("test.txt", 24*time.Hour, ResponseHeaders{})
	if err != nil {
		t.Fatal(err)
	}
	if p.URL != want {
		t.Errorf("URL:\n%s\nwant:\n%s", p.URL, want)
	}
	if p.Method != "GET" || !p.Expires.Equal(exampleTime.Add(24*time.Hour)) || p.Header != nil {
		t.Errorf("Presigned = %+v", p)
	}

	q := canonicalQuery(url.Values{
		"X-Amz-Algorithm":     {algorithm},
		"X-Amz-Credential":    {"AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request"},
		"X-Amz-Date":          {"20130524T000000Z"},
		"X-Amz-Expires":       {"86400"},
		"X-Amz-SignedHeaders": {"host"},
	})
	got := exampleSigner().sign("GET", "/test.txt", q, http.Header{"Host": {exampleHost}}, unsignedPayload, exampleTime)
	if got.canonicalRequest != canonical {
		t.Errorf("canonical request:\n%s\nwant:\n%s", got.canonicalRequest, canonical)
	}
	if got.stringToSign != stringToSign {
		t.Errorf("string to sign:\n%s\nwant:\n%s", got.stringToSign, stringToSign)
	}
}

func TestAWSPostPolicyExample(t *testing.T) {
	// The Base64 encoding of the example policy, which has CRLF line ends.
	const policy = "eyAiZXhwaXJhdGlvbiI6ICIyMDE1LTEyLTMwVDEyOjAwOjAwLjAwMFoiLA0KICAiY29uZGl0aW9ucyI6IFsNCiAgICB7ImJ1Y2tldCI6ICJzaWd2NGV4YW1wbGVidWNrZXQifSwNCiAgICBbInN0YXJ0cy13aXRoIiwgIiRrZXkiLCAidXNlci91c2VyMS8iXSwNCiAgICB7ImFjbCI6ICJwdWJsaWMtcmVhZCJ9LA0KICAgIHsic3VjY2Vzc19hY3Rpb25fcmVkaXJlY3QiOiAiaHR0cDovL3NpZ3Y0ZXhhbXBsZWJ1Y2tldC5zMy5hbWF6b25hd3MuY29tL3N1Y2Nlc3NmdWxfdXBsb2FkLmh0bWwifSwNCiAgICBbInN0YXJ0cy13aXRoIiwgIiRDb250ZW50LVR5cGUiLCAiaW1hZ2UvIl0sDQogICAgeyJ4LWFtei1tZXRhLXV1aWQiOiAiMTQzNjUxMjM2NTEyNzQifSwNCiAgICB7IngtYW16LXNlcnZlci1zaWRlLWVuY3J5cHRpb24iOiAiQUVTMjU2In0sDQogICAgWyJzdGFydHMtd2l0aCIsICIkeC1hbXotbWV0YS10YWciLCAiIl0sDQoNCiAgICB7IngtYW16LWNyZWRlbnRpYWwiOiAiQUtJQUlPU0ZPRE5ON0VYQU1QTEUvMjAxNTEyMjkvdXMtZWFzdC0xL3MzL2F3czRfcmVxdWVzdCJ9LA0KICAgIHsieC1hbXotYWxnb3JpdGhtIjogIkFXUzQtSE1BQy1TSEEyNTYifSwNCiAgICB7IngtYW16LWRhdGUiOiAiMjAxNTEyMjlUMDAwMDAwWiIgfQ0KICBdDQp9"
	const want = "8afdbf4008c03f22c2cd3cdb72e4afbb1f6a588f3255ac628749a66d7f09699e"
	at := time.Date(2015, time.December, 29, 0, 0, 0, 0, time.UTC)
	if got := exampleSigner().signPolicy(policy, at); got != want {
		t.Errorf("signature = %s, want %s", got, want)
	}
}
