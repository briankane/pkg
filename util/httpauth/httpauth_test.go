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

package httpauth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newRequest(t *testing.T, method, target, body string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, target, strings.NewReader(body))
	require.NoError(t, err)
	return req
}

func TestBearer(t *testing.T) {
	a := New()
	req := newRequest(t, http.MethodGet, "https://api.example.com/x", "")
	require.NoError(t, a.Authorize(context.Background(), http.DefaultClient, req,
		Credentials{Scheme: Bearer, Identity: "1", Values: map[string]any{"token": "t0k"}}))
	require.Equal(t, "Bearer t0k", req.Header.Get("Authorization"))
}

func TestBasic(t *testing.T) {
	a := New()
	req := newRequest(t, http.MethodGet, "https://api.example.com/x", "")
	require.NoError(t, a.Authorize(context.Background(), http.DefaultClient, req,
		Credentials{Scheme: Basic, Identity: "1", Values: map[string]any{"username": "u", "password": "p"}}))
	user, pass, ok := req.BasicAuth()
	require.True(t, ok)
	require.Equal(t, "u", user)
	require.Equal(t, "p", pass)
}

func TestHeader(t *testing.T) {
	req := newRequest(t, http.MethodGet, "https://api.example.com/x", "")
	require.NoError(t, New().Authorize(context.Background(), http.DefaultClient, req, Credentials{
		Scheme: Header, Values: map[string]any{"header": "X-API-Key", "value": "k3y-s3cr3t"}}))
	require.Equal(t, "k3y-s3cr3t", req.Header.Get("X-API-Key"))
}

func TestHeaderRefusesNamesThatAreNotCredentials(t *testing.T) {
	for _, name := range []string{"Host", "content-length", "Transfer-Encoding", "Connection", "X-Bad Name", "X-A\r\nX-B", ""} {
		req := newRequest(t, http.MethodGet, "https://api.example.com/x", "")
		err := New().Authorize(context.Background(), http.DefaultClient, req, Credentials{
			Scheme: Header, Values: map[string]any{"header": name, "value": "k3y-s3cr3t"}})
		require.Error(t, err, name)
		require.NotContains(t, err.Error(), "k3y-s3cr3t")
	}
	req := newRequest(t, http.MethodGet, "https://api.example.com/x", "")
	err := New().Authorize(context.Background(), http.DefaultClient, req, Credentials{
		Scheme: Header, Values: map[string]any{"header": "X-API-Key"}})
	require.ErrorContains(t, err, "value is required")
}

func TestRefusesAnUnknownSchemeAndMissingValues(t *testing.T) {
	a := New()
	req := newRequest(t, http.MethodGet, "https://api.example.com/x", "")
	err := a.Authorize(context.Background(), http.DefaultClient, req, Credentials{Scheme: "kerberos"})
	require.ErrorContains(t, err, `unknown scheme "kerberos"`)

	err = a.Authorize(context.Background(), http.DefaultClient, req,
		Credentials{Scheme: Bearer, Values: map[string]any{"token": ""}})
	require.ErrorContains(t, err, "token is required")
	require.Empty(t, req.Header.Get("Authorization"))
}

func TestErrorsNeverCarryTheSecret(t *testing.T) {
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprintf(w, `{"error":"invalid_client","error_description":"bad secret %s"}`, r.Form.Get("client_secret"))
	}))
	defer tokens.Close()
	a := New()
	req := newRequest(t, http.MethodGet, "https://api.example.com/x", "")
	err := a.Authorize(context.Background(), tokens.Client(), req, Credentials{Scheme: OAuth2ClientCredentials, Identity: "1",
		Values: map[string]any{"tokenURL": tokens.URL, "clientID": "id", "clientSecret": "s3cr3t-value"}})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "s3cr3t-value")
	require.ErrorContains(t, err, "invalid_client")
}

// tokenServer answers a client-credentials or JWT-bearer grant with a token
// valid for ttl, counting the grants it served.
func tokenServer(t *testing.T, ttl time.Duration, check func(url.Values)) (*httptest.Server, *int32) {
	t.Helper()
	var grants int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		check(r.Form)
		n := atomic.AddInt32(&grants, 1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": fmt.Sprintf("tok-%d", n),
			"token_type":   "Bearer",
			"expires_in":   int(ttl.Seconds()),
		})
	}))
	t.Cleanup(srv.Close)
	return srv, &grants
}

func TestOAuth2ClientCredentialsCachesUntilShortlyBeforeExpiry(t *testing.T) {
	srv, grants := tokenServer(t, 10*time.Minute, func(f url.Values) {
		require.Equal(t, "client_credentials", f.Get("grant_type"))
		require.Equal(t, "read write", f.Get("scope"))
	})
	now := time.Now()
	a := New()
	a.now = func() time.Time { return now }
	creds := Credentials{Scheme: OAuth2ClientCredentials, Identity: "uid/1", Values: map[string]any{
		"tokenURL": srv.URL, "clientID": "id", "clientSecret": "secret", "scopes": []any{"read", "write"}}}

	authorize := func() string {
		req := newRequest(t, http.MethodGet, "https://api.example.com/x", "")
		require.NoError(t, a.Authorize(context.Background(), srv.Client(), req, creds))
		return req.Header.Get("Authorization")
	}
	require.Equal(t, "Bearer tok-1", authorize())
	require.Equal(t, "Bearer tok-1", authorize())
	require.EqualValues(t, 1, atomic.LoadInt32(grants))

	// Inside the last minute of the token's life a new one is minted.
	now = now.Add(9*time.Minute + 30*time.Second)
	require.Equal(t, "Bearer tok-2", authorize())

	// A changed Config (a new identity) never reuses the old token.
	creds.Identity = "uid/2"
	require.Equal(t, "Bearer tok-3", authorize())
	require.EqualValues(t, 3, atomic.LoadInt32(grants))
}

// Calls that need a token at once share one grant.
func TestConcurrentCallsShareOneGrant(t *testing.T) {
	srv, grants := tokenServer(t, 10*time.Minute, func(url.Values) { time.Sleep(50 * time.Millisecond) })
	a := New()
	creds := Credentials{Scheme: OAuth2ClientCredentials, Identity: "uid/1", Values: map[string]any{
		"tokenURL": srv.URL, "clientID": "id", "clientSecret": "secret"}}
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := newRequest(t, http.MethodGet, "https://api.example.com/x", "")
			assert.NoError(t, a.Authorize(context.Background(), srv.Client(), req, creds))
			assert.Equal(t, "Bearer tok-1", req.Header.Get("Authorization"))
		}()
	}
	wg.Wait()
	require.EqualValues(t, 1, atomic.LoadInt32(grants))
}

func TestCacheIsBounded(t *testing.T) {
	srv, _ := tokenServer(t, time.Hour, func(url.Values) {})
	a := New()
	for i := 0; i < maxCached+10; i++ {
		req := newRequest(t, http.MethodGet, "https://api.example.com/x", "")
		require.NoError(t, a.Authorize(context.Background(), srv.Client(), req, Credentials{
			Scheme: OAuth2ClientCredentials, Identity: fmt.Sprint(i),
			Values: map[string]any{"tokenURL": srv.URL, "clientID": "id", "clientSecret": "s"}}))
	}
	require.LessOrEqual(t, a.cached(), maxCached)
}

func testServiceAccountKey(t *testing.T, tokenURI string) (string, *rsa.PublicKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	b, err := json.Marshal(map[string]string{
		"type":           "service_account",
		"client_email":   "robot@project.iam.gserviceaccount.com",
		"private_key_id": "kid-1",
		"private_key":    string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"token_uri":      tokenURI,
	})
	require.NoError(t, err)
	return string(b), &key.PublicKey
}

func TestGCPServiceAccountExchangesASignedJWT(t *testing.T) {
	var assertion string
	srv, grants := tokenServer(t, time.Hour, func(f url.Values) {
		require.Equal(t, "urn:ietf:params:oauth:grant-type:jwt-bearer", f.Get("grant_type"))
		assertion = f.Get("assertion")
	})
	keyJSON, _ := testServiceAccountKey(t, srv.URL)
	a := New()
	creds := Credentials{Scheme: GCPServiceAccount, Identity: "uid/1", Values: map[string]any{"key": keyJSON}}
	for i := 0; i < 2; i++ {
		req := newRequest(t, http.MethodGet, "https://storage.googleapis.com/b", "")
		require.NoError(t, a.Authorize(context.Background(), srv.Client(), req, creds))
		require.Equal(t, "Bearer tok-1", req.Header.Get("Authorization"))
	}
	require.EqualValues(t, 1, atomic.LoadInt32(grants))

	parts := strings.Split(assertion, ".")
	require.Len(t, parts, 3)
	claims, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	var c map[string]any
	require.NoError(t, json.Unmarshal(claims, &c))
	require.Equal(t, "robot@project.iam.gserviceaccount.com", c["iss"])
	require.Equal(t, "https://www.googleapis.com/auth/cloud-platform", c["scope"])
}

func TestGCPServiceAccountRefusesAKeyWithoutATokenURI(t *testing.T) {
	keyJSON, _ := testServiceAccountKey(t, "")
	req := newRequest(t, http.MethodGet, "https://storage.googleapis.com/b", "")
	err := New().Authorize(context.Background(), http.DefaultClient, req,
		Credentials{Scheme: GCPServiceAccount, Identity: "1", Values: map[string]any{"key": keyJSON}})
	require.ErrorContains(t, err, "token_uri")
}

func TestAWSSigV4SignsTheRequestAndItsBody(t *testing.T) {
	a := New()
	at := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return at }
	req := newRequest(t, http.MethodPost, "https://sqs.eu-west-1.amazonaws.com/", "Action=ListQueues")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	require.NoError(t, a.Authorize(context.Background(), http.DefaultClient, req, Credentials{
		Scheme: AWSSigV4, Identity: "1", Values: map[string]any{
			"region": "eu-west-1", "service": "sqs",
			"accessKeyID": "AKIDEXAMPLE", "secretAccessKey": "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY",
			"sessionToken": "session"}}))

	auth := req.Header.Get("Authorization")
	require.True(t, strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20261220/eu-west-1/sqs/aws4_request"), auth)
	require.Contains(t, auth, "SignedHeaders=")
	require.Contains(t, auth, "Signature=")
	require.Equal(t, "20261220T100000Z", req.Header.Get("X-Amz-Date"))
	require.Equal(t, "session", req.Header.Get("X-Amz-Security-Token"))
	// SHA-256 of the body: a signer that skipped it would sign the empty payload.
	sum := sha256.Sum256([]byte("Action=ListQueues"))
	require.Equal(t, hex.EncodeToString(sum[:]), req.Header.Get("X-Amz-Content-Sha256"))
	body, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	require.Equal(t, "Action=ListQueues", string(body))
}

func TestAWSSigV4AssumesTheRoleFirstAndCachesIt(t *testing.T) {
	var calls int32
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		require.Equal(t, "AssumeRole", r.Form.Get("Action"))
		require.Equal(t, "arn:aws:iam::123456789012:role/vela", r.Form.Get("RoleArn"))
		require.True(t, strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=AKIDBASE/"))
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "text/xml")
		_, _ = fmt.Fprintf(w, `<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><AssumeRoleResult>
<Credentials><AccessKeyId>ASIAROLE</AccessKeyId><SecretAccessKey>rolesecret</SecretAccessKey><SessionToken>roletoken</SessionToken>
<Expiration>%s</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	}))
	defer sts.Close()

	a := New()
	a.stsEndpoint = sts.URL
	creds := Credentials{Scheme: AWSSigV4, Identity: "uid/1", Values: map[string]any{
		"region": "eu-west-1", "service": "s3", "accessKeyID": "AKIDBASE", "secretAccessKey": "base",
		"roleARN": "arn:aws:iam::123456789012:role/vela"}}
	for i := 0; i < 2; i++ {
		req := newRequest(t, http.MethodGet, "https://s3.eu-west-1.amazonaws.com/bucket", "")
		require.NoError(t, a.Authorize(context.Background(), sts.Client(), req, creds))
		require.Contains(t, req.Header.Get("Authorization"), "Credential=ASIAROLE/")
		require.Equal(t, "roletoken", req.Header.Get("X-Amz-Security-Token"))
	}
	require.EqualValues(t, 1, atomic.LoadInt32(&calls))
}

func TestAWSSigV4NeedsKeys(t *testing.T) {
	req := newRequest(t, http.MethodGet, "https://s3.eu-west-1.amazonaws.com/b", "")
	err := New().Authorize(context.Background(), http.DefaultClient, req, Credentials{
		Scheme: AWSSigV4, Identity: "1", Values: map[string]any{"region": "eu-west-1", "service": "s3"}})
	require.ErrorContains(t, err, "accessKeyID and secretAccessKey are required")
}

func TestStripOnRedirect(t *testing.T) {
	first := newRequest(t, http.MethodGet, "https://api.example.com/a", "")
	same := newRequest(t, http.MethodGet, "https://api.example.com/b", "")
	same.Header.Set("Authorization", "Bearer x")
	StripOnRedirect(same, []*http.Request{first}, Credentials{Scheme: Bearer})
	require.Equal(t, "Bearer x", same.Header.Get("Authorization"), "a bearer token follows a redirect on the same host")

	other := newRequest(t, http.MethodGet, "https://evil.example.net/b", "")
	other.Header.Set("Authorization", "Bearer x")
	StripOnRedirect(other, []*http.Request{first}, Credentials{Scheme: Bearer})
	require.Empty(t, other.Header.Get("Authorization"))

	keyed := Credentials{Scheme: Header, Values: map[string]any{"header": "X-API-Key", "value": "k"}}
	sameKey := newRequest(t, http.MethodGet, "https://api.example.com/b", "")
	sameKey.Header.Set("X-API-Key", "k")
	StripOnRedirect(sameKey, []*http.Request{first}, keyed)
	require.Equal(t, "k", sameKey.Header.Get("X-API-Key"), "a key follows a redirect on the same host")
	otherKey := newRequest(t, http.MethodGet, "https://evil.example.net/b", "")
	otherKey.Header.Set("X-API-Key", "k")
	StripOnRedirect(otherKey, []*http.Request{first}, keyed)
	require.Empty(t, otherKey.Header.Get("X-API-Key"), "never to another host")

	signed := newRequest(t, http.MethodGet, "https://api.example.com/b", "")
	for _, h := range []string{"Authorization", "X-Amz-Date", "X-Amz-Security-Token", "X-Amz-Content-Sha256"} {
		signed.Header.Set(h, "v")
	}
	StripOnRedirect(signed, []*http.Request{first}, Credentials{Scheme: AWSSigV4})
	for _, h := range []string{"Authorization", "X-Amz-Date", "X-Amz-Security-Token", "X-Amz-Content-Sha256"} {
		require.Empty(t, signed.Header.Get(h), "a signature is never carried to another request: %s", h)
	}
}
