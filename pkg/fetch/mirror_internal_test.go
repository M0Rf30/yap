// SPDX-FileCopyrightText: 2021-2026 Gianluca Boiano
// SPDX-License-Identifier: GPL-3.0-only

package fetch

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMirrorURL(t *testing.T) {
	const base = "https://mirror.test/repos/raw"

	tests := []struct{ name, mirror, uri, want string }{
		{"no mirror", "", "https://nginx.org/a.tar.gz", ""},
		{"https", base, "https://nginx.org/download/a.tar.gz", base + "/nginx.org/download/a.tar.gz"},
		{"http and trailing slash", base + "/", "http://nginx.org/a.tar.gz", base + "/nginx.org/a.tar.gz"},
		{"escaped path", base, "https://nginx.org/a%2Bb.tar.gz", base + "/nginx.org/a%2Bb.tar.gz"},
		{"ftp", base, "ftp://nginx.org/a.tar.gz", ""},
		{"credentials", base, "https://user:pw@nginx.org/a.tar.gz", ""},
		{"query", base, "https://nginx.org/get?f=a.tar.gz", ""},
		{"mirror with credentials", "https://user:pw@mirror.test", "https://nginx.org/a.tar.gz", ""},
		{"mirror with query", "https://mirror.test/?token=pw", "https://nginx.org/a.tar.gz", ""},
		{"mirror without scheme", "mirror.test/raw", "https://nginx.org/a.tar.gz", ""},
		{"unparsable mirror", "https://us%er:pw@mirror.test", "https://nginx.org/a.tar.gz", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(MirrorEnv, tt.mirror)

			if got := mirrorURL(tt.uri); got != tt.want {
				t.Errorf("mirrorURL(%q) = %q, want %q", tt.uri, got, tt.want)
			}
		})
	}
}

// serve starts a server and returns its URL and the Authorization headers seen.
func serve(t *testing.T, handler http.HandlerFunc) (base string, auth *[]string) {
	t.Helper()

	auth = &[]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*auth = append(*auth, r.Header.Get("Authorization"))

		handler(w, r)
	}))
	t.Cleanup(server.Close)

	return server.URL, auth
}

// mirrorOpts returns options that let File use the mirror and accept its file.
func mirrorOpts() Options {
	opts := fastOpts(0)
	opts.Verify = func(string) error { return nil }

	return opts
}

func fetchString(t *testing.T, uri string) string {
	t.Helper()

	destination := filepath.Join(t.TempDir(), "out.txt")
	if err := File(context.Background(), destination, uri, mirrorOpts()); err != nil {
		t.Fatalf("File failed: %v", err)
	}

	data, err := os.ReadFile(destination) //nolint:gosec
	if err != nil {
		t.Fatalf("read destination: %v", err)
	}

	return string(data)
}

func TestFileUsesMirror(t *testing.T) {
	origin, originAuth := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("origin"))
	})
	want := "/raw/" + strings.TrimPrefix(origin, "http://") + "/a.txt"
	mirror, mirrorSeen := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != want {
			t.Errorf("mirror path = %q, want %q", r.URL.Path, want)
		}

		_, _ = w.Write([]byte("mirror"))
	})

	t.Setenv(MirrorEnv, mirror+"/raw")
	t.Setenv(MirrorTokenEnv, "secret")

	if got := fetchString(t, origin+"/a.txt"); got != "mirror" {
		t.Errorf("content = %q, want mirror", got)
	}

	if len(*originAuth) != 0 {
		t.Errorf("origin was contacted %d times", len(*originAuth))
	}

	if len(*mirrorSeen) != 1 || (*mirrorSeen)[0] != "Bearer secret" {
		t.Errorf("mirror Authorization = %q", *mirrorSeen)
	}
}

// The origin serves the file when the mirror does not, and never sees the token.
func TestFileFallsBackToOrigin(t *testing.T) {
	origin, originAuth := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("origin"))
	})
	mirror, _ := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	t.Setenv(MirrorEnv, mirror)
	t.Setenv(MirrorTokenEnv, "secret")

	if got := fetchString(t, origin+"/a.txt"); got != "origin" {
		t.Errorf("content = %q, want origin", got)
	}

	if len(*originAuth) != 1 || (*originAuth)[0] != "" {
		t.Errorf("origin Authorization = %q", *originAuth)
	}
}

// A file the caller rejects is dropped and fetched from the origin instead.
func TestFileFallsBackWhenVerifyRejectsMirrorFile(t *testing.T) {
	origin, _ := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("origin"))
	})
	mirror, _ := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<html>login</html>"))
	})

	t.Setenv(MirrorEnv, mirror)

	destination := filepath.Join(t.TempDir(), "out.txt")
	opts := fastOpts(0)
	opts.Verify = func(path string) error {
		if path == destination {
			t.Error("unverified mirror file was written to the destination")
		}

		return errors.New("checksum mismatch")
	}

	if err := File(context.Background(), destination, origin+"/a.txt", opts); err != nil {
		t.Fatalf("File failed: %v", err)
	}

	data, err := os.ReadFile(destination) //nolint:gosec
	if err != nil || string(data) != "origin" {
		t.Errorf("content = %q, %v, want origin", data, err)
	}

	left, err := filepath.Glob(destination + ".*")
	if err != nil || len(left) != 0 {
		t.Errorf("left over files: %v, %v", left, err)
	}
}

// A partial download from the origin survives a mirror that lacks the file.
func TestFileResumesOriginAfterMirrorFails(t *testing.T) {
	var resumedFrom string

	origin, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		resumedFrom = r.Header.Get("Range")

		w.Header().Set("ETag", `"v1"`)
		http.ServeContent(w, r, "a.txt", time.Time{}, strings.NewReader("origin"))
	})
	mirror, _ := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	t.Setenv(MirrorEnv, mirror)

	destination := filepath.Join(t.TempDir(), "out.txt")
	for name, content := range map[string]string{
		destination + ".part":      "ori",
		destination + ".part.meta": `{"etag":"\"v1\""}`,
	} {
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := File(context.Background(), destination, origin+"/a.txt", mirrorOpts()); err != nil {
		t.Fatalf("File failed: %v", err)
	}

	data, err := os.ReadFile(destination) //nolint:gosec
	if err != nil || string(data) != "origin" {
		t.Errorf("content = %q, %v, want origin", data, err)
	}

	if resumedFrom != "bytes=3-" {
		t.Errorf("origin Range = %q, want bytes=3-", resumedFrom)
	}
}

func TestFileFallsBackWhenMirrorDoesNotAnswer(t *testing.T) {
	old := mirrorHeaderTimeout
	mirrorHeaderTimeout = 50 * time.Millisecond

	t.Cleanup(func() { mirrorHeaderTimeout = old })

	origin, _ := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("origin"))
	})
	mirror, _ := serve(t, func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			t.Error("mirror request was not abandoned")
		}
	})

	t.Setenv(MirrorEnv, mirror)

	if got := fetchString(t, origin+"/a.txt"); got != "origin" {
		t.Errorf("content = %q, want origin", got)
	}
}

// A mirror that stops in the middle of a file is retried, then given up on.
func TestFileFallsBackWhenMirrorStalls(t *testing.T) {
	old := mirrorStallTimeout
	mirrorStallTimeout = 50 * time.Millisecond

	t.Cleanup(func() { mirrorStallTimeout = old })

	origin, _ := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("origin"))
	})
	mirror, seen := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("mir"))
		_ = http.NewResponseController(w).Flush()

		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			t.Error("stalled transfer was not abandoned")
		}
	})

	t.Setenv(MirrorEnv, mirror)

	destination := filepath.Join(t.TempDir(), "out.txt")
	opts := mirrorOpts()
	opts.MaxRetries = 1

	if err := File(context.Background(), destination, origin+"/a.txt", opts); err != nil {
		t.Fatalf("File failed: %v", err)
	}

	data, err := os.ReadFile(destination) //nolint:gosec
	if err != nil || string(data) != "origin" {
		t.Errorf("content = %q, %v, want origin", data, err)
	}

	if len(*seen) != 2 {
		t.Errorf("mirror was tried %d times, want 2", len(*seen))
	}
}

// A slow transfer that keeps delivering data is not a stall.
func TestFileKeepsSlowMirror(t *testing.T) {
	old := mirrorStallTimeout
	mirrorStallTimeout = 500 * time.Millisecond

	t.Cleanup(func() { mirrorStallTimeout = old })

	mirror, _ := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		for range 8 {
			_, _ = w.Write([]byte("x"))
			_ = http.NewResponseController(w).Flush()

			time.Sleep(100 * time.Millisecond)
		}
	})

	t.Setenv(MirrorEnv, mirror)

	if got := fetchString(t, "https://nginx.org/a.txt"); got != "xxxxxxxx" {
		t.Errorf("content = %q, want the mirror's file", got)
	}
}

func TestMirrorTokenNotSentOnRedirect(t *testing.T) {
	other, otherAuth := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("elsewhere"))
	})
	mirror, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other+"/b.txt", http.StatusFound)
	})

	t.Setenv(MirrorEnv, mirror)
	t.Setenv(MirrorTokenEnv, "secret")

	if got := fetchString(t, "https://nginx.org/a.txt"); got != "elsewhere" {
		t.Errorf("content = %q, want elsewhere", got)
	}

	if len(*otherAuth) != 1 || (*otherAuth)[0] != "" {
		t.Errorf("redirect target Authorization = %q", *otherAuth)
	}
}
