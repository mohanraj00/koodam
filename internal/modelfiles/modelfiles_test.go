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

package modelfiles

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// fixture is a file server with two files and a client with the public key of the server.
type fixture struct {
	srv    *httptest.Server
	client Client
	dir    string
	small  []byte
	old    []byte
	now    time.Time
}

func digestOf(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{dir: t.TempDir(), small: []byte("small model weights"), old: []byte("old model weights"), now: t0}
	if err := os.Mkdir(filepath.Join(f.dir, "sha256"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, b := range [][]byte{f.small, f.old} {
		if err := os.WriteFile(filepath.Join(f.dir, "sha256", digestOf(b)[7:]), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	retire := t0.Add(time.Hour)
	reg := fmt.Sprintf(`[
	 {"model":"small-local","version":"local/small-2","namespaces":["team-a"],
	  "download":{"digest":%q,"size":%d,"format":"gguf","license":"Apache-2.0"}},
	 {"model":"old-local","version":"local/old-1","retireAfter":%q,
	  "download":{"digest":%q,"size":%d,"format":"gguf","license":"MIT"}},
	 {"model":"remote","version":"provider/remote-1"}]`,
		digestOf(f.small), len(f.small), retire.Format(time.RFC3339), digestOf(f.old), len(f.old))
	entries, err := LoadRegistry([]byte(reg))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("LoadRegistry gave %d entries, want the 2 with a download key", len(entries))
	}
	root, err := os.OpenRoot(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	now := func() time.Time { return f.now }
	h, err := NewServer(Config{Entries: entries, Key: key, Root: root, Validity: 24 * time.Hour, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	f.srv = httptest.NewServer(h)
	t.Cleanup(f.srv.Close)
	f.client = Client{HTTP: f.srv.Client(), PublicKey: pub, Now: now}
	return f
}

func wantReason(t *testing.T, err error, reason string) {
	t.Helper()
	var ce *CheckError
	if !errors.As(err, &ce) || ce.Reason != reason {
		t.Fatalf("error = %v, want the reason %s", err, reason)
	}
}

// fetch gets the manifest of team-a and the file of the model into a directory with an old file.
func (f *fixture) fetch(t *testing.T, model, base string) (string, error) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "model.gguf")
	if err := os.WriteFile(out, []byte("previous"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := f.client.Manifest(context.Background(), f.srv.URL, "team-a")
	if err != nil {
		return out, err
	}
	it, err := m.Find(model, f.now)
	if err != nil {
		return out, err
	}
	return out, f.client.Fetch(context.Background(), base, it, out)
}

// keepsOld fails if the fetch changed the old file or left a temporary file.
func keepsOld(t *testing.T, out string) {
	t.Helper()
	if b, _ := os.ReadFile(out); string(b) != "previous" {
		t.Fatalf("the old file changed to %q", b)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(out), ".*part-*")); len(left) != 0 {
		t.Fatalf("temporary files stay: %v", left)
	}
}

func TestValidManifest(t *testing.T) {
	f := newFixture(t)
	m, err := f.client.Manifest(context.Background(), f.srv.URL, "team-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Items) != 2 || m.Items[0].Model != "old-local" || m.Items[1].Model != "small-local" {
		t.Fatalf("items = %+v", m.Items)
	}
	// The manifest expires at the first retireAfter, before the validity of 24h.
	if !m.Expires.Equal(t0.Add(time.Hour)) || !m.Issued.Equal(t0) {
		t.Fatalf("issued %s, expires %s", m.Issued, m.Expires)
	}
	out, err := f.fetch(t, "small-local", f.srv.URL+FilesPath)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(out); !bytes.Equal(b, f.small) {
		t.Fatalf("the file is %q", b)
	}
}

// The namespaces key applies: a different namespace gets no small-local item.
func TestManifestNamespaces(t *testing.T) {
	f := newFixture(t)
	m, err := f.client.Manifest(context.Background(), f.srv.URL, "team-b")
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.Find("small-local", f.now)
	wantReason(t, err, ReasonModelNotFound)
	if _, err := m.Find("old-local", f.now); err != nil {
		t.Fatal(err)
	}
}

func TestWrongSignature(t *testing.T) {
	f := newFixture(t)
	other, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f.client.PublicKey = other
	out, err := f.fetch(t, "small-local", f.srv.URL+FilesPath)
	wantReason(t, err, ReasonSignatureInvalid)
	keepsOld(t, out)

	// A changed payload with the old signature also fails.
	resp, err := http.Get(f.srv.URL + "/v1/namespaces/team-a/manifest")
	if err != nil {
		t.Fatal(err)
	}
	var s Signed
	err = json.NewDecoder(resp.Body).Decode(&s)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	s.Payload = bytes.Replace(s.Payload, []byte("team-a"), []byte("team-b"), 1)
	data, _ := json.Marshal(s)
	_, err = Verify(f.client.PublicKey, data, "team-b", f.now)
	wantReason(t, err, ReasonSignatureInvalid)
}

// A mirror serves a changed byte: the client keeps its old file.
func TestChangedFile(t *testing.T) {
	f := newFixture(t)
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		b := bytes.Clone(f.small)
		b[0] ^= 1
		_, _ = w.Write(b)
	}))
	defer mirror.Close()
	out, err := f.fetch(t, "small-local", mirror.URL)
	wantReason(t, err, ReasonDigestMismatch)
	keepsOld(t, out)
}

func TestWrongSize(t *testing.T) {
	f := newFixture(t)
	for name, body := range map[string][]byte{"short": f.small[1:], "long": append(bytes.Clone(f.small), 'x')} {
		t.Run(name, func(t *testing.T) {
			mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(body)
			}))
			defer mirror.Close()
			out, err := f.fetch(t, "small-local", mirror.URL)
			wantReason(t, err, ReasonSizeMismatch)
			keepsOld(t, out)
		})
	}
	// The server does not serve a file that has a different size on disk.
	if err := os.WriteFile(filepath.Join(f.dir, "sha256", digestOf(f.small)[7:]), f.small[1:], 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := f.fetch(t, "small-local", f.srv.URL+FilesPath)
	wantReason(t, err, ReasonDownloadFailed)
	keepsOld(t, out)
}

// A retired item leaves the manifest and the file route. An old manifest expires at the
// retirement, so a replay of it fails.
func TestRetiredItem(t *testing.T) {
	f := newFixture(t)
	resp, err := http.Get(f.srv.URL + "/v1/namespaces/team-a/manifest")
	if err != nil {
		t.Fatal(err)
	}
	before, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	f.now = t0.Add(time.Hour)
	out, err := f.fetch(t, "old-local", f.srv.URL+FilesPath)
	wantReason(t, err, ReasonModelNotFound)
	keepsOld(t, out)
	resp, err = http.Get(f.srv.URL + FilesPath + "/sha256/" + digestOf(f.old)[7:])
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("the file route gave %d for a retired item, want 404", resp.StatusCode)
	}
	_, err = Verify(f.client.PublicKey, before, "team-a", f.now)
	wantReason(t, err, ReasonManifestExpired)
	if _, err := f.fetch(t, "small-local", f.srv.URL+FilesPath); err != nil {
		t.Fatal(err)
	}
}

func TestManifestChecks(t *testing.T) {
	f := newFixture(t)
	resp, err := http.Get(f.srv.URL + "/v1/namespaces/team-a/manifest")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	_, err = Verify(f.client.PublicKey, data, "team-b", t0)
	wantReason(t, err, ReasonNamespaceMismatch)
	_, err = Verify(f.client.PublicKey, data, "team-a", t0.Add(-time.Hour))
	wantReason(t, err, ReasonManifestInvalid)
	_, err = Verify(f.client.PublicKey, []byte("{"), "team-a", t0)
	wantReason(t, err, ReasonManifestInvalid)
	_, err = f.client.Manifest(context.Background(), f.srv.URL, "Team_A")
	wantReason(t, err, ReasonDownloadFailed)
}

func TestFileRoute(t *testing.T) {
	f := newFixture(t)
	for path, want := range map[string]int{
		FilesPath + "/sha256/" + digestOf(f.small)[7:]:                  http.StatusOK,
		FilesPath + "/sha256/" + strings.Repeat("0", 64):                http.StatusNotFound,
		FilesPath + "/sha256/..%2f..%2fetc%2fpasswd":                    http.StatusNotFound,
		FilesPath + "/sha256/" + strings.ToUpper(digestOf(f.small)[7:]): http.StatusNotFound,
		"/v1/namespaces/team-a/manifest":                                http.StatusOK,
		"/healthz":                                                      http.StatusOK,
	} {
		resp, err := http.Get(f.srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s: status %d, want %d", path, resp.StatusCode, want)
		}
	}
	// A missing file is not ready.
	if err := os.Remove(filepath.Join(f.dir, "sha256", digestOf(f.old)[7:])); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(f.srv.URL + FilesPath + "/sha256/" + digestOf(f.old)[7:])
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("a missing file gave %d, want 503", resp.StatusCode)
	}
}

func TestLoadRegistryRefusals(t *testing.T) {
	const good = `"download":{"digest":"sha256:` + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" +
		`","size":5,"format":"gguf","license":"Apache-2.0"}`
	cases := map[string]string{
		"digest":   strings.Replace(good, "sha256:0", "sha512:0", 1),
		"short":    strings.Replace(good, "0123456789abcdef\",", "\",", 1),
		"size":     strings.Replace(good, `"size":5`, `"size":0`, 1),
		"large":    strings.Replace(good, `"size":5`, `"size":9007199254740992`, 1),
		"format":   strings.Replace(good, `"gguf"`, `"GGUF"`, 1),
		"license":  strings.Replace(good, `"Apache-2.0"`, `""`, 1),
		"unknown":  strings.Replace(good, `"size":5`, `"size":5,"url":"x"`, 1),
		"noformat": strings.Replace(good, `,"format":"gguf"`, ``, 1),
	}
	if _, err := LoadRegistry([]byte(`[{"model":"m","version":"v",` + good + `}]`)); err != nil {
		t.Fatal(err)
	}
	for name, d := range cases {
		if _, err := LoadRegistry([]byte(`[{"model":"m","version":"v",` + d + `}]`)); err == nil {
			t.Errorf("%s: LoadRegistry accepted %s", name, d)
		}
	}
}

func TestNewServerRefusals(t *testing.T) {
	_, key, _ := ed25519.GenerateKey(nil)
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	for name, c := range map[string]Config{
		"key":      {Root: root, Validity: time.Hour},
		"root":     {Key: key, Validity: time.Hour},
		"zero":     {Key: key, Root: root},
		"too long": {Key: key, Root: root, Validity: 721 * time.Hour},
	} {
		if _, err := NewServer(c); err == nil {
			t.Errorf("%s: NewServer accepted the config", name)
		}
	}
}

// An error of a request or a read has no password, user name or token of the address.
func TestErrorsHaveNoSecret(t *testing.T) {
	f := newFixture(t)
	noSecret := func(name string, err error) {
		t.Helper()
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: error = %v, want an error with no secret", name, err)
		}
	}
	it := Item{Model: "m", Version: "v", Digest: digestOf(f.small), Size: int64(len(f.small)), Format: "gguf",
		License: "MIT"}
	out := filepath.Join(t.TempDir(), "model.gguf")
	ctx := context.Background()

	// The request fails: no server listens on the address.
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	down := strings.Replace(closed.URL, "http://", "http://user:secret@", 1) + "/files?token=secret"
	_, err := f.client.Manifest(ctx, down, "team-a")
	noSecret("manifest request", err)
	noSecret("file request", f.client.Fetch(ctx, down, it, out))

	// The read fails: the server closes the connection before the end of the body.
	short := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "1000")
		_, _ = w.Write([]byte("short"))
	}))
	defer short.Close()
	cut := strings.Replace(short.URL, "http://", "http://user:secret@", 1) + "/files?token=secret"
	_, err = f.client.Manifest(ctx, cut, "team-a")
	noSecret("manifest read", err)
	err = f.client.Fetch(ctx, cut, it, out)
	wantReason(t, err, ReasonDownloadFailed)
	noSecret("file read", err)
}

func TestJoinURL(t *testing.T) {
	for base, want := range map[string]string{
		"https://files.example":                     "https://files.example/v1/files/sha256/ab",
		"https://files.example/":                    "https://files.example/v1/files/sha256/ab",
		"https://files.example/mirror/?token=a%2Fb": "https://files.example/mirror/v1/files/sha256/ab?token=a%2Fb",
		"https://u:p@files.example/m?token=t#frag":  "https://u:p@files.example/m/v1/files/sha256/ab?token=t",
	} {
		got, err := JoinURL(base, FilesPath, "sha256", "ab")
		if err != nil || got != want {
			t.Errorf("JoinURL(%q) = %q, %v, want %q", base, got, err, want)
		}
	}
	_, err := JoinURL("https://user:secret@files.example/\x7f?token=secret", "manifest")
	wantReason(t, err, ReasonDownloadFailed)
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("error = %v, want an error with no secret", err)
	}
}

// tokenGate serves h only to a request with the query token=t-1, as an address that uses a query
// for authentication does.
func tokenGate(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("token") != "t-1" {
			http.Error(w, "no token", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// The client keeps the query of the server address and of the file address.
func TestAddressQuery(t *testing.T) {
	f := newFixture(t)
	gate := httptest.NewServer(tokenGate(f.srv.Config.Handler))
	defer gate.Close()
	ctx := context.Background()
	m, err := f.client.Manifest(ctx, gate.URL+"/?token=t-1", "team-a")
	if err != nil {
		t.Fatal(err)
	}
	it, err := m.Find("small-local", f.now)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "model.gguf")
	if err := f.client.Fetch(ctx, gate.URL+FilesPath+"?token=t-1", it, out); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(out); !bytes.Equal(b, f.small) {
		t.Fatalf("the file is %q", b)
	}
	_, err = f.client.Manifest(ctx, gate.URL, "team-a")
	wantReason(t, err, ReasonDownloadFailed)
}
