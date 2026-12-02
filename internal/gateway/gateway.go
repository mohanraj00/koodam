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

// Package gateway issues and revokes model keys for agent runs, and reads their usage.
package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"
)

// ErrSpendNotSettled is the Usage error when the spend did not settle in the wait time.
// Usage also returns the count that it read, which can be low.
var ErrSpendNotSettled = errors.New("gateway: spend did not settle")

// ErrKeyNotFound is the Usage error when the gateway says that the key is not there.
var ErrKeyNotFound = errors.New("gateway: key not found")

// KeySpec is the key for one run. The caller makes Value with NewKeyValue and saves it
// before CreateKey, so that a retry after a crash uses the same key.
type KeySpec struct {
	Value string
	Alias string
	// Model is the first model that the key permits. It is required.
	Model string
	// Models are more models that the key permits. The gateway refuses a call to a model that
	// is not Model and not in Models.
	Models []string
	Budget float64
	// BudgetPeriod resets the spend of the key after each period. If it is 0, the budget is
	// for the full life of the key.
	BudgetPeriod time.Duration
	TTL          time.Duration
	Metadata     map[string]string
}

// Usage is the gateway count for one key. The counts come from successful calls only.
type Usage struct {
	Spend        float64
	Calls        int64
	FailedCalls  int64
	InputTokens  int64
	OutputTokens int64
	// Blocked is true if the gateway row of the key is blocked.
	Blocked bool
	// Models has the count for each model that the key permits and that has a call, in the
	// order of the key. A call to a different model is only in FailedCalls, because a caller
	// selects that name.
	Models []ModelUsage
}

// ModelUsage is the count of one model of a key. Spend is the sum of the calls in the spend
// log, so the sum over the models can be different from the Spend of the key.
type ModelUsage struct {
	Model        string
	Spend        float64
	Calls        int64
	FailedCalls  int64
	InputTokens  int64
	OutputTokens int64
}

// Gateway is a model gateway with keys for each run.
type Gateway interface {
	// CreateKey makes the key. If the key already exists, CreateKey returns nil.
	CreateKey(ctx context.Context, spec KeySpec) error
	// BlockKey stops all later calls with the key. key is the key value or its HashKey.
	// A blocked key returns nil. A missing key returns nil only if the gateway says that the
	// key is missing.
	BlockKey(ctx context.Context, key string) error
	// RenewKey sets the end of the key to spec.TTL from now, and sets the model and the budget
	// from spec. spec.Value is the key value. If the key is missing, it returns ErrKeyNotFound.
	// RenewKey does not unblock a blocked key.
	RenewKey(ctx context.Context, spec KeySpec) error
	// SetKeyModels sets the models that the key permits, and changes no other setting of the key.
	// key is the key value. models must have one model or more, because the gateway reads an
	// empty list as each model. If the key is missing, it returns ErrKeyNotFound.
	SetKeyModels(ctx context.Context, key string, models []string) error
	// KeyModels gives back the models of the key. It returns ErrKeyNotFound if the gateway has
	// no key with this value.
	KeyModels(ctx context.Context, key string) ([]string, error)
	// Usage waits until the spend is stable and returns the count for the key. key is the key
	// value or its HashKey. If the spend does not settle, it returns the count and
	// ErrSpendNotSettled. If the key is missing, it returns ErrKeyNotFound.
	Usage(ctx context.Context, key string) (Usage, error)
}

// NewKeyValue returns a new random key value with the prefix "sk-kd-".
func NewKeyValue() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "sk-kd-" + hex.EncodeToString(b), nil
}
