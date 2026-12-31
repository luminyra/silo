package silo

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/luminyra/resil"
	"github.com/luminyra/veto"
)

// DefaultRegion is the signing region when Config.Region is empty.
const DefaultRegion = "us-east-1"

// Config locates a bucket and the credentials to reach it. Its tags let
// github.com/luminyra/conf and TOML decoders fill it; nest it in a
// service's configuration under env:"STORAGE" to read STORAGE_ENDPOINT,
// STORAGE_SECRET_ACCESS_KEY and so on. Client, Retry and Now are set in
// code.
type Config struct {
	// Endpoint is the S3 API URL, such as
	// https://<account>.r2.cloudflarestorage.com or http://localhost:9000.
	// Empty means AWS: https://s3.<region>.amazonaws.com.
	Endpoint string `toml:"endpoint" json:"endpoint" env:"ENDPOINT" usage:"S3 API URL; empty for AWS S3 in the region"`
	// Region is the signing region. Empty means us-east-1. R2 uses auto.
	Region string `toml:"region" json:"region" env:"REGION" default:"us-east-1" usage:"signing region; auto for Cloudflare R2"`
	// Bucket holds the objects.
	Bucket string `toml:"bucket" json:"bucket" env:"BUCKET" required:"true" usage:"bucket name"`
	// AccessKeyID and SecretAccessKey sign every request.
	AccessKeyID     string `toml:"access_key_id" json:"access_key_id" env:"ACCESS_KEY_ID" required:"true" usage:"access key ID"`
	SecretAccessKey string `toml:"secret_access_key" json:"secret_access_key" env:"SECRET_ACCESS_KEY" required:"true" secret:"true" usage:"secret access key"`
	// SessionToken accompanies temporary credentials, such as from AWS STS.
	SessionToken string `toml:"session_token" json:"session_token" env:"SESSION_TOKEN" secret:"true" usage:"session token of temporary credentials"`
	// PathStyle addresses the bucket in the path, host/bucket/key, rather
	// than in the host name, bucket.host/key. MinIO usually needs it. An
	// endpoint that is an IP address or localhost always uses it, and so
	// does a bucket name with dots over HTTPS, which would not match the
	// provider's certificate in the host name.
	PathStyle bool `toml:"path_style" json:"path_style" env:"PATH_STYLE" usage:"put the bucket in the URL path instead of the host name"`

	// PublicURL is where clients reach the bucket's objects, when a gateway
	// passes them on to Endpoint, such as https://files.example.com/media. It
	// replaces everything before the key in presigned URLs and forms, which
	// stay signed for Endpoint: the gateway has to send the Host and the path
	// that Endpoint expects. Empty means that clients reach Endpoint itself.
	PublicURL string `toml:"public_url" json:"public_url" env:"PUBLIC_URL" usage:"address of the bucket behind a gateway, for presigned URLs; empty for the endpoint"`

	// Client sends requests. Nil means http.DefaultClient. Use a client
	// without a Timeout for large objects and bound calls with contexts.
	Client *http.Client `toml:"-" json:"-"`
	// Retry retries requests that failed transiently. Nil means the zero
	// resil.Retry: three attempts. Set Attempts to 1 to turn retries off.
	Retry *resil.Retry `toml:"-" json:"-"`
	// Now supplies the signing time. Nil uses time.Now.
	Now func() time.Time `toml:"-" json:"-"`
}

var bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// Validate reports every malformed setting. Missing required settings are
// left to the required tags, which github.com/luminyra/conf reports, and
// to New, which reports them with the rest.
func (cfg Config) Validate() error {
	return veto.All(
		veto.Field("endpoint", cfg.Endpoint, func(s string) error {
			if s == "" {
				return nil
			}
			if _, err := parseEndpoint(s); err != nil {
				return veto.Fail("INVALID_ENDPOINT", "must be an http or https URL without a path, query or credentials")
			}
			return nil
		}),
		veto.Field("public_url", cfg.PublicURL, func(s string) error {
			if s == "" {
				return nil
			}
			u, err := url.Parse(s)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || strings.ContainsAny(s, "?#") {
				return veto.Fail("INVALID_PUBLIC_URL", "must be an http or https URL without a query or credentials")
			}
			return nil
		}),
		veto.Field("region", cfg.Region, func(s string) error {
			if strings.ContainsAny(s, "/ \t\r\n") {
				return veto.Fail("INVALID_REGION", "must be a region name such as us-east-1 or auto")
			}
			return nil
		}),
		veto.Field("bucket", cfg.Bucket, func(s string) error {
			if s != "" && !bucketName.MatchString(s) {
				return veto.Fail("INVALID_BUCKET", "must be 3 to 63 lowercase letters, digits, dots and hyphens")
			}
			return nil
		}),
	)
}

func parseEndpoint(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("silo: invalid endpoint %q", s)
	}
	return u, nil
}

// Client stores and fetches objects in one bucket and presigns URLs for
// other clients. It is safe for concurrent use.
type Client struct {
	signer    signer
	bucket    string
	scheme    string
	host      string // host of object URLs, with the bucket when virtual-hosted
	prefix    string // path prefix of object URLs: "/bucket/" or "/"
	public    string // what precedes the key in presigned URLs
	http      *http.Client
	retry     resil.Retry
	now       func() time.Time
	pathStyle bool
}

// New returns a client for cfg, or an error listing every missing or
// malformed setting.
func New(cfg Config) (*Client, error) {
	err := veto.All(
		veto.Field("bucket", cfg.Bucket, veto.Required),
		veto.Field("access_key_id", cfg.AccessKeyID, veto.Required),
		veto.Field("secret_access_key", cfg.SecretAccessKey, veto.Required),
		cfg.Validate(),
	)
	if err != nil {
		return nil, fmt.Errorf("silo: %w", err)
	}
	if cfg.Retry != nil {
		if err := cfg.Retry.Validate(); err != nil {
			return nil, fmt.Errorf("silo: Retry: %w", err)
		}
	}
	region := cfg.Region
	if region == "" {
		region = DefaultRegion
	}
	endpoint := cfg.Endpoint
	if endpoint == "" {
		endpoint = "https://s3." + region + ".amazonaws.com"
	}
	u, _ := parseEndpoint(endpoint)
	c := &Client{
		signer: signer{
			accessKey: cfg.AccessKeyID,
			secret:    cfg.SecretAccessKey,
			token:     cfg.SessionToken,
			region:    region,
		},
		bucket:    cfg.Bucket,
		scheme:    u.Scheme,
		http:      cfg.Client,
		now:       cfg.Now,
		pathStyle: cfg.PathStyle || literalHost(u.Hostname()) || u.Scheme == "https" && strings.Contains(cfg.Bucket, "."),
	}
	if c.pathStyle {
		c.host, c.prefix = u.Host, "/"+cfg.Bucket+"/"
	} else {
		c.host, c.prefix = cfg.Bucket+"."+u.Host, "/"
	}
	c.public = c.scheme + "://" + c.host + c.prefix
	if cfg.PublicURL != "" {
		c.public = strings.TrimRight(cfg.PublicURL, "/") + "/"
	}
	if c.http == nil {
		c.http = http.DefaultClient
	}
	if c.now == nil {
		c.now = time.Now
	}
	if cfg.Retry != nil {
		c.retry = *cfg.Retry
	}
	if c.retry.Retryable == nil {
		c.retry.Retryable = transient
	}
	return c, nil
}

// literalHost reports whether host cannot carry a bucket as a subdomain.
// A bucket name with dots cannot either over HTTPS, because the extra labels
// do not match the provider's wildcard certificate; New checks that apart.
func literalHost(host string) bool {
	return host == "localhost" || net.ParseIP(host) != nil
}

// Bucket returns the bucket name.
func (c *Client) Bucket() string { return c.bucket }

// URL returns the unsigned URL of the object at key. It serves the object
// only if the bucket allows public reads; R2 public buckets and CDNs
// usually have a URL of their own.
func (c *Client) URL(key string) string {
	return c.scheme + "://" + c.host + c.prefix + uriEncode(key, false)
}

// checkKey reports a key that S3 would refuse: empty, longer than 1024
// bytes or not UTF-8.
func checkKey(key string) error {
	if key == "" || len(key) > 1024 || !utf8.ValidString(key) {
		return fmt.Errorf("%w %q: must be 1 to 1024 bytes of UTF-8", ErrInvalidKey, key)
	}
	return nil
}
