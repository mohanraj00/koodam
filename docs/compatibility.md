# Compatibility

This page tells what koodam v0.7.0 promises about its API and its other surfaces. It is the compatibility statement of the beta API.

## The API versions

The API group `core.koodam.dev` has 10 kinds: Agent, App, AppVersion, ApprovalRecord, Hold, Profile, SpendBudget, TenantQuota, TestKey and Workspace. Each kind has 2 versions:

| Version | State in v0.7.0 |
|---|---|
| `v1beta1` | Served. The storage version. Use it for new objects and new clients. |
| `v1alpha1` | Served and deprecated. The API server gives a warning for each request. |

The API server converts each object between the 2 versions. The Agent, the Workspace and the TestKey use the conversion webhook, because 2 of their fields have a different form in `v1beta1`. The other 7 kinds have the same schema in the 2 versions, and the API server converts them with no webhook. [upgrade.md](upgrade.md#what-changes) lists the 2 fields.

### The removal of v1alpha1

| Release | `v1alpha1` |
|---|---|
| v0.7.0 | Served and deprecated. |
| v0.8.0 | Served and deprecated. |
| v0.9.0 | Not served. |
| The release after v0.9.0 | Removed from the CRDs. |

Before you upgrade to v0.9.0, do these steps:

1. Change your manifests and clients to `v1beta1`.
2. Run `hack/migrate-storage.sh` one time, as [upgrade.md](upgrade.md#step-3-move-the-stored-objects-to-v1beta1) tells.

## What v1beta1 promises

This promise applies until a next API version replaces `v1beta1`. While `v1beta1` is served, koodam makes only changes that do not break a `v1beta1` manifest or client. These changes do not break it:

- a new optional field;
- a new condition reason;
- a new status field.

These changes break it:

- a removed field or a renamed field;
- a field with a different type;
- a new required field;
- a different default value;
- a stricter validation rule for a field that exists, for example a new CEL rule or a smaller maximum.

A breaking change needs all of these:

1. a new API version;
2. a conversion between the old version and the new version;
3. an upgrade note in [upgrade.md](upgrade.md) and in the CHANGELOG.

When a next API version replaces `v1beta1`, `v1beta1` follows the same steps as `v1alpha1`:

1. It is served and deprecated for 2 minor releases.
2. It is not served in the third minor release.
3. It is removed from the CRDs in the release after that.

## The upgrade path

To upgrade from v0.6.0 (`v1alpha1` only) to v0.7.0, follow [upgrade.md](upgrade.md). It has 3 steps: adopt the CRDs, upgrade the chart, and move the stored objects to `v1beta1` with `hack/migrate-storage.sh`.

`make test-upgrade` runs the upgrade test from the last release on kind ([#534](https://github.com/mohanraj00/koodam/pull/534)). The test installs the v0.6.0 release, makes one `v1alpha1` object of each kind, and upgrades to the new tree with the steps of upgrade.md. `make check` runs the envtest checks of the test objects in the 2 versions.

CI runs `make test-upgrade` in the job "Upgrade test on kind" for each code PR ([#586](https://github.com/mohanraj00/koodam/pull/586)).

There is no downgrade procedure to a release before v0.7.0. [upgrade.md](upgrade.md#downgrade) tells why.

## The other surfaces

| Surface | Promise |
|---|---|
| Chart values | No promise yet. A value can change in a minor release. The CHANGELOG and [upgrade.md](upgrade.md) name each removed or renamed value. |
| CLI flags and output | No promise yet for the flags and the table output. The `--json` output keeps the format of its source. For example, `koodam trace --json` prints the span lines of the proxy with no change ([cli.md](cli.md)). |
| Spend API ([spend-api.openapi.json](spend-api.openapi.json)) | The `/v1/` paths follow the rule of `v1beta1`: only additive changes, for example a new path, a new optional query parameter or a new response field. A breaking change gets `/v2/` paths and an upgrade note. A client must ignore the fields that it does not know. |
| The model file manifest ([gateway.md](gateway.md#downloadable-model-files)) | The manifest has the schema `koodam.dev/model-manifest/v1`. A change of its fields gets a new schema name. The reference client refuses a manifest with a schema or a field that it does not know, because it checks signed data. The `/v1/` routes of the model file server follow the rule of the spend API. |
| Metrics ([metrics.md](metrics.md)) | No promise yet. A metric or a label can change in a minor release, with a note in the CHANGELOG. |
| The gate result of Nookku | Koodam reads version 1 of the gate result and version 1 of the release record of Nookku. A format version that the controller does not know gives `Evidence=False/NotVerified`. [evidence-gate.md](evidence-gate.md) has the check. [#548](https://github.com/mohanraj00/koodam/issues/548) tracks the agreement on the version 1 contract. |
| The span lines | Each span line has a `v` field. A reader must ignore the fields that it does not know. [egress-spans.md](egress-spans.md), [ingress-spans.md](ingress-spans.md) and [app-ingress-spans.md](app-ingress-spans.md) have the rules for each format. [protected-records.md](protected-records.md#compatibility) has the records of a protected App. This page adds no promise. |

## The gate file of an AppVersion

This change applies from v0.7.4 ([#640](https://github.com/mohanraj00/koodam/issues/640)).

- `spec.gate.nookku.gateFile` is optional, in `v1alpha1` and `v1beta1`. A gate has exactly one of `gateFile` and the new field `releaseGates`. Each manifest from before v0.7.4 has a `gateFile`, so it stays valid.
- A client that reads an AppVersion must accept a gate with no `gateFile`.
- `spec.gate.contentDigest` is a new optional field, in `v1alpha1` and `v1beta1`.
- `status.evidence.recordKind` is a new optional field. A `nookku-gate` record with no value is a `gate-result`.
- The subject of a version with `spec.gate.contentDigest` has the form `koodam.dev/appversion/v2:`. The subject of each other version does not change.

## The customer ID of a tenant

This change applies from v0.7.0 ([#553](https://github.com/mohanraj00/koodam/issues/553)).

- With `apps.claimCheck.tenantToken=false`, the app must send `<namespace>/<label>` as the customer ID.
- The raw label is no longer counted for a TenantQuota.
- The default (`tenantToken=true`) does not change, because the proxy sets the ID.
- Before the upgrade, check the raw labels of v0.6.0 that contain a slash, as [tenants.md](tenants.md#upgrade-from-v060) tells. Such a label can have the same ID as a tenant label in a namespace ([#579](https://github.com/mohanraj00/koodam/issues/579)).
