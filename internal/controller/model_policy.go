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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mohanraj00/koodam/internal/gateway"
	"github.com/mohanraj00/koodam/internal/modelfiles"
)

// The condition reasons of a model refusal (docs/gateway.md).
const (
	reasonModelNotPermitted = "ModelNotPermitted"
	reasonModelRetired      = "ModelRetired"
)

// retireDue is the requeue time of a models list that has a model at or after its retirement
// time. The next reconcile then removes the model from the key.
const retireDue = time.Second

// errNoKeyModels is the error of a gateway key with no model list. The gateway reads an empty list
// as each model, and koodam makes no such key.
var errNoKeyModels = errors.New("the gateway key has no model list")

// ModelEntry is one model of the registry that the chart renders (docs/model-registry.md).
type ModelEntry struct {
	Model   string `json:"model"`
	Version string `json:"version"`
	// Namespaces are the namespaces that can use the model. No list means each namespace.
	Namespaces []string `json:"namespaces,omitempty"`
	// RetireAfter is the time from which no key can use the model.
	RetireAfter *time.Time `json:"retireAfter,omitempty"`
	// Download is the downloadable file of the model. The controller only checks it. The model
	// file server serves it.
	Download *modelfiles.Download `json:"download,omitempty"`
}

// ModelPolicy is the model registry of the install. A nil ModelPolicy permits each model. A model
// that is not in the registry is permitted in each namespace.
type ModelPolicy struct {
	entries map[string]ModelEntry
	mu      sync.Mutex
	// sent has the models that the controller last sent to each narrowed key, by key hash. It is
	// in memory only, so after a restart the controller sends the list one more time.
	sent map[string]string
	// keys has the models of each key, by key hash, as the controller read them from the gateway or
	// set them. It is in memory only. A namespace user can change the annotations of a key Secret,
	// but not this map.
	keys map[string][]string
}

// LoadModelPolicy reads the registry file of the chart: a JSON list of ModelEntry.
func LoadModelPolicy(data []byte) (*ModelPolicy, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var list []ModelEntry
	if err := dec.Decode(&list); err != nil {
		return nil, fmt.Errorf("the model registry is not valid: %w", err)
	}
	p := &ModelPolicy{entries: map[string]ModelEntry{}, sent: map[string]string{}, keys: map[string][]string{}}
	for _, e := range list {
		switch {
		case e.Model == "" || e.Version == "":
			return nil, errors.New("the model registry has an entry with no model or no version")
		case e.Namespaces != nil && len(e.Namespaces) == 0:
			return nil, fmt.Errorf("the model registry entry %q has an empty namespaces list", e.Model)
		}
		if e.Download != nil {
			if err := e.Download.Valid(); err != nil {
				return nil, fmt.Errorf("the model registry entry %q: %w", e.Model, err)
			}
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
// of the list retires after now. If a model of the list is retired at now, the key still has a
// retired model, and untilRetire gives retireDue. Thus a model that retires between two clock
// reads gives no zero timer.
func (p *ModelPolicy) untilRetire(models []string, now time.Time) time.Duration {
	if p == nil {
		return 0
	}
	var next time.Duration
	for _, m := range models {
		e, ok := p.entries[m]
		if !ok || e.RetireAfter == nil {
			continue
		}
		if !now.Before(*e.RetireAfter) {
			return retireDue
		}
		if d := e.RetireAfter.Sub(now); next == 0 || d < next {
			next = d
		}
	}
	return next
}

// keyModels gives the models of the gateway key with this hash and this value. It uses the list
// in memory, or else it reads the gateway. It does not use the annotation of the key Secret,
// because a namespace user can change it.
func (p *ModelPolicy) keyModels(ctx context.Context, gw gateway.Gateway, hash, key string) ([]string, error) {
	if models, ok := p.knownKeyModels(hash); ok {
		return models, nil
	}
	models, err := gw.KeyModels(ctx, key)
	if err != nil {
		return nil, err
	}
	if len(models) == 0 || slices.Contains(models, "") {
		return nil, errNoKeyModels
	}
	p.setKeyModels(hash, models)
	return models, nil
}

// setKeyModels records that the key with this hash has the models.
func (p *ModelPolicy) setKeyModels(hash string, models []string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.keys[hash] = slices.Clone(models)
}

// knownKeyModels gives the models of the key with this hash, if the controller read or set them.
func (p *ModelPolicy) knownKeyModels(hash string) ([]string, bool) {
	if p == nil {
		return nil, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	models, ok := p.keys[hash]
	return slices.Clone(models), ok
}

// forgetKey removes the key with this hash from memory, after its revoke or after a gateway call
// that did not complete.
func (p *ModelPolicy) forgetKey(hash string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.keys, hash)
	delete(p.sent, hash)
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
