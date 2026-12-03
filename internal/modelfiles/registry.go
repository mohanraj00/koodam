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

// Package modelfiles serves the downloadable model files of the model registry by digest, and a
// signed manifest of these files for each namespace (docs/model-registry.md). It also has the
// client checks: the manifest signature, the file size and the file digest.
package modelfiles

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"
)

// maxSize is the largest file size that the registry accepts. It is the largest integer that a
// JSON number keeps with no loss in a float64, because Helm reads a number of the values as one.
const maxSize = 1<<53 - 1

var (
	digestPattern    = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	formatPattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)
	licensePattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.+-]{0,63}$`)
	namespacePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
)

// Download is the downloadable file of a registry item.
type Download struct {
	// Digest is the SHA-256 digest of the file, as "sha256:" and 64 lowercase hex digits.
	Digest string `json:"digest"`
	// Size is the size of the file in bytes.
	Size int64 `json:"size"`
	// Format is the runtime format of the file, for example "gguf".
	Format string `json:"format"`
	// License is the SPDX identifier of the license of the file, for example "Apache-2.0".
	License string `json:"license"`
}

// Valid gives an error if a key of the download is missing or not valid.
func (d Download) Valid() error {
	switch {
	case !digestPattern.MatchString(d.Digest):
		return errors.New("download.digest must be sha256: and 64 lowercase hex digits")
	case d.Size <= 0 || d.Size > maxSize:
		return fmt.Errorf("download.size must be an integer from 1 to %d", int64(maxSize))
	case !formatPattern.MatchString(d.Format):
		return errors.New("download.format must be 1 to 32 lowercase letters, digits, '.', '_' or '-'")
	case !licensePattern.MatchString(d.License):
		return errors.New("download.license must be an SPDX license identifier")
	}
	return nil
}

// hex gives the hex digits of the digest.
func (d Download) hex() string { return d.Digest[len("sha256:"):] }

// Entry is one item of the registry file that the chart renders. The controller reads the same
// file (internal/controller.ModelEntry).
type Entry struct {
	Model       string     `json:"model"`
	Version     string     `json:"version"`
	Namespaces  []string   `json:"namespaces,omitempty"`
	RetireAfter *time.Time `json:"retireAfter,omitempty"`
	Download    *Download  `json:"download,omitempty"`
}

// permits is true if a key in the namespace can use the model at the time now.
func (e Entry) permits(namespace string, now time.Time) bool {
	return (e.Namespaces == nil || slices.Contains(e.Namespaces, namespace)) &&
		(e.RetireAfter == nil || now.Before(*e.RetireAfter))
}

// LoadRegistry reads the registry file and gives back its items with a download key.
func LoadRegistry(data []byte) ([]Entry, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var list []Entry
	if err := dec.Decode(&list); err != nil {
		return nil, fmt.Errorf("the model registry is not valid: %w", err)
	}
	var out []Entry
	seen := map[string]bool{}
	for _, e := range list {
		switch {
		case e.Model == "" || e.Version == "":
			return nil, errors.New("the model registry has an entry with no model or no version")
		case seen[e.Model]:
			return nil, fmt.Errorf("the model registry has the model %q more than one time", e.Model)
		case e.Namespaces != nil && len(e.Namespaces) == 0:
			return nil, fmt.Errorf("the model registry entry %q has an empty namespaces list", e.Model)
		}
		seen[e.Model] = true
		if e.Download == nil {
			continue
		}
		if err := e.Download.Valid(); err != nil {
			return nil, fmt.Errorf("the model registry entry %q: %w", e.Model, err)
		}
		out = append(out, e)
	}
	return out, nil
}
