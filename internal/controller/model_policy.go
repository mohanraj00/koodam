/*
Copyright 2026.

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

package controller

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// The condition reasons of a model refusal (docs/gateway.md).
const (
	reasonModelNotPermitted = "ModelNotPermitted"
	reasonModelRetired      = "ModelRetired"
)

// ModelEntry is one model of the registry that the chart renders (docs/model-registry.md).
type ModelEntry struct {
	Model   string `json:"model"`
	Version string `json:"version"`
	// Namespaces are the namespaces that can use the model. No list means each namespace.
	Namespaces []string `json:"namespaces,omitempty"`
	// RetireAfter is the time from which no key can use the model.
	RetireAfter *time.Time `json:"retireAfter,omitempty"`
}

// ModelPolicy is the model registry of the install. A nil ModelPolicy permits each model. A model
// that is not in the registry is permitted in each namespace.
type ModelPolicy struct {
	entries map[string]ModelEntry
	mu      sync.Mutex
	// sent has the models that the controller last sent to each narrowed key, by key hash. It is
	// in memory only, so after a restart the controller sends the list one more time.
	sent map[string]string
}

// LoadModelPolicy reads the registry file of the chart: a JSON list of ModelEntry.
func LoadModelPolicy(data []byte) (*ModelPolicy, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var list []ModelEntry
	if err := dec.Decode(&list); err != nil {
		return nil, fmt.Errorf("the model registry is not valid: %w", err)
	}
	p := &ModelPolicy{entries: map[string]ModelEntry{}, sent: map[string]string{}}
	for _, e := range list {
		switch {
		case e.Model == "" || e.Version == "":
			return nil, errors.New("the model registry has an entry with no model or no version")
		case e.Namespaces != nil && len(e.Namespaces) == 0:
			return nil, fmt.Errorf("the model registry entry %q has an empty namespaces list", e.Model)
		}
		if _, ok := p.entries[e.Model]; ok {
			return nil, fmt.Errorf("the model registry has the model %q more than one time", e.Model)
		}
		p.entries[e.Model] = e
	}
	return p, nil
}

// Check gives the models of the list that a key in the namespace can use at the time now, in
// the order of the list. If a model is refused, reason and message tell why for the first
// refused model. A model that is not permitted in the namespace gets ModelNotPermitted before a
// retired model gets ModelRetired.
func (p *ModelPolicy) Check(namespace string, models []string, now time.Time) (
	permitted []string, reason, message string) {
	if p == nil {
		return models, "", ""
	}
	var notPermitted, retired string
	for _, m := range models {
		e, ok := p.entries[m]
		switch {
		case ok && e.Namespaces != nil && !slices.Contains(e.Namespaces, namespace):
			if notPermitted == "" {
				notPermitted = m
			}
		case ok && e.RetireAfter != nil && !now.Before(*e.RetireAfter):
			if retired == "" {
				retired = fmt.Sprintf("The model %q is retired since %s.", m, e.RetireAfter.UTC().Format(time.RFC3339))
			}
		default:
			permitted = append(permitted, m)
		}
	}
	switch {
	case notPermitted != "":
		return permitted, reasonModelNotPermitted,
			fmt.Sprintf("The model %q is not permitted in the namespace %q.", notPermitted, namespace)
	case retired != "":
		return permitted, reasonModelRetired, retired
	}
	return permitted, "", ""
}

// untilRetire gives the time until the next retirement of a model of the list, or 0 if no model
// of the list retires after now.
func (p *ModelPolicy) untilRetire(models []string, now time.Time) time.Duration {
	if p == nil {
		return 0
	}
	var next time.Duration
	for _, m := range models {
		if e, ok := p.entries[m]; ok && e.RetireAfter != nil && now.Before(*e.RetireAfter) {
			if d := e.RetireAfter.Sub(now); next == 0 || d < next {
				next = d
			}
		}
	}
	return next
}

// mustSend is true if the key with this hash must get the permitted models. It is false if the
// list has each model of the key, or if the controller sent this list already.
func (p *ModelPolicy) mustSend(hash string, models, permitted []string) bool {
	if p == nil || len(permitted) == len(models) {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sent[hash] != strings.Join(permitted, "\n")
}

// setSent records that the key with this hash got the permitted models.
func (p *ModelPolicy) setSent(hash string, permitted []string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent[hash] = strings.Join(permitted, "\n")
}

// sooner gives the shorter of 2 requeue times. A time of 0 is no requeue.
func sooner(a, b time.Duration) time.Duration {
	if a == 0 || (b > 0 && b < a) {
		return b
	}
	return a
}

// modelRefusal is the error of an object that the registry refuses a key for.
type modelRefusal struct{ reason, message string }

func (e modelRefusal) Error() string { return e.message }
