package jetkvm

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/modelcontextprotocol/go-sdk/auth"
)

const testResource = "https://kvm.example/mcp"

// fakeIdP is an authorization server that publishes metadata and a key set and
// can sign tokens, with the key it publishes or another.
type fakeIdP struct {
	*httptest.Server
	key        *rsa.PrivateKey
	hits       atomic.Int32 // metadata requests
	metadataAt string       // path serving the metadata
	issuerSays string       // issuer in the metadata, if not the server's URL
}

func newFakeIdP(t *testing.T, metadataAt string) *fakeIdP {
	t.Helper()
	idp := &fakeIdP{key: newKey(t), metadataAt: metadataAt}
	mux := http.NewServeMux()
	mux.HandleFunc(metadataAt, func(w http.ResponseWriter, _ *http.Request) {
		idp.hits.Add(1)
		issuer := idp.URL
		if idp.issuerSays != "" {
			issuer = idp.issuerSays
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": issuer, "jwks_uri": idp.URL + "/jwks"})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		set := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &idp.key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}}
		_ = json.NewEncoder(w).Encode(set)
	})
	idp.Server = httptest.NewServer(mux)
	t.Cleanup(idp.Close)
	return idp
}

func newKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// sign makes a JWT signed with key, claiming issuer and audience unless the
// extra claims override them.
func sign(t *testing.T, key *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key},
		(&jose.SignerOptions{}).WithType("at+jwt").WithHeader("kid", "k1"))
	if err != nil {
		t.Fatal(err)
	}
	token, err := jwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func (idp *fakeIdP) claims(overrides map[string]any) map[string]any {
	claims := map[string]any{
		"iss": idp.URL,
		"aud": testResource,
		"sub": "conall@example.com",
		"exp": time.Now().Add(time.Hour).Unix(),
		"iat": time.Now().Add(-time.Minute).Unix(),
	}
	for k, v := range overrides {
		if v == nil {
			delete(claims, k)
			continue
		}
		claims[k] = v
	}
	return claims
}

func (idp *fakeIdP) options() OAuthOptions {
	return OAuthOptions{Issuer: idp.URL, Resource: testResource}
}

func TestJWTVerifier(t *testing.T) {
	idp := newFakeIdP(t, "/.well-known/openid-configuration")
	verify := idp.options().verifier()

	tests := []struct {
		name  string
		token func() string
		valid bool
	}{
		{"valid", func() string { return sign(t, idp.key, idp.claims(nil)) }, true},
		{"audience in a list", func() string {
			return sign(t, idp.key, idp.claims(map[string]any{"aud": []string{"other", testResource}}))
		}, true},
		{"signed by another key", func() string { return sign(t, newKey(t), idp.claims(nil)) }, false},
		{"expired", func() string {
			return sign(t, idp.key, idp.claims(map[string]any{"exp": time.Now().Add(-time.Hour).Unix()}))
		}, false},
		{"no expiry", func() string { return sign(t, idp.key, idp.claims(map[string]any{"exp": nil})) }, false},
		{"wrong audience", func() string {
			return sign(t, idp.key, idp.claims(map[string]any{"aud": "https://other.example/mcp"}))
		}, false},
		{"no audience", func() string { return sign(t, idp.key, idp.claims(map[string]any{"aud": nil})) }, false},
		{"wrong issuer", func() string {
			return sign(t, idp.key, idp.claims(map[string]any{"iss": "https://evil.example"}))
		}, false},
		{"opaque token", func() string { return "not-a-jwt" }, false},
		{"alg none", func() string {
			header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
			payload, _ := json.Marshal(idp.claims(nil))
			return header + "." + base64.RawURLEncoding.EncodeToString(payload) + "."
		}, false},
		{"HS256 keyed with the public key", func() string {
			// The classic algorithm-confusion attack: the public key, which
			// anyone can fetch, used as an HMAC secret.
			secret := []byte(idp.key.PublicKey.N.String())
			signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.HS256, Key: secret}, nil)
			if err != nil {
				t.Fatal(err)
			}
			token, err := jwt.Signed(signer).Claims(idp.claims(nil)).Serialize()
			if err != nil {
				t.Fatal(err)
			}
			return token
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info, err := verify(t.Context(), tt.token(), nil)
			if tt.valid {
				if err != nil || info == nil {
					t.Fatalf("verify = %v, %v", info, err)
				}
				return
			}
			if !errors.Is(err, auth.ErrInvalidToken) {
				t.Fatalf("err = %v, want ErrInvalidToken", err)
			}
		})
	}

	t.Run("discovery happens once", func(t *testing.T) {
		if got := idp.hits.Load(); got != 1 {
			t.Fatalf("metadata fetched %d times, want 1", got)
		}
	})

	t.Run("expiry and scopes come from the token", func(t *testing.T) {
		exp := time.Now().Add(time.Hour).Unix()
		info, err := verify(t.Context(), sign(t, idp.key, idp.claims(map[string]any{
			"exp": exp, "scope": "kvm:read kvm:write", "scp": []string{"extra"},
		})), nil)
		if err != nil {
			t.Fatal(err)
		}
		if info.Expiration.Unix() != exp || len(info.Scopes) != 3 || info.Scopes[1] != "kvm:write" || info.Scopes[2] != "extra" {
			t.Fatalf("unexpected token info: %+v", info)
		}
	})
}

func TestJWTVerifierConfiguration(t *testing.T) {
	t.Run("RFC 8414 metadata is found when OpenID Connect Discovery is not served", func(t *testing.T) {
		idp := newFakeIdP(t, "/.well-known/oauth-authorization-server")
		if _, err := idp.options().verifier()(t.Context(), sign(t, idp.key, idp.claims(nil)), nil); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("an audience list replaces the resource", func(t *testing.T) {
		idp := newFakeIdP(t, "/.well-known/openid-configuration")
		o := idp.options()
		o.Audiences = []string{"access-app-aud-tag"}
		verify := o.verifier()
		if _, err := verify(t.Context(), sign(t, idp.key, idp.claims(map[string]any{"aud": []string{"access-app-aud-tag"}})), nil); err != nil {
			t.Fatalf("the configured audience was refused: %v", err)
		}
		if _, err := verify(t.Context(), sign(t, idp.key, idp.claims(nil)), nil); !errors.Is(err, auth.ErrInvalidToken) {
			t.Fatalf("the resource alone was accepted: %v", err)
		}
	})

	t.Run("a token issuer differing from the advertised one", func(t *testing.T) {
		idp := newFakeIdP(t, "/.well-known/openid-configuration")
		o := idp.options()
		o.TokenIssuer = "https://team.example"
		if _, err := o.verifier()(t.Context(), sign(t, idp.key, idp.claims(map[string]any{"iss": "https://team.example"})), nil); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a JWKS URL skips discovery", func(t *testing.T) {
		idp := newFakeIdP(t, "/.well-known/openid-configuration")
		o := idp.options()
		o.JWKSURL = idp.URL + "/jwks"
		if _, err := o.verifier()(t.Context(), sign(t, idp.key, idp.claims(nil)), nil); err != nil {
			t.Fatal(err)
		}
		if got := idp.hits.Load(); got != 0 {
			t.Fatalf("metadata fetched %d times, want 0", got)
		}
	})

	t.Run("metadata for another issuer is refused", func(t *testing.T) {
		idp := newFakeIdP(t, "/.well-known/openid-configuration")
		idp.issuerSays = "https://elsewhere.example"
		_, err := idp.options().verifier()(t.Context(), sign(t, idp.key, idp.claims(nil)), nil)
		if !errors.Is(err, errCannotVerify) {
			t.Fatalf("err = %v, want errCannotVerify", err)
		}
	})

	t.Run("an unreachable server is not a bad token, and is not asked again at once", func(t *testing.T) {
		idp := newFakeIdP(t, "/.well-known/openid-configuration")
		o := idp.options()
		idp.Close()
		verify := o.verifier()
		for range 3 {
			if _, err := verify(t.Context(), sign(t, idp.key, idp.claims(nil)), nil); !errors.Is(err, errCannotVerify) {
				t.Fatalf("err = %v, want errCannotVerify", err)
			}
		}
	})

	t.Run("introspection is used when its endpoint is set", func(t *testing.T) {
		idp := introspectionServer(t, `{"active":true}`)
		o := OAuthOptions{Issuer: "https://idp.example", Resource: testResource, IntrospectionURL: idp.URL, ClientID: "client", ClientSecret: "s3cret"}
		if _, err := o.verifier()(t.Context(), "good-token", nil); err != nil {
			t.Fatal(err)
		}
	})
}

func TestOAuthOptionsValidate(t *testing.T) {
	base := OAuthOptions{Issuer: "https://idp.example", Resource: testResource}
	with := func(f func(*OAuthOptions)) OAuthOptions {
		o := base
		f(&o)
		return o
	}
	tests := []struct {
		name string
		o    OAuthOptions
		bad  bool
	}{
		{"issuer and resource are enough", base, false},
		{"no issuer", with(func(o *OAuthOptions) { o.Issuer = "" }), true},
		{"no resource", with(func(o *OAuthOptions) { o.Resource = "" }), true},
		{"http issuer", with(func(o *OAuthOptions) { o.Issuer = "http://idp.example" }), true},
		{"http resource", with(func(o *OAuthOptions) { o.Resource = "http://kvm.example/mcp" }), true},
		{"http loopback issuer", with(func(o *OAuthOptions) { o.Issuer = "http://127.0.0.1:9000" }), false},
		{"http JWKS URL", with(func(o *OAuthOptions) { o.JWKSURL = "http://idp.example/jwks" }), true},
		{"relative JWKS URL", with(func(o *OAuthOptions) { o.JWKSURL = "/jwks" }), true},
		{"http introspection URL", with(func(o *OAuthOptions) { o.IntrospectionURL = "http://idp.example/i" }), true},
		{"introspection and JWKS together", with(func(o *OAuthOptions) {
			o.IntrospectionURL = "https://idp.example/i"
			o.JWKSURL = "https://idp.example/jwks"
		}), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := HTTPOptions{Addr: ":8080", Auth: AuthOAuth2, OAuth: tt.o}.Validate()
			if (err != nil) != tt.bad {
				t.Fatalf("Validate() = %v, want an error: %v", err, tt.bad)
			}
			if err != nil && strings.TrimSpace(err.Error()) == "" {
				t.Fatal("empty error")
			}
		})
	}
}
