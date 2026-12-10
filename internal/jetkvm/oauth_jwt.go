package jetkvm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/modelcontextprotocol/go-sdk/auth"
)

// signingAlgs are the JWT signature algorithms accepted. "none" and the HMAC
// family are never accepted: a public key must not double as a shared secret.
var signingAlgs = []string{"RS256", "PS256", "ES256"}

// metadataLimit caps what is read from a discovery or JWKS response.
const metadataLimit = 1 << 20

// retryAfterFailure is how long a failed discovery is remembered, so an
// unreachable authorization server is not asked again for every request.
const retryAfterFailure = 5 * time.Second

// acceptedAudiences returns the audiences a token may name: --oauth-audience if set,
// else the resource URL. A JWT that names none of them is rejected.
func (o OAuthOptions) acceptedAudiences() []string {
	if len(o.Audiences) > 0 {
		return o.Audiences
	}
	return []string{o.Resource}
}

// jwtVerifier validates access tokens that are signed JWTs (RFC 9068), against
// the authorization server's published keys. Signatures, expiry, issuer and
// algorithms are checked by go-oidc; the audience is checked here, since a
// token may carry several and the server accepts several.
func (o OAuthOptions) jwtVerifier() auth.TokenVerifier {
	keys := &keySource{o: o, client: &http.Client{Timeout: 5 * time.Second}}
	return func(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		verifier, err := keys.verifier(ctx)
		if err != nil {
			slog.Warn("OAuth server discovery failed", "error", err)
			return nil, errCannotVerify
		}
		jwt, err := verifier.Verify(ctx, token)
		if err != nil {
			// go-oidc says what did not match (issuer, expiry, algorithm), never the token
			slog.Info("token rejected", "error", err)
			return nil, auth.ErrInvalidToken
		}
		if !anyOf(jwt.Audience, o.acceptedAudiences()) {
			slog.Info("token rejected: audience", "got", jwt.Audience, "want", o.acceptedAudiences())
			return nil, auth.ErrInvalidToken
		}
		var claims struct {
			Scope string          `json:"scope"`
			Scp   json.RawMessage `json:"scp"`
		}
		if err := jwt.Claims(&claims); err != nil {
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{
			Scopes:     append(strings.Fields(claims.Scope), scpScopes(claims.Scp)...),
			Expiration: jwt.Expiry,
		}, nil
	}
}

// keySource finds the authorization server's signing keys on first use and
// remembers them. Discovery is lazy so the server can start while the
// authorization server is unreachable; keys themselves are fetched, cached and
// rotated by go-oidc.
type keySource struct {
	o      OAuthOptions
	client *http.Client

	mu       sync.Mutex
	cached   *oidc.IDTokenVerifier
	failedAt time.Time
	failure  error
}

func (k *keySource) verifier(ctx context.Context) (*oidc.IDTokenVerifier, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.cached != nil {
		return k.cached, nil
	}
	if k.failure != nil && time.Since(k.failedAt) < retryAfterFailure {
		return nil, k.failure
	}
	jwksURL := k.o.JWKSURL
	if jwksURL == "" {
		var err error
		if jwksURL, err = discoverJWKS(ctx, k.client, k.o.Issuer); err != nil {
			k.failure, k.failedAt = err, time.Now()
			return nil, err
		}
	}
	issuer := k.o.TokenIssuer
	if issuer == "" {
		issuer = k.o.Issuer
	}
	// The key set outlives this request, so it must not use the request's
	// context, only the HTTP client.
	keySet := oidc.NewRemoteKeySet(oidc.ClientContext(context.Background(), k.client), jwksURL)
	k.cached = oidc.NewVerifier(issuer, keySet, &oidc.Config{
		SkipClientIDCheck:    true, // the audience is checked by the caller
		SupportedSigningAlgs: signingAlgs,
	})
	k.failure = nil
	return k.cached, nil
}

// discoverJWKS reads the authorization server's metadata, from OpenID Connect
// Discovery or from RFC 8414, and returns its jwks_uri. The metadata must name
// the issuer it was fetched for, so a server cannot vouch for another's keys.
func discoverJWKS(ctx context.Context, client *http.Client, issuer string) (string, error) {
	var errs []error
	for _, metadataURL := range metadataURLs(issuer) {
		jwks, err := fetchJWKSURI(ctx, client, metadataURL, issuer)
		if err == nil {
			return jwks, nil
		}
		errs = append(errs, err)
	}
	return "", fmt.Errorf("no usable authorization server metadata for %s: %w", issuer, errors.Join(errs...))
}

// metadataURLs lists where an issuer's metadata may be: OpenID Connect
// Discovery appends to the issuer, RFC 8414 inserts the well-known segment
// between host and path.
func metadataURLs(issuer string) []string {
	trimmed := strings.TrimSuffix(issuer, "/")
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil
	}
	return []string{
		trimmed + "/.well-known/openid-configuration",
		u.Scheme + "://" + u.Host + "/.well-known/oauth-authorization-server" + u.Path,
	}
}

func fetchJWKSURI(ctx context.Context, client *http.Client, metadataURL, issuer string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: HTTP %d", metadataURL, resp.StatusCode)
	}
	var md struct {
		Issuer  string `json:"issuer"`
		JWKSURI string `json:"jwks_uri"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, metadataLimit)).Decode(&md); err != nil {
		return "", fmt.Errorf("%s: %w", metadataURL, err)
	}
	if strings.TrimSuffix(md.Issuer, "/") != strings.TrimSuffix(issuer, "/") {
		return "", fmt.Errorf("%s: metadata is for issuer %q, not %q", metadataURL, md.Issuer, issuer)
	}
	if err := checkURL(md.JWKSURI); err != nil {
		return "", fmt.Errorf("%s: jwks_uri: %w", metadataURL, err)
	}
	return md.JWKSURI, nil
}

// checkURL requires an absolute https URL. Plain http is only for a loopback
// host, where nothing crosses a network.
func checkURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%q is not an absolute URL", raw)
	}
	if u.Scheme == "https" || (u.Scheme == "http" && isLoopbackHost(u.Hostname())) {
		return nil
	}
	return fmt.Errorf("%q must use https", raw)
}

// scpScopes reads the "scp" claim, which is a string or a list depending on the
// authorization server.
func scpScopes(raw json.RawMessage) []string {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return strings.Fields(one)
	}
	var many []string
	_ = json.Unmarshal(raw, &many)
	return many
}

func anyOf(have, want []string) bool {
	for _, w := range want {
		if contains(have, w) {
			return true
		}
	}
	return false
}
