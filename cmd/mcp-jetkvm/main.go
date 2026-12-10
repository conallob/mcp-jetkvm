package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"strings"

	"github.com/conallob/mcp-jetkvm/internal/jetkvm"
)

// version is set at release time: -ldflags "-X main.version=1.2.3".
var version = "dev"

func main() {
	if err := run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr, jetkvm.RunServer); err != nil {
		log.Fatal(err)
	}
}

// run parses the command line and either prints the version or serves.
func run(args []string, getenv func(string) string, stdout, stderr io.Writer, serve func(jetkvm.Options) error) error {
	opts, showVersion, err := parseOptions(args, getenv, stderr)
	if err == flag.ErrHelp {
		return nil
	}
	if err != nil {
		return err
	}
	if showVersion {
		_, err := fmt.Fprintln(stdout, version)
		return err
	}
	opts.Version = version
	return serve(opts)
}

// parseOptions reads the command line. Secrets come from the environment
// (through getenv) rather than flags, so they stay out of process listings.
func parseOptions(args []string, getenv func(string) string, output io.Writer) (opts jetkvm.Options, showVersion bool, err error) {
	fs := flag.NewFlagSet("mcp-jetkvm", flag.ContinueOnError)
	fs.SetOutput(output)
	var (
		showVer          = fs.Bool("version", false, "print the version and exit")
		addr             = fs.String("http", "", "serve MCP over HTTP on this address (e.g. 127.0.0.1:8080) at /mcp, instead of stdio")
		auth             = fs.String("auth", "none", "HTTP authentication: none (loopback only), bearer or oauth2")
		issuer           = fs.String("oauth-issuer", "", "oauth2: authorization server URL, advertised to clients; its metadata says where the signing keys are")
		resource         = fs.String("oauth-resource", "", "oauth2: this server's public MCP URL, e.g. https://host/mcp")
		audience         = fs.String("oauth-audience", "", "oauth2: space-separated values a token's aud may be, one is enough (default: --oauth-resource); Cloudflare Access: the application's AUD tag")
		tokenIssuer      = fs.String("oauth-token-issuer", "", "oauth2: the iss that tokens carry, if not --oauth-issuer")
		jwksURL          = fs.String("oauth-jwks-url", "", "oauth2: where the signing keys are, to skip discovery")
		introspectionURL = fs.String("oauth-introspection-url", "", "oauth2: check opaque tokens at this introspection endpoint, instead of verifying JWTs")
		clientID         = fs.String("oauth-client-id", "", "oauth2: client ID for the introspection endpoint")
		scopes           = fs.String("oauth-scope", "", "oauth2: space-separated scopes every token must have")
	)
	fs.Usage = func() {
		fs.PrintDefaults()
		_, _ = fmt.Fprintln(output, "secrets are read from the environment: JETKVM_MCP_BEARER_TOKEN (--auth bearer), JETKVM_MCP_OAUTH_CLIENT_SECRET (--auth oauth2)")
	}
	if err := fs.Parse(args); err != nil {
		return jetkvm.Options{}, false, err
	}
	if *showVer {
		return jetkvm.Options{}, true, nil
	}

	if *addr != "" {
		opts.HTTP = &jetkvm.HTTPOptions{
			Addr:        *addr,
			Auth:        jetkvm.AuthMode(*auth),
			BearerToken: getenv("JETKVM_MCP_BEARER_TOKEN"),
			OAuth: jetkvm.OAuthOptions{
				Issuer:           *issuer,
				Resource:         *resource,
				Audiences:        fields(*audience),
				TokenIssuer:      *tokenIssuer,
				JWKSURL:          *jwksURL,
				IntrospectionURL: *introspectionURL,
				ClientID:         *clientID,
				ClientSecret:     getenv("JETKVM_MCP_OAUTH_CLIENT_SECRET"),
				Scopes:           fields(*scopes),
			},
		}
	}
	return opts, false, nil
}

// fields splits a space-separated flag value; an unset flag is nil, not empty.
func fields(value string) []string {
	if f := strings.Fields(value); len(f) > 0 {
		return f
	}
	return nil
}
