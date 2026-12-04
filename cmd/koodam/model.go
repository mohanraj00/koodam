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
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/mohanraj00/koodam/internal/modelfiles"
)

// modelCmd is the reference client of the model file server (docs/model-registry.md).
func modelCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "model", Short: "Get the downloadable model files of the registry"}
	cmd.AddCommand(modelFetchCmd())
	return cmd
}

func modelFetchCmd() *cobra.Command {
	var server, mirror, keyFile, out string
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "fetch MODEL --server URL --public-key FILE --out FILE",
		Short: "Download a model file and check the manifest signature, the size and the digest",
		Long: "Download a model file and check the manifest signature, the size and the digest.\n" +
			"If a check fails, the command does not change --out and gives a typed reason, " +
			"for example digest_mismatch.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ns, _ := cmd.Flags().GetString("namespace")
			if ns == "" {
				return errors.New("the namespace is necessary: give -n")
			}
			// The errors give the flag name and not the address, because the address can have a
			// password or a token.
			for _, f := range [][2]string{{"--server", server}, {"--mirror", mirror}} {
				p, err := url.Parse(f[1])
				if f[1] != "" && (err != nil || (p.Scheme != "https" && p.Scheme != "http") || p.Host == "") {
					return fmt.Errorf("%s is not an http or https address", f[0])
				}
			}
			pub, err := loadPublicKey(keyFile)
			if err != nil {
				return err
			}
			c := modelfiles.Client{HTTP: &http.Client{Timeout: timeout}, PublicKey: pub}
			m, err := c.Manifest(cmd.Context(), server, ns)
			if err != nil {
				return err
			}
			it, err := m.Find(args[0], time.Now())
			if err != nil {
				return err
			}
			if mirror == "" {
				if mirror, err = modelfiles.JoinURL(server, modelfiles.FilesPath); err != nil {
					return err
				}
			}
			if err := c.Fetch(cmd.Context(), mirror, it, out); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s: %s, %d bytes, format %s, license %s: %s\n",
				it.Model, it.Version, it.Digest, it.Size, it.Format, it.License, out)
			return err
		},
	}
	cmd.Flags().StringVar(&server, "server", "", "address of the model file server")
	cmd.Flags().StringVar(&mirror, "mirror", "", "address of a mirror with each file at sha256/<hex digest>")
	cmd.Flags().StringVar(&keyFile, "public-key", "", "Ed25519 public key of the manifest, PKIX PEM")
	cmd.Flags().StringVar(&out, "out", "", "path of the file; it changes only after each check passes")
	cmd.Flags().DurationVar(&timeout, "timeout", time.Hour, "time limit of each download")
	for _, f := range []string{"server", "public-key", "out"} {
		_ = cmd.MarkFlagRequired(f)
	}
	return cmd
}

func loadPublicKey(file string) (ed25519.PublicKey, error) {
	data, err := os.ReadFile(file) //nolint:gosec // The user gives the path.
	if err != nil {
		return nil, errors.New("--public-key is not readable")
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PUBLIC KEY" {
		return nil, errors.New("--public-key must be a PKIX PEM block")
	}
	k, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, errors.New("--public-key must be a PKIX PEM block")
	}
	pub, ok := k.(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("--public-key must be an Ed25519 key")
	}
	return pub, nil
}
