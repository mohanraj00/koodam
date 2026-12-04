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
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Schema is the schema name of a manifest.
const Schema = "koodam.dev/model-manifest/v1"

// clockSkew is the time that the issue time of a manifest can be after the clock of the client.
const clockSkew = 5 * time.Minute

// The typed reasons of a client check that fails.
const (
	ReasonDownloadFailed    = "download_failed"
	ReasonManifestInvalid   = "manifest_invalid"
	ReasonSignatureInvalid  = "signature_invalid"
	ReasonManifestExpired   = "manifest_expired"
	ReasonNamespaceMismatch = "namespace_mismatch"
	ReasonModelNotFound     = "model_not_found"
	ReasonSizeMismatch      = "size_mismatch"
	ReasonDigestMismatch    = "digest_mismatch"
)

// CheckError is a client check that fails. Reason is one of the Reason constants.
type CheckError struct {
	Reason  string
	Message string
}

func (e *CheckError) Error() string { return e.Reason + ": " + e.Message }

func checkError(reason, format string, a ...any) error {
	return &CheckError{Reason: reason, Message: fmt.Sprintf(format, a...)}
}

// Item is one downloadable file of a manifest.
type Item struct {
	Model       string     `json:"model"`
	Version     string     `json:"version"`
	Digest      string     `json:"digest"`
	Size        int64      `json:"size"`
	Format      string     `json:"format"`
	License     string     `json:"license"`
	RetireAfter *time.Time `json:"retireAfter,omitempty"`
}

// Manifest is the list of the files that keys in one namespace can use.
type Manifest struct {
	Schema    string    `json:"schema"`
	Namespace string    `json:"namespace"`
	Issued    time.Time `json:"issued"`
	// Expires is the end of the validity. It is not after the first retireAfter of the items.
	Expires time.Time `json:"expires"`
	Items   []Item    `json:"items"`
}

// Signed is a manifest and its Ed25519 signature. Payload has the exact signed bytes.
type Signed struct {
	Payload   []byte `json:"payload"`
	Signature []byte `json:"signature"`
}

// Build gives the manifest of the namespace at the time now: each item that is permitted in the
// namespace and not retired. The manifest expires after validity, or at the first retireAfter of
// its items if that is earlier.
func Build(entries []Entry, namespace string, now time.Time, validity time.Duration) Manifest {
	issued := now.UTC().Truncate(time.Second)
	m := Manifest{Schema: Schema, Namespace: namespace, Issued: issued, Expires: issued.Add(validity), Items: []Item{}}
	for _, e := range entries {
		if e.Download == nil || !e.permits(namespace, now) {
			continue
		}
		var retire *time.Time
		if e.RetireAfter != nil {
			t := e.RetireAfter.UTC()
			retire = &t
			if t.Before(m.Expires) {
				m.Expires = t
			}
		}
		m.Items = append(m.Items, Item{
			Model: e.Model, Version: e.Version, Digest: e.Download.Digest, Size: e.Download.Size,
			Format: e.Download.Format, License: e.Download.License, RetireAfter: retire,
		})
	}
	slices.SortFunc(m.Items, func(a, b Item) int { return strings.Compare(a.Model, b.Model) })
	return m
}

// Sign gives the signed manifest.
func Sign(key ed25519.PrivateKey, m Manifest) (Signed, error) {
	payload, err := json.Marshal(m)
	if err != nil {
		return Signed{}, err
	}
	return Signed{Payload: payload, Signature: ed25519.Sign(key, payload)}, nil
}

// Verify checks the signature of the signed manifest with the public key, then its schema, its
// namespace and its validity at the time now. It gives back the manifest, or a *CheckError.
func Verify(pub ed25519.PublicKey, data []byte, namespace string, now time.Time) (Manifest, error) {
	var s Signed
	if err := strictDecode(data, &s); err != nil {
		return Manifest{}, checkError(ReasonManifestInvalid, "the signed manifest is not valid JSON")
	}
	if len(pub) != ed25519.PublicKeySize || !ed25519.Verify(pub, s.Payload, s.Signature) {
		return Manifest{}, checkError(ReasonSignatureInvalid, "the manifest signature is not valid for the public key")
	}
	var m Manifest
	if err := strictDecode(s.Payload, &m); err != nil || m.Schema != Schema {
		return Manifest{}, checkError(ReasonManifestInvalid, "the manifest is not a %s manifest", Schema)
	}
	for _, it := range m.Items {
		d := Download{Digest: it.Digest, Size: it.Size, Format: it.Format, License: it.License}
		if it.Model == "" || d.Valid() != nil {
			return Manifest{}, checkError(ReasonManifestInvalid, "the manifest has an item that is not valid")
		}
	}
	switch {
	case m.Namespace != namespace:
		return Manifest{}, checkError(ReasonNamespaceMismatch,
			"the manifest is for the namespace %q, not %q", m.Namespace, namespace)
	case m.Issued.After(now.Add(clockSkew)):
		return Manifest{}, checkError(ReasonManifestInvalid, "the manifest issue time is in the future")
	case !now.Before(m.Expires):
		return Manifest{}, checkError(ReasonManifestExpired,
			"the manifest expired at %s", m.Expires.UTC().Format(time.RFC3339))
	}
	return m, nil
}

// Find gives the item of the model, if the manifest has it and the model is not retired at the
// time now. If not, it gives a *CheckError with ReasonModelNotFound.
func (m Manifest) Find(model string, now time.Time) (Item, error) {
	for _, it := range m.Items {
		if it.Model == model && (it.RetireAfter == nil || now.Before(*it.RetireAfter)) {
			return it, nil
		}
	}
	return Item{}, checkError(ReasonModelNotFound, "the manifest has no file for the model %q", model)
}

func strictDecode(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("extra data after the JSON value")
	}
	return nil
}
