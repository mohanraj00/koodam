/*
Copyright 2026 Mohan Raj.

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

package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mohanraj00/koodam/internal/modelfiles"
)

const mirrorFlag = "--mirror"

// modelServer starts a model file server with one file for the namespace of the tests. It gives
// back the server URL, the path of a PEM file with the public key and the file bytes.
func modelServer(t *testing.T) (string, string, []byte) {
	t.Helper()
	return modelServerWith(t, func(h http.Handler) http.Handler { return h })
}

// modelServerWith is modelServer, with wrap around the handler of the server.
func modelServerWith(t *testing.T, wrap func(http.Handler) http.Handler) (string, string, []byte) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	body := []byte("small model weights")
	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])
	if err := os.MkdirAll(filepath.Join(dir, "files", "sha256"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "files", "sha256", digest), body, 0o600); err != nil {
		t.Fatal(err)
	}
	entries, err := modelfiles.LoadRegistry(fmt.Appendf(nil, `[{"model":"small-local","version":"local/small-1",`+
		`"download":{"digest":"sha256:%s","size":%d,"format":"gguf","license":"MIT"}}]`, digest, len(body)))
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(filepath.Join(dir, "files"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	h, err := modelfiles.NewServer(modelfiles.Config{Entries: entries, Key: key, Root: root, Validity: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(wrap(h))
	t.Cleanup(srv.Close)
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(dir, "public.pem")
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return srv.URL, keyFile, body
}

func TestModelFetch(t *testing.T) {
	server, keyFile, body := modelServer(t)
	out := filepath.Join(t.TempDir(), "small.gguf")
	got, err := run(t, nil, "model", "fetch", "small-local", "-n", testNS, "--server", server+"/",
		"--public-key", keyFile, "--out", out)
	if err != nil {
		t.Fatalf("fetch failed: %v\n%s", err, got)
	}
	if b, _ := os.ReadFile(out); string(b) != string(body) || !strings.Contains(got, "gguf, license MIT") {
		t.Fatalf("the file is %q, the output is %q", b, got)
	}

	// A mirror with a changed byte gives digest_mismatch, and the old file stays.
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("smalL model weights"))
	}))
	defer mirror.Close()
	_, err = run(t, nil, "model", "fetch", "small-local", "-n", testNS, "--server", server,
		mirrorFlag, mirror.URL, "--public-key", keyFile, "--out", out)
	if err == nil || !strings.HasPrefix(err.Error(), "digest_mismatch: ") {
		t.Fatalf("error = %v, want digest_mismatch", err)
	}
	if b, _ := os.ReadFile(out); string(b) != string(body) {
		t.Fatalf("the old file changed to %q", b)
	}
}

// An address that uses a query for authentication serves the manifest and the file, with --server
// only and with --mirror.
func TestModelFetchAddressQuery(t *testing.T) {
	server, keyFile, body := modelServerWith(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("token") != "t-1" {
				http.Error(w, "no token", http.StatusForbidden)
				return
			}
			h.ServeHTTP(w, r)
		})
	})
	for name, extra := range map[string][]string{
		"server": nil,
		"mirror": {mirrorFlag, server + modelfiles.FilesPath + "/?token=t-1"},
	} {
		out := filepath.Join(t.TempDir(), "small.gguf")
		args := append([]string{"model", "fetch", "small-local", "-n", testNS, "--server", server + "?token=t-1",
			"--public-key", keyFile, "--out", out}, extra...)
		if got, err := run(t, nil, args...); err != nil {
			t.Fatalf("%s: fetch failed: %v\n%s", name, err, got)
		}
		if b, _ := os.ReadFile(out); string(b) != string(body) {
			t.Fatalf("%s: the file is %q", name, b)
		}
	}
}

func TestModelFetchRefusals(t *testing.T) {
	const pk, sv, notHTTP = "--public-key", "--server", "--server is not an http"
	server, keyFile, _ := modelServer(t)
	out := filepath.Join(t.TempDir(), "small.gguf")
	other, _, _ := ed25519.GenerateKey(nil)
	der, _ := x509.MarshalPKIXPublicKey(other)
	otherFile := filepath.Join(t.TempDir(), "other.pem")
	if err := os.WriteFile(otherFile, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	base := []string{"model", "fetch", "small-local", "--out", out}
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no namespace": {[]string{sv, server, pk, keyFile}, "the namespace is necessary"},
		"bad server":   {[]string{"-n", testNS, sv, "file:///etc", pk, keyFile}, notHTTP},
		"secret server": {[]string{"-n", testNS, sv, "ftp://user:secret@files.example/?token=secret", pk, keyFile},
			notHTTP},
		"no host": {[]string{"-n", testNS, sv, "https://user:secret@", pk, keyFile}, notHTTP},
		"secret mirror": {[]string{"-n", testNS, sv, server, mirrorFlag, "file://user:secret@x/?token=secret", pk,
			keyFile}, "--mirror is not an http"},
		"mirror down": {[]string{"-n", testNS, sv, server, mirrorFlag, "http://user:secret@127.0.0.1:1/?token=secret",
			pk, keyFile}, "download_failed: "},
		"no key file":     {[]string{"-n", testNS, sv, server, pk, out}, "--public-key is not readable"},
		"wrong signature": {[]string{"-n", testNS, sv, server, pk, otherFile}, "signature_invalid: "},
		"unknown model":   {[]string{"-n", testNS, sv, server, pk, keyFile}, "model_not_found: "},
	} {
		args := append(append([]string{}, base...), tc.args...)
		if name == "unknown model" {
			args[2] = "other"
		}
		if _, err := run(t, nil, args...); err == nil || !strings.Contains(err.Error(), tc.want) ||
			strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: error = %v, want %q with no secret", name, err, tc.want)
		}
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("a refused fetch wrote the file: %v", err)
	}
}
