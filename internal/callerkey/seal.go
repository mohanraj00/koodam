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

// Package callerkey seals the provider key of a caller for one model call, and has the relay that
// opens it after the gateway. Thus the gateway never has the key.
package callerkey

import (
	"crypto/ecdh"
	"crypto/hpke"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
)

const (
	// Header is the header in which the App gives the name of the provider, a space and the key.
	Header = "Koodam-Provider-Key"
	// ProviderHeader gives the name of the provider to the gateway.
	ProviderHeader = "Koodam-Key-Provider"
	// SealedHeader is the header that takes the sealed key through the gateway.
	SealedHeader = "Koodam-Sealed-Key"
	// SealedLife is the time in which the relay accepts a sealed key.
	SealedLife = time.Minute
	// MaxKeyBytes is the maximum length of a provider key.
	MaxKeyBytes = 4096

	sealContext = "koodam caller key v1"
)

// ErrSeal is the error for each value that does not open. It never has data of the value.
var ErrSeal = errors.New("callerkey: the sealed key is not correct")

var (
	providerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	encoding     = base64.RawURLEncoding.Strict()
)

// ParseHeader divides the value of Header into the name of the provider and the key.
func ParseHeader(value string) (provider, key string, ok bool) {
	provider, key, _ = strings.Cut(value, " ")
	if !providerName.MatchString(provider) || key == "" || len(key) > MaxKeyBytes {
		return "", "", false
	}
	for i := range len(key) {
		if key[i] <= ' ' || key[i] > '~' {
			return "", "", false
		}
	}
	return provider, key, true
}

// PublicKey seals keys for one relay process.
type PublicKey struct{ key hpke.PublicKey }

// PrivateKey opens the keys that its public key sealed.
type PrivateKey struct{ key hpke.PrivateKey }

type sealed struct {
	Key     string `json:"key"`
	Expires int64  `json:"expires"`
}

// NewPrivateKey makes a random private key.
func NewPrivateKey() (PrivateKey, error) {
	key, err := hpke.DHKEM(ecdh.X25519()).GenerateKey()
	return PrivateKey{key}, err
}

// Public returns the text of the public key.
func (k PrivateKey) Public() string { return encoding.EncodeToString(k.key.PublicKey().Bytes()) }

// ParsePublicKey reads the text of a public key.
func ParsePublicKey(text string) (PublicKey, error) {
	raw, err := encoding.DecodeString(text)
	if err != nil {
		return PublicKey{}, errors.New("callerkey: the public key is not base64url")
	}
	key, err := hpke.DHKEM(ecdh.X25519()).NewPublicKey(raw)
	return PublicKey{key}, err
}

// Seal seals the provider key for one call of the provider.
func (k PublicKey) Seal(provider, key string, now time.Time) (string, error) {
	if key == "" || len(key) > MaxKeyBytes {
		return "", errors.New("callerkey: the provider key has no value or is too long")
	}
	plain, err := json.Marshal(sealed{Key: key, Expires: now.Add(SealedLife).Unix()})
	if err != nil {
		return "", err
	}
	out, err := hpke.Seal(k.key, hpke.HKDFSHA256(), hpke.AES256GCM(), binding(provider), plain)
	if err != nil {
		return "", err
	}
	return encoding.EncodeToString(out), nil
}

// open returns the provider key and the end of its life.
func (k PrivateKey) open(provider, text string, now time.Time) (string, time.Time, error) {
	raw, err := encoding.DecodeString(text)
	if err != nil {
		return "", time.Time{}, ErrSeal
	}
	plain, err := hpke.Open(k.key, hpke.HKDFSHA256(), hpke.AES256GCM(), binding(provider), raw)
	if err != nil {
		return "", time.Time{}, ErrSeal
	}
	var s sealed
	if json.Unmarshal(plain, &s) != nil || s.Key == "" {
		return "", time.Time{}, ErrSeal
	}
	end := time.Unix(s.Expires, 0)
	// The clocks of 2 nodes can be different, but no correct value has a much longer life.
	if !now.Before(end) || end.Sub(now) > 2*SealedLife {
		return "", time.Time{}, ErrSeal
	}
	return s.Key, end, nil
}

// binding ties a sealed key to one provider.
func binding(provider string) []byte {
	return []byte(sealContext + "\n" + provider)
}
