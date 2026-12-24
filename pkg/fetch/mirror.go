// SPDX-FileCopyrightText: 2021-2026 Gianluca Boiano
// SPDX-License-Identifier: GPL-3.0-only

package fetch

import (
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	// MirrorEnv names the environment variable holding the base URL of a
	// source mirror. https://host/path is tried at <mirror>/host/path first.
	MirrorEnv = "YAP_SOURCE_MIRROR"
	// MirrorTokenEnv names the environment variable holding the bearer token
	// sent to the mirror, and only to the mirror.
	MirrorTokenEnv = "YAP_SOURCE_MIRROR_TOKEN" //nolint:gosec // variable name, not a credential
)

// MirrorEnviron returns the mirror settings present in the environment, for
// passing on to a build container.
func MirrorEnviron() map[string]string {
	env := map[string]string{}

	for _, name := range []string{MirrorEnv, MirrorTokenEnv} {
		if value := os.Getenv(name); value != "" {
			env[name] = value
		}
	}

	return env
}

// mirrorURL returns the address of uri on the configured mirror, or "" when
// there is no mirror or uri cannot be mirrored: other schemes, URLs carrying
// credentials, and URLs with a query, which a path-based mirror cannot key.
func mirrorURL(uri string) string {
	base := strings.TrimRight(strings.TrimSpace(os.Getenv(MirrorEnv)), "/")
	if base == "" {
		return ""
	}

	u, err := url.Parse(uri)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") ||
		u.Host == "" || u.User != nil || u.RawQuery != "" {
		return ""
	}

	return base + "/" + u.Host + u.EscapedPath()
}

// mirrorDialTimeout bounds one connection attempt to the mirror.
const mirrorDialTimeout = 10 * time.Second

// mirrorHeaderTimeout bounds the wait for the mirror's response headers. It
// leaves room for a mirror that first fetches the file itself.
var mirrorHeaderTimeout = 30 * time.Second

// limitMirrorWait shortens the connection and header timeouts of client, so an
// unresponsive mirror does not hold up the original URL for minutes. The retry
// budget stays: the mirror may hold the only copy left of a file.
func limitMirrorWait(client *http.Client) {
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		return
	}

	transport.DialContext = (&net.Dialer{Timeout: mirrorDialTimeout}).DialContext
	transport.ResponseHeaderTimeout = mirrorHeaderTimeout
}

// mirrorAuth adds the mirror token to requests for the mirror's own origin, so
// a redirect to another host never receives it.
type mirrorAuth struct {
	next   http.RoundTripper
	origin *url.URL
	token  string
}

// RoundTrip implements http.RoundTripper.
func (m mirrorAuth) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme == m.origin.Scheme && req.URL.Host == m.origin.Host {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer "+m.token)
	}

	return m.next.RoundTrip(req)
}

// authorizeMirror makes client send the configured token to the mirror.
func authorizeMirror(client *http.Client, mirror string) {
	token := strings.TrimSpace(os.Getenv(MirrorTokenEnv))

	origin, err := url.Parse(mirror)
	if token == "" || err != nil {
		return
	}

	client.Transport = mirrorAuth{next: client.Transport, origin: origin, token: token}
}
