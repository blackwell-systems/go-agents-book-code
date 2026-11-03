package resource

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/modelcontextprotocol/go-sdk/auth"
)

const (
	testIssuer   = "https://auth.example.com"
	testResource = "https://mcp.example.com/mcp"
)

var testNow = time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)

// A keyServer is an authorization server's JWKS endpoint, with a key
// that can be rotated and a count of how often it was fetched.
type keyServer struct {
	*httptest.Server
	mu      sync.Mutex
	key     *ecdsa.PrivateKey
	kid     string
	fetches atomic.Int32
}

func newKeyServer(t *testing.T) *keyServer {
	ks := &keyServer{}
	ks.rotate(t, "k1")
	ks.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		ks.fetches.Add(1)
		ks.mu.Lock()
		set := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &ks.key.PublicKey,
			KeyID: ks.kid, Algorithm: "ES256", Use: "sig"}}}
		ks.mu.Unlock()
		_ = json.MarshalWrite(w, set)
	}))
	t.Cleanup(ks.Close)
	return ks
}

func (ks *keyServer) rotate(t *testing.T, kid string) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ks.mu.Lock()
	ks.key, ks.kid = key, kid
	ks.mu.Unlock()
}

// claims is what a test token carries; nil fields are left out.
type claims struct {
	jwt.Claims
	Scope    string `json:"scope,omitempty"`
	ClientID string `json:"client_id,omitempty"`
}

func goodClaims() claims {
	c := claims{Scope: "issues:read", ClientID: "https://client.example/c.json"}
	c.Issuer, c.Subject, c.ID = testIssuer, "reader", "t1"
	c.Audience = jwt.Audience{testResource}
	c.IssuedAt = jwt.NewNumericDate(testNow.Add(-time.Minute))
	c.Expiry = jwt.NewNumericDate(testNow.Add(4 * time.Minute))
	return c
}

// sign signs c with the key server's key, as typ.
func (ks *keyServer) sign(t *testing.T, c claims, typ string) string {
	ks.mu.Lock()
	key, kid := ks.key, ks.kid
	ks.mu.Unlock()
	return signWith(t, key, kid, c, typ)
}

func signWith(t *testing.T, key *ecdsa.PrivateKey, kid string, c claims, typ string) string {
	opts := (&jose.SignerOptions{}).WithType(jose.ContentType(typ))
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256,
		Key: jose.JSONWebKey{Key: key, KeyID: kid}}, opts)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := jwt.Signed(s).Claims(c).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// unsigned is the "alg": "none" token an attacker would send.
func unsigned(t *testing.T, c claims) string {
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none","typ":"at+jwt","kid":"k1"}`)) + "." + enc(b) + "."
}

// hmacWithPublicKey is the algorithm-confusion attack: an HS256 token
// whose secret is the server's public key, which an attacker knows.
func hmacWithPublicKey(t *testing.T, ks *keyServer, c claims) string {
	pub, err := x509.MarshalPKIXPublicKey(&ks.key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.HS256, Key: pub},
		(&jose.SignerOptions{}).WithType("at+jwt").WithHeader("kid", ks.kid))
	if err != nil {
		t.Fatal(err)
	}
	tok, err := jwt.Signed(s).Claims(c).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func newVerifier(ks *keyServer) *Verifier {
	return &Verifier{Issuer: testIssuer, Resource: testResource,
		JWKSURL: ks.URL, Leeway: 30 * time.Second,
		Now: func() time.Time { return testNow }}
}

// tag::refuse-test[]

// TestVerifyRefuses checks each way a token can fail. Every refusal
// must be an ErrInvalidToken, which the SDK answers with 401.
func TestVerifyRefuses(t *testing.T) {
	ks := newKeyServer(t)
	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	with := func(f func(*claims)) claims {
		c := goodClaims()
		f(&c)
		return c
	}
	cases := []struct {
		name, token, want string
	}{
		{"for another resource", ks.sign(t, with(func(c *claims) {
			c.Audience = jwt.Audience{"https://other.example.com/mcp"}
		}), "at+jwt"), "another resource"},
		{"no audience", ks.sign(t, with(func(c *claims) {
			c.Audience = nil
		}), "at+jwt"), "another resource"},
		{"another issuer", ks.sign(t, with(func(c *claims) {
			c.Issuer = "https://evil.example.com"
		}), "at+jwt"), "another authorization server"},
		{"expired past the leeway", ks.sign(t, with(func(c *claims) {
			c.Expiry = jwt.NewNumericDate(testNow.Add(-time.Minute))
		}), "at+jwt"), "expired"},
		{"no expiry", ks.sign(t, with(func(c *claims) {
			c.Expiry = nil
		}), "at+jwt"), "no expiry"},
		{"an ID token", ks.sign(t, goodClaims(), "JWT"),
			"not a JWT access token"},
		{"alg none", unsigned(t, goodClaims()), "not signed with ES256"},
		{"HS256 keyed with the public key",
			hmacWithPublicKey(t, ks, goodClaims()), "not signed with ES256"},
		{"signed by another key",
			signWith(t, other, "k1", goodClaims(), "at+jwt"), "bad signature"},
		{"garbage", "not.a.token", "malformed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newVerifier(ks).Verify(t.Context(), tc.token, nil)
			if !errors.Is(err, auth.ErrInvalidToken) ||
				!strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want ErrInvalidToken with %q",
					err, tc.want)
			}
		})
	}
}

// end::refuse-test[]

func TestVerifyAccepts(t *testing.T) {
	ks := newKeyServer(t)
	c := goodClaims()
	c.Expiry = jwt.NewNumericDate(testNow.Add(-10 * time.Second)) // within the leeway
	info, err := newVerifier(ks).Verify(t.Context(), ks.sign(t, c, "at+jwt"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if info.UserID != "reader" || len(info.Scopes) != 1 || info.Scopes[0] != "issues:read" {
		t.Errorf("info = %+v", info)
	}
	_, err = newVerifier(ks).Verify(t.Context(), ks.sign(t, goodClaims(),
		"application/at+jwt"), nil)
	if err != nil {
		t.Errorf("application/at+jwt: %v", err)
	}
}

// TestVerifyConfig checks that a verifier with no issuer or resource
// fails, as a server error, instead of checking nothing: go-jose skips
// any expectation left empty.
func TestVerifyConfig(t *testing.T) {
	ks := newKeyServer(t)
	v := newVerifier(ks)
	v.Resource = ""
	_, err := v.Verify(t.Context(), ks.sign(t, goodClaims(), "at+jwt"), nil)
	if err == nil || errors.Is(err, auth.ErrInvalidToken) {
		t.Errorf("err = %v, want a configuration error", err)
	}
}

// tag::rotation-test[]

// TestKeyRotation checks that a token signed with a new key verifies
// after one fetch of the key set, and that a flood of tokens with
// unknown key IDs doesn't become a flood of fetches.
func TestKeyRotation(t *testing.T) {
	ks := newKeyServer(t)
	v := newVerifier(ks)
	now := testNow
	v.Now = func() time.Time { return now }
	if _, err := v.Verify(t.Context(), ks.sign(t, goodClaims(), "at+jwt"), nil); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	ks.rotate(t, "k2")
	if _, err := v.Verify(t.Context(), ks.sign(t, goodClaims(), "at+jwt"), nil); err != nil {
		t.Fatalf("after rotation: %v", err)
	}
	if n := ks.fetches.Load(); n != 2 {
		t.Errorf("%d fetches, want 2", n)
	}
	for i := range 50 {
		other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		tok := signWith(t, other, "made-up-"+string(rune('a'+i%26)), goodClaims(), "at+jwt")
		if _, err := v.Verify(t.Context(), tok, nil); !errors.Is(err, auth.ErrInvalidToken) {
			t.Fatalf("made-up key ID: err = %v", err)
		}
	}
	if n := ks.fetches.Load(); n != 2 {
		t.Errorf("%d fetches after the flood, want still 2", n)
	}
}

// end::rotation-test[]
