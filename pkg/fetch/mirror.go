// SPDX-FileCopyrightText: 2021-2026 Gianluca Boiano
// SPDX-License-Identifier: GPL-3.0-only

package fetch

import (
	"context"
	stderrors "errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/M0Rf30/yap/v2/pkg/errors"
	"github.com/M0Rf30/yap/v2/pkg/i18n"
	"github.com/M0Rf30/yap/v2/pkg/logger"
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
//
// A mirror base that carries credentials or a query is refused, because the
// address is logged. The warning leaves the value out for the same reason.
func mirrorURL(uri string) string {
	base := strings.TrimRight(strings.TrimSpace(os.Getenv(MirrorEnv)), "/")
	if base == "" {
		return ""
	}

	m, err := url.Parse(base)
	if err != nil || (m.Scheme != "http" && m.Scheme != "https") ||
		m.Host == "" || m.User != nil || m.RawQuery != "" {
		logger.Warn(i18n.T("logger.download.warn.invalid_mirror"))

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

// mirrorStallTimeout bounds how long the mirror may send no data in the middle
// of a file. It does not limit the whole transfer.
var mirrorStallTimeout = 30 * time.Second

// errMirrorStalled is a timeout, so the retry policy treats it as transient.
var errMirrorStalled = errors.Wrap(os.ErrDeadlineExceeded, errors.ErrTypeNetwork,
	"mirror stopped sending data")

// limitMirrorWait shortens the connection and header timeouts of client and
// aborts stalled transfers, so an unresponsive mirror does not hold up the
// original URL for minutes. The retry budget stays: the mirror may hold the
// only copy left of a file.
func limitMirrorWait(client *http.Client) {
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		return
	}

	transport.DialContext = (&net.Dialer{Timeout: mirrorDialTimeout}).DialContext
	transport.ResponseHeaderTimeout = mirrorHeaderTimeout
	client.Transport = stallGuard{next: transport, timeout: mirrorStallTimeout}
}

// stallGuard aborts a response whose body delivers nothing for timeout.
type stallGuard struct {
	next    http.RoundTripper
	timeout time.Duration
}

// RoundTrip implements http.RoundTripper.
func (g stallGuard) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())

	resp, err := g.next.RoundTrip(req.WithContext(ctx))
	if err != nil {
		cancel(nil)

		return nil, err
	}

	resp.Body = &stallBody{
		ReadCloser: resp.Body,
		ctx:        ctx,
		cancel:     cancel,
		timeout:    g.timeout,
		timer:      time.AfterFunc(g.timeout, func() { cancel(errMirrorStalled) }),
	}

	return resp, nil
}

// stallBody cancels its request when a single Read takes longer than timeout.
type stallBody struct {
	io.ReadCloser
	ctx     context.Context //nolint:containedctx // tells a stall from a caller's cancellation
	cancel  context.CancelCauseFunc
	timeout time.Duration
	timer   *time.Timer
}

// Read implements io.Reader.
func (b *stallBody) Read(p []byte) (int, error) {
	b.timer.Reset(b.timeout)

	n, err := b.ReadCloser.Read(p)

	b.timer.Stop()

	if err != nil && !stderrors.Is(err, io.EOF) && stderrors.Is(context.Cause(b.ctx), errMirrorStalled) {
		err = errMirrorStalled
	}

	return n, err
}

// Close implements io.Closer.
func (b *stallBody) Close() error {
	b.timer.Stop()
	b.cancel(nil)

	return b.ReadCloser.Close()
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
