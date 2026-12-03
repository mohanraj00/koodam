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
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"regexp"
	"time"
)

// FilesPath is the path prefix of the file route. A file is at FilesPath + "/sha256/<hex digest>".
const FilesPath = "/v1/files"

// maxValidity is the longest validity of a manifest.
const maxValidity = 30 * 24 * time.Hour

var hexPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Config is the configuration of the file server.
type Config struct {
	// Entries are the registry items with a download key (LoadRegistry).
	Entries []Entry
	// Key signs each manifest.
	Key ed25519.PrivateKey
	// Root has each file at sha256/<hex digest>.
	Root *os.Root
	// Validity is the longest time that a manifest stays valid.
	Validity time.Duration
	// Now gives the time. If it is nil, the server uses time.Now.
	Now func() time.Time
}

type server struct {
	Config
	byDigest map[string][]Entry
}

// NewServer gives the handler of the manifest route, the file route and the health route. The
// routes have no caller check (docs/model-registry.md).
func NewServer(c Config) (http.Handler, error) {
	switch {
	case len(c.Key) != ed25519.PrivateKeySize:
		return nil, errors.New("an Ed25519 signing key is necessary")
	case c.Root == nil:
		return nil, errors.New("a files directory is necessary")
	case c.Validity <= 0 || c.Validity > maxValidity:
		return nil, errors.New("the manifest validity must be more than 0 and at most 720h")
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	s := &server{Config: c, byDigest: map[string][]Entry{}}
	for _, e := range c.Entries {
		if e.Download == nil {
			continue
		}
		s.byDigest[e.Download.hex()] = append(s.byDigest[e.Download.hex()], e)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/namespaces/{namespace}/manifest", s.manifest)
	mux.HandleFunc("GET "+FilesPath+"/sha256/{digest}", s.file)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	return mux, nil
}

func (s *server) manifest(w http.ResponseWriter, r *http.Request) {
	ns := r.PathValue("namespace")
	if !namespacePattern.MatchString(ns) {
		writeReason(w, http.StatusBadRequest, "namespace_invalid")
		return
	}
	signed, err := Sign(s.Key, Build(s.Entries, ns, s.Now(), s.Validity))
	if err != nil {
		writeReason(w, http.StatusInternalServerError, "manifest_failed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(signed)
}

// file serves a file only if an item with its digest is not retired. Each namespace can get the
// file of an item that is permitted in a namespace: the route has no caller identity.
func (s *server) file(w http.ResponseWriter, r *http.Request) {
	hex := r.PathValue("digest")
	if !hexPattern.MatchString(hex) {
		writeReason(w, http.StatusNotFound, "not_found")
		return
	}
	now := s.Now()
	var item *Download
	for _, e := range s.byDigest[hex] {
		if e.RetireAfter == nil || now.Before(*e.RetireAfter) {
			item = e.Download
			break
		}
	}
	if item == nil {
		writeReason(w, http.StatusNotFound, "not_found")
		return
	}
	f, err := s.Root.Open("sha256/" + hex)
	if err != nil {
		writeReason(w, http.StatusServiceUnavailable, "file_not_ready")
		return
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != item.Size {
		writeReason(w, http.StatusServiceUnavailable, "file_not_ready")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("ETag", `"`+item.Digest+`"`)
	// A cache must check each time, because a retired item leaves the route.
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, "", time.Time{}, f)
}

func writeReason(w http.ResponseWriter, status int, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"reason": reason})
}
