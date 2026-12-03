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

// The model-files command serves the downloadable model files of the model registry by digest,
// and a manifest of these files for each namespace, signed with the key of the operator
// (docs/model-registry.md). It has no Kubernetes access and no gateway key.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/mohanraj00/koodam/internal/modelfiles"
)

func main() {
	listen := flag.String("listen", ":8080", "The address of the routes.")
	registry := flag.String("registry-file", "", "The model registry file of the chart.")
	keyFile := flag.String("signing-key-file", "", "The Ed25519 signing key, PKCS #8 PEM.")
	dir := flag.String("files-dir", "", "The directory with each file at sha256/<hex digest>.")
	validity := flag.Duration("manifest-validity", 24*time.Hour, "The longest validity of a manifest.")
	flag.Parse()
	if err := run(*listen, *registry, *keyFile, *dir, *validity); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(listen, registry, keyFile, dir string, validity time.Duration) error {
	if registry == "" || keyFile == "" || dir == "" {
		return errors.New("--registry-file, --signing-key-file and --files-dir are necessary")
	}
	data, err := os.ReadFile(registry) //nolint:gosec // The operator configures the path.
	if err != nil {
		return errors.New("--registry-file is not readable")
	}
	entries, err := modelfiles.LoadRegistry(data)
	if err != nil {
		return err
	}
	key, err := loadKey(keyFile)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return errors.New("--files-dir is not readable")
	}
	h, err := modelfiles.NewServer(modelfiles.Config{Entries: entries, Key: key, Root: root, Validity: validity})
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: listen, Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: time.Minute}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	fmt.Fprintf(os.Stderr, "model-files: %d downloadable items, listen %s\n", len(entries), listen)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// loadKey reads the signing key. An error never holds the key bytes.
func loadKey(file string) (ed25519.PrivateKey, error) {
	data, err := os.ReadFile(file) //nolint:gosec // The operator configures the path.
	if err != nil {
		return nil, errors.New("--signing-key-file is not readable")
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, errors.New("--signing-key-file must be a PKCS #8 PEM block")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("--signing-key-file must be a PKCS #8 PEM block")
	}
	key, ok := k.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("--signing-key-file must be an Ed25519 key")
	}
	return key, nil
}
