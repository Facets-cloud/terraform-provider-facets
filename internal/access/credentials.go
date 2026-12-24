package access

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var credentialsFile = "/files/facets-access/credentials.json"

type Config struct {
	url, username, token types.String
	once                 sync.Once
	api                  *client
	err                  error
}

func NewConfig(raw, username, token types.String) *Config {
	return &Config{url: raw, username: username, token: token}
}

func configure(data any, diagnostics *diag.Diagnostics) *client {
	if data == nil {
		return nil
	}
	provider, ok := data.(interface{ AccessConfig() *Config })
	if !ok || provider.AccessConfig() == nil {
		missingConfiguration(diagnostics)
		return nil
	}
	config := provider.AccessConfig()
	config.once.Do(func() { config.api, config.err = config.newClient() })
	if config.err != nil {
		diagnostics.AddError("Access provider configuration required", config.err.Error())
	}
	return config.api
}

func (c *Config) newClient() (*client, error) {
	endpoint := httpsOrigin(c.url.ValueString())
	user, secret := c.username.ValueString(), c.token.ValueString()
	if endpoint == nil || strings.TrimSpace(user) == "" || strings.Contains(user, ":") {
		return nil, errors.New("set control_plane_url to an HTTPS origin and supply a known control_plane_username")
	}
	if c.token.IsNull() {
		var err error
		secret, err = readCredentialToken(endpoint, user)
		if err != nil {
			return nil, err
		}
	} else if c.token.IsUnknown() || strings.TrimSpace(secret) == "" {
		return nil, errors.New("supply a known, nonempty control_plane_token or omit it to use the mounted credential file")
	}
	return &client{
		base: "https://" + endpoint.Host, user: user, token: secret,
		http: &http.Client{
			Timeout:       15 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func httpsOrigin(raw string) *url.URL {
	endpoint, err := url.Parse(raw)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil ||
		endpoint.RawQuery != "" || endpoint.ForceQuery || strings.Contains(raw, "#") ||
		(endpoint.Path != "" && endpoint.Path != "/") || endpoint.RawPath != "" {
		return nil
	}
	return endpoint
}

func httpsPort(endpoint *url.URL) string {
	if port := endpoint.Port(); port != "" {
		return port
	}
	return "443"
}

func sameHostname(first, second string) bool {
	// DNS case folding is ASCII. IPv6 zone names are case-sensitive.
	nonASCIIOrZone := func(r rune) bool { return r > 127 || r == '%' }
	return first == second ||
		(strings.IndexFunc(first, nonASCIIOrZone) < 0 && strings.IndexFunc(second, nonASCIIOrZone) < 0 &&
			strings.EqualFold(first, second))
}

func readCredentialToken(endpoint *url.URL, username string) (string, error) {
	fail := func(problem string) (string, error) {
		return "", fmt.Errorf("%s: %s", credentialsFile, problem)
	}
	raw, err := os.ReadFile(credentialsFile)
	if os.IsNotExist(err) {
		return fail("file is missing")
	}
	if err != nil {
		return fail("file could not be read")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	open, err := decoder.Token()
	if err != nil || open != json.Delim('{') {
		return fail("invalid JSON object")
	}
	fields := map[string]string{}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return fail("invalid JSON object")
		}
		name, ok := key.(string)
		if !ok || (name != "url" && name != "username" && name != "token") {
			return fail("unexpected field in credential file")
		}
		if _, exists := fields[name]; exists {
			return fail("duplicate field in credential file")
		}
		var value string
		if err := decoder.Decode(&value); err != nil {
			return fail("invalid JSON in credential file; fields must be strings")
		}
		fields[name] = value
	}
	if _, err := decoder.Token(); err != nil || decoder.Decode(new(any)) != io.EOF {
		return fail("invalid JSON object")
	}
	for _, name := range []string{"url", "username", "token"} {
		if strings.TrimSpace(fields[name]) == "" {
			return fail(name + " is missing or empty")
		}
	}
	origin := httpsOrigin(fields["url"])
	if origin == nil {
		return fail("url must be an HTTPS origin")
	}
	if !sameHostname(origin.Hostname(), endpoint.Hostname()) || httpsPort(origin) != httpsPort(endpoint) {
		return fail("url does not match control_plane_url")
	}
	if fields["username"] != username {
		return fail("username does not match control_plane_username")
	}
	return fields["token"], nil
}
