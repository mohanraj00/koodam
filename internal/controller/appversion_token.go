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

package controller

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"

	corev1 "k8s.io/api/core/v1"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/tenanttoken"
)

const (
	// tokenVolume is the name of the volume with the seed of the tenant token key in a check pod.
	tokenVolume = "koodam-tenant-token"
	// tokenDir has the seed in the check container.
	tokenDir = "/etc/koodam-tenant-token"
	// tokenSeedField is the key of the seed in the Secret.
	tokenSeedField = "seed"
	// tokenKeyIDAnnotation has an ID of the public key in the pod. A new key changes the pod
	// template, so the Deployment makes new pods with the new seed. The proxy does not read it.
	tokenKeyIDAnnotation = "koodam.dev/tenant-token-key-id"
)

// errTokenSecret tells that the Secret with the name of the tenant token key is not from the
// version, or that it has no valid seed.
var errTokenSecret = errors.New("the Secret of the tenant token key is not from the version")

// tokenEnabled tells if the check container signs a tenant token. The check has a tenant label
// only with a tenant claim.
func (c AppClaimCheck) tokenEnabled() bool {
	return c.enabled() && c.TenantClaim != "" && c.TenantToken
}

// tokenKeyID gives back an ID of a public key text. It is not a secret.
func tokenKeyID(public string) string {
	h := sha256.Sum256([]byte(public))
	return hex.EncodeToString(h[:8])
}

// tenantTokenKey reads the Secret with the seed of the tenant token key of the version, in the
// namespace of the check pods, where no user of the App has access. If there
// is no Secret, it makes one with a new seed. It gives back the public key as text. It gives
// back errTokenSecret for a Secret that is not from the version or that has no valid seed. The
// seed is only in the Secret: no log, event, status or error has it.
func (r *AppVersionReconciler) tenantTokenKey(ctx context.Context, av *corev1beta1.AppVersion) (string, error) {
	s := &corev1.Secret{}
	found, err := r.Claim.getCheck(ctx, r.APIReader, av, s)
	switch {
	case errors.Is(err, errNotOwned):
		return "", errTokenSecret
	case err != nil:
		return "", err
	case !found:
		seed := make([]byte, tenanttoken.SeedSize)
		if _, err := rand.Read(seed); err != nil {
			return "", err
		}
		s = &corev1.Secret{ObjectMeta: r.Claim.objectMeta(av), Immutable: new(true), Data: map[string][]byte{tokenSeedField: seed}}
		if err := r.Create(ctx, s); err != nil {
			return "", err
		}
	}
	key, err := tenanttoken.PrivateKey(s.Data[tokenSeedField])
	if err != nil {
		return "", errTokenSecret
	}
	return tenanttoken.PublicText(key), nil
}
