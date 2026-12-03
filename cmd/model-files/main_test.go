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
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writePEM(t *testing.T, typ string, der []byte) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "key.pem")
	if err := os.WriteFile(f, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestLoadKey(t *testing.T) {
	_, key, _ := ed25519.GenerateKey(nil)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	got, err := loadKey(writePEM(t, "PRIVATE KEY", der))
	if err != nil || !got.Equal(key) {
		t.Fatalf("loadKey = %v", err)
	}
	ec, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ecDER, _ := x509.MarshalPKCS8PrivateKey(ec)
	for name, file := range map[string]string{
		"missing":   filepath.Join(t.TempDir(), "none.pem"),
		"not PEM":   writePEM(t, "PUBLIC KEY", der),
		"not PKCS8": writePEM(t, "PRIVATE KEY", []byte("not a key")),
		"not Ed":    writePEM(t, "PRIVATE KEY", ecDER),
	} {
		if _, err := loadKey(file); err == nil {
			t.Errorf("%s: loadKey accepted the file", name)
		} else if strings.Contains(err.Error(), "BEGIN") {
			t.Errorf("%s: the error has the key file: %v", name, err)
		}
	}
}

func TestRunRefusals(t *testing.T) {
	if err := run(":0", "", "", "", time.Hour); err == nil {
		t.Error("run accepted no files")
	}
	reg := filepath.Join(t.TempDir(), "registry.json")
	if err := os.WriteFile(reg, []byte(`[{"model":"m","version":"v","download":{}}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(":0", reg, "key", t.TempDir(), time.Hour); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Errorf("run accepted a registry with a download key that is not valid: %v", err)
	}
}
