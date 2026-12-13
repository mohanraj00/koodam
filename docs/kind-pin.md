# Pin of kind in CI

Release: v0.8.0.

The jobs `E2E on kind` and `Upgrade test on kind` in `.github/workflows/ci.yml` use one pinned `kind` version and one pinned node image. `E2E on kind` runs 2 times, in parallel: one part has the specs with the label `workspace` or `egress`, and the other part has all other specs. The 2 jobs share the pin with the YAML anchor `&kind-pin`, which `E2E on kind` sets in its `env` block. The job `Upgrade test on kind` uses the alias `*kind-pin`. The job `samples` in `.github/workflows/release.yml` uses the same pins, and sets both in its own `env` block:

- `KIND_VERSION`: the `kind` release tag, for example `v0.33.0`.
- `KIND_NODE_IMAGE`: the node image with its digest, for example `kindest/node:v1.37.0@sha256:...`.

The job checks the `kind` binary against the `.sha256sum` file of the release. `make setup-test-e2e` passes `KIND_NODE_IMAGE` to `kind create cluster --image`. If the variable is empty, for example on a local run, `kind` uses its own default image.

## Update the pin

1. Open the release notes of the new `kind` release.
2. Copy the release tag to `KIND_VERSION` in the anchor of `ci.yml` and in the job `samples` of `release.yml`.
3. Copy the node image with its `@sha256` digest from the release notes to `KIND_NODE_IMAGE` in the same 2 places. Always keep the digest. The release notes say that only the digest guarantees the correct image.
4. Open a PR. The 2 parts of the `E2E on kind` job and the release dry run must pass. A test in `tests/` checks that `ci.yml` sets each pin one time, and that the pins of `ci.yml` and `release.yml` are the same.

The change is a level 1 change, because it changes `.github/`.
