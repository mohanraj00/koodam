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
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

// maxManifest is the largest signed manifest that the client reads.
const maxManifest = 4 << 20

// Client gets a signed manifest and model files, and checks them. It is the reference client.
type Client struct {
	HTTP      *http.Client
	PublicKey ed25519.PublicKey
	// Now gives the time. If it is nil, the client uses time.Now.
	Now func() time.Time
}

func (c Client) now() time.Time {
	if c.Now == nil {
		return time.Now()
	}
	return c.Now()
}

// cause gives the text of err with no request URL. A *url.Error has the URL, and the URL can
// have a user name, a password or a token, so cause gives only the error in it.
func cause(err error) string {
	for {
		var ue *url.Error
		if !errors.As(err, &ue) {
			return err.Error()
		}
		err = ue.Err
	}
}

// JoinURL adds the route to the path of the base address. It keeps the scheme, the user
// information, the host and the query of base, and it removes the fragment. The route is an
// escaped path. If base is not a valid address, the error does not give the address, because the
// address can have a password or a token.
func JoinURL(base string, route ...string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", checkError(ReasonDownloadFailed, "the address is not valid")
	}
	u.Fragment, u.RawFragment = "", ""
	return u.JoinPath(route...).String(), nil
}

func (c Client) get(ctx context.Context, u string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, checkError(ReasonDownloadFailed, "the address is not valid")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, checkError(ReasonDownloadFailed, "the request failed: %s", cause(err))
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, checkError(ReasonDownloadFailed, "the server gave the status %d", resp.StatusCode)
	}
	return resp, nil
}

// Manifest gets the signed manifest of the namespace from the server and verifies it.
func (c Client) Manifest(ctx context.Context, server, namespace string) (Manifest, error) {
	u, err := JoinURL(server, "v1", "namespaces", url.PathEscape(namespace), "manifest")
	if err != nil {
		return Manifest{}, err
	}
	resp, err := c.get(ctx, u)
	if err != nil {
		return Manifest{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxManifest+1))
	if err != nil {
		return Manifest{}, checkError(ReasonDownloadFailed, "the manifest read failed: %s", cause(err))
	}
	if len(data) > maxManifest {
		return Manifest{}, checkError(ReasonManifestInvalid, "the manifest is larger than %d bytes", maxManifest)
	}
	return Verify(c.PublicKey, data, namespace, c.now())
}

// Fetch downloads the file of the item from the route "sha256/<hex digest>" of base to a temporary file
// in the directory of out. It moves the file to out only if its size and its digest agree with
// the item. If a check fails, it removes the temporary file, it does not change out, and it gives
// a *CheckError.
func (c Client) Fetch(ctx context.Context, base string, it Item, out string) (err error) {
	d := Download{Digest: it.Digest, Size: it.Size, Format: it.Format, License: it.License}
	if err := d.Valid(); err != nil {
		return checkError(ReasonManifestInvalid, "%v", err)
	}
	u, err := JoinURL(base, "sha256", d.hex())
	if err != nil {
		return err
	}
	resp, err := c.get(ctx, u)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	tmp, err := os.CreateTemp(filepath.Dir(out), "."+filepath.Base(out)+".part-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, it.Size+1))
	if err != nil {
		return checkError(ReasonDownloadFailed, "the file read failed after %d bytes: %s", n, cause(err))
	}
	if n != it.Size {
		return checkError(ReasonSizeMismatch, "the file size is not %d bytes", it.Size)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != d.hex() {
		return checkError(ReasonDigestMismatch, "the file digest is sha256:%s, not %s", got, it.Digest)
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), out)
}
