/*
Copyright 2026 The KubeVela Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package httpauth applies credentials to an outbound HTTP request: a bearer
// token, basic auth, an OAuth2 client-credentials grant, an AWS Signature V4 or
// a GCP service account's access token. The caller resolves the credentials and
// sends the request; what is minted along the way (access tokens, assumed-role
// keys) is cached here until shortly before it expires.
package httpauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awscreds "github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"golang.org/x/net/http/httpguts"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
	"golang.org/x/oauth2/jwt"
)

// The schemes, named as the ConfigTemplates that hold their credentials.
const (
	Bearer                  = "http-bearer"
	Basic                   = "http-basic"
	OAuth2ClientCredentials = "oauth2-client-credentials"
	AWSSigV4                = "aws-sigv4"
	GCPServiceAccount       = "gcp-service-account"
	Header                  = "http-header"
)

// Schemes lists every scheme Authorize applies.
var Schemes = []string{Bearer, Basic, OAuth2ClientCredentials, AWSSigV4, GCPServiceAccount, Header}

// framingHeaders say how a request is carried, not who sends it, so Header
// never sets them.
var framingHeaders = []string{"Host", "Content-Length", "Transfer-Encoding", "Connection", "Te", "Trailer", "Upgrade"}

// DefaultGCPScope is the scope a GCP service account asks for when its
// credentials name none.
const DefaultGCPScope = "https://www.googleapis.com/auth/cloud-platform"

// refreshBefore is how long before it expires a cached token is replaced.
const refreshBefore = time.Minute

// maxCached bounds the minted credentials kept at once.
const maxCached = 1024

// Credentials are the resolved values of one set of credentials.
type Credentials struct {
	// Scheme is one of Schemes.
	Scheme string
	// Identity keys what is minted from these credentials. It must change
	// whenever Values do (a Config's UID and resourceVersion); empty caches nothing.
	Identity string
	// Values are the scheme's inputs, as its ConfigTemplate names them.
	Values map[string]any
}

// Authenticator applies Credentials to requests, caching minted tokens.
type Authenticator struct {
	now         func() time.Time
	stsEndpoint string

	mu    sync.Mutex
	cache map[string]*minted
}

type minted struct {
	mu     sync.Mutex
	used   time.Time
	token  string
	aws    aws.Credentials
	expiry time.Time
}

// New returns an Authenticator with an empty cache.
func New() *Authenticator {
	return &Authenticator{now: time.Now, cache: map[string]*minted{}}
}

// Authorize adds what c's scheme needs to req. client sends any request the
// scheme makes itself (a token grant, an STS AssumeRole), so it must carry the
// same outbound checks as req. Errors name the failure, never a secret.
func (a *Authenticator) Authorize(ctx context.Context, client *http.Client, req *http.Request, c Credentials) error {
	v := values(c.Values)
	switch c.Scheme {
	case Bearer:
		token, err := v.required("token")
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		return nil
	case Basic:
		user, err := v.required("username")
		if err != nil {
			return err
		}
		req.SetBasicAuth(user, v.str("password"))
		return nil
	case OAuth2ClientCredentials:
		token, err := a.token(c, func(e *minted) error { return e.clientCredentials(ctx, client, v) })
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		return nil
	case GCPServiceAccount:
		token, err := a.token(c, func(e *minted) error { return e.serviceAccount(ctx, client, v) })
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		return nil
	case AWSSigV4:
		return a.sign(ctx, client, req, c, v)
	case Header:
		name, err := headerName(v)
		if err != nil {
			return err
		}
		value, err := v.required("value")
		if err != nil {
			return err
		}
		req.Header.Set(name, value)
		return nil
	default:
		return fmt.Errorf("unknown scheme %q: one of %s", c.Scheme, strings.Join(Schemes, ", "))
	}
}

// token returns the cached token for c, minting one with mint when there is
// none or it expires within refreshBefore.
func (a *Authenticator) token(c Credentials, mint func(*minted) error) (string, error) {
	e := a.entry(c)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.token == "" || !a.now().Add(refreshBefore).Before(e.expiry) {
		e.token = ""
		if err := mint(e); err != nil {
			return "", err
		}
	}
	return e.token, nil
}

// entry is c's cache slot; credentials with no identity get one of their own.
func (a *Authenticator) entry(c Credentials) *minted {
	if c.Identity == "" {
		return &minted{}
	}
	key := c.Scheme + "\x00" + c.Identity
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	e, ok := a.cache[key]
	if !ok {
		if len(a.cache) >= maxCached {
			a.evict()
		}
		e = &minted{}
		a.cache[key] = e
	}
	e.used = now
	return e
}

// evict drops the least recently used slot. It runs with a.mu held.
func (a *Authenticator) evict() {
	var oldest string
	var at time.Time
	for k, e := range a.cache {
		if oldest == "" || e.used.Before(at) {
			oldest, at = k, e.used
		}
	}
	delete(a.cache, oldest)
}

func (a *Authenticator) cached() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.cache)
}

func (e *minted) clientCredentials(ctx context.Context, client *http.Client, v values) error {
	tokenURL, err := v.required("tokenURL")
	if err != nil {
		return err
	}
	clientID, err := v.required("clientID")
	if err != nil {
		return err
	}
	cfg := clientcredentials.Config{
		ClientID:     clientID,
		ClientSecret: v.str("clientSecret"),
		TokenURL:     tokenURL,
		Scopes:       v.list("scopes"),
	}
	tok, err := cfg.Token(context.WithValue(ctx, oauth2.HTTPClient, client))
	if err != nil {
		return grantError(tokenURL, err)
	}
	e.token, e.expiry = tok.AccessToken, tok.Expiry
	return nil
}

// serviceAccountKey is the part of a GCP service account key file a token
// exchange needs.
type serviceAccountKey struct {
	ClientEmail  string `json:"client_email"`
	PrivateKey   string `json:"private_key"`
	PrivateKeyID string `json:"private_key_id"`
	TokenURI     string `json:"token_uri"`
}

func (e *minted) serviceAccount(ctx context.Context, client *http.Client, v values) error {
	raw, err := v.required("key")
	if err != nil {
		return err
	}
	var key serviceAccountKey
	if err := json.Unmarshal([]byte(raw), &key); err != nil {
		return errors.New("key is not a service account key file")
	}
	if key.ClientEmail == "" || key.PrivateKey == "" || key.TokenURI == "" {
		return errors.New("the service account key needs client_email, private_key and token_uri")
	}
	scopes := v.list("scopes")
	if len(scopes) == 0 {
		scopes = []string{DefaultGCPScope}
	}
	cfg := jwt.Config{
		Email:        key.ClientEmail,
		PrivateKey:   []byte(key.PrivateKey),
		PrivateKeyID: key.PrivateKeyID,
		Scopes:       scopes,
		TokenURL:     key.TokenURI,
	}
	tok, err := cfg.TokenSource(context.WithValue(ctx, oauth2.HTTPClient, client)).Token()
	if err != nil {
		return grantError(key.TokenURI, err)
	}
	e.token, e.expiry = tok.AccessToken, tok.Expiry
	return nil
}

// grantError reports a failed token grant by the endpoint's host, the error
// code and the status, leaving out the response body, which may echo the request.
func grantError(tokenURL string, err error) error {
	host := tokenURL
	if u, perr := neturl.Parse(tokenURL); perr == nil && u.Host != "" {
		host = u.Host
	}
	var re *oauth2.RetrieveError
	if errors.As(err, &re) {
		code := re.ErrorCode
		if code == "" {
			code = "refused"
		}
		status := 0
		if re.Response != nil {
			status = re.Response.StatusCode
		}
		return fmt.Errorf("token grant from %s: %s (status %d)", host, code, status)
	}
	return fmt.Errorf("token grant from %s failed", host)
}

func (a *Authenticator) sign(ctx context.Context, client *http.Client, req *http.Request, c Credentials, v values) error {
	region, err := v.required("region")
	if err != nil {
		return err
	}
	service, err := v.required("service")
	if err != nil {
		return err
	}
	keyID, secret := v.str("accessKeyID"), v.str("secretAccessKey")
	if keyID == "" || secret == "" {
		return errors.New("accessKeyID and secretAccessKey are required")
	}
	creds := aws.Credentials{AccessKeyID: keyID, SecretAccessKey: secret, SessionToken: v.str("sessionToken")}
	if role := v.str("roleARN"); role != "" {
		e := a.entry(c)
		e.mu.Lock()
		if e.aws.AccessKeyID == "" || !a.now().Add(refreshBefore).Before(e.expiry) {
			if err := e.assumeRole(ctx, client, a.stsEndpoint, region, creds, role, v.str("externalID")); err != nil {
				e.mu.Unlock()
				return err
			}
		}
		creds = e.aws
		e.mu.Unlock()
	}

	body, err := requestBody(req)
	if err != nil {
		return err
	}
	hash := payloadHash(string(body))
	req.Header.Set("X-Amz-Content-Sha256", hash)
	return v4.NewSigner().SignHTTP(ctx, creds, req, hash, service, region, a.now())
}

func (e *minted) assumeRole(ctx context.Context, client *http.Client, endpoint, region string, base aws.Credentials, role, externalID string) error {
	opts := sts.Options{
		Region:      region,
		Credentials: awscreds.StaticCredentialsProvider{Value: base},
		HTTPClient:  client,
	}
	if endpoint != "" {
		opts.BaseEndpoint = aws.String(endpoint)
	}
	in := &sts.AssumeRoleInput{RoleArn: aws.String(role), RoleSessionName: aws.String("kubevela")}
	if externalID != "" {
		in.ExternalId = aws.String(externalID)
	}
	out, err := sts.New(opts).AssumeRole(ctx, in)
	if err != nil {
		return fmt.Errorf("assume role %s: %w", role, err)
	}
	if out.Credentials == nil || out.Credentials.AccessKeyId == nil || out.Credentials.SecretAccessKey == nil {
		return fmt.Errorf("assume role %s: STS returned no credentials", role)
	}
	e.aws = aws.Credentials{
		AccessKeyID:     *out.Credentials.AccessKeyId,
		SecretAccessKey: *out.Credentials.SecretAccessKey,
		SessionToken:    aws.ToString(out.Credentials.SessionToken),
	}
	e.expiry = aws.ToTime(out.Credentials.Expiration)
	return nil
}

// requestBody reads req's body and puts an unread copy back.
func requestBody(req *http.Request) ([]byte, error) {
	if req.Body == nil || req.Body == http.NoBody {
		return nil, nil
	}
	b, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	_ = req.Body.Close()
	req.Body = io.NopCloser(bytes.NewReader(b))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
	return b, nil
}

func payloadHash(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// signatureHeaders are what a Signature V4 adds; a redirect never carries them.
var signatureHeaders = []string{"Authorization", "X-Amz-Date", "X-Amz-Security-Token", "X-Amz-Content-Sha256"}

// StripOnRedirect removes c's credentials from a redirected request: a
// signature on every hop, since it covers the original URL; a token, basic
// auth or a keyed header on a hop to another host. Call it from the client's
// CheckRedirect.
func StripOnRedirect(req *http.Request, via []*http.Request, c Credentials) {
	if c.Scheme == AWSSigV4 {
		for _, h := range signatureHeaders {
			req.Header.Del(h)
		}
		return
	}
	if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
		req.Header.Del("Authorization")
		if name, err := headerName(values(c.Values)); c.Scheme == Header && err == nil {
			req.Header.Del(name)
		}
	}
}

// headerName is the header a Header scheme sets, refused where it is not a
// valid name or says how the request is carried.
func headerName(v values) (string, error) {
	name, err := v.required("header")
	if err != nil {
		return "", err
	}
	if !httpguts.ValidHeaderFieldName(name) {
		return "", fmt.Errorf("header %q is not a valid header name", name)
	}
	for _, f := range framingHeaders {
		if strings.EqualFold(name, f) {
			return "", fmt.Errorf("header %q says how a request is carried, so it cannot hold credentials", name)
		}
	}
	return name, nil
}

// values reads a scheme's inputs.
type values map[string]any

func (v values) str(key string) string {
	s, _ := v[key].(string)
	return s
}

func (v values) required(key string) (string, error) {
	if s := v.str(key); s != "" {
		return s, nil
	}
	return "", fmt.Errorf("%s is required", key)
}

// list reads a list of strings, or one space-separated string.
func (v values) list(key string) []string {
	switch l := v[key].(type) {
	case string:
		return strings.Fields(l)
	case []string:
		return l
	case []any:
		out := make([]string, 0, len(l))
		for _, x := range l {
			if s, ok := x.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}
