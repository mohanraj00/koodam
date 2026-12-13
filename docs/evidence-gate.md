# Evidence gate

Status: the gate of an AppVersion is built (#342). The release form and the content digest are built (#640). The pin is Nookku 1.1.0. [apps.md](apps.md) has the use. The seam test with the pinned release and the kind test are in `main` (#343). The approval source of a paused run is #190, #246 and #344. The approval source of a paused run is built: the offline verifier (#344), the API, the Agent controller and the binding of a decision to the run (#246). "Paused runs" has the design.

An evidence gate holds a rollout, or a paused run, until the controller gets a valid evidence record. One gate design serves 2 sources:

1. A sealed result of a scripted Nookku gate run. This design covers this source for an AppVersion (#189).
2. A signed approval record. #344 adds the offline verifier. #190 and #246 use it for a paused run.

Nookku owns the format of its result. Koodam owns the gate, the check of the record and the seam test.

## The Nookku format

The format is the gate run of Nookku SPEC.md section 7.15, with the seal of section 7.4. The design uses the Nookku `main` branch at commit `f7a6804e`. These formats have version 1 at that commit:

| Nookku file | Content | Version |
|---|---|---|
| gate file | The declared tests and the optional proof files. | `v: 1` |
| `run.json` | The ledger of the run, with the subject. | `v: 1` |
| `result.json` | The aggregate verdict, the subject, the reasons and the result of each test. | `v: 1` |
| `seal.json` and its copy | The SHA-256 of each file of the gate folder. | `v: 1` |

The build uses Nookku 1.1.0 (tag `v1.1.0`). This release has section 7.15 and the gate cases in `conformance/gate/`. Release 1.1.0 keeps the format version 1 of `result.json`, and the verify program does not read the tests. Release 1.1.0 adds the optional field `totals` to `result.json`, and the optional key `recorded` to the `replay` of a test. The verify program reads only `v`, `subject` and `verdict` of the result, so these fields do not change the gate. Release 1.1.0 refuses a gate file with the key `answer_key`.

These facts of the Nookku format control the design:

- `nookku gate run FILE --subject DIGEST` runs each test and writes one sealed gate folder. Nookku does not interpret the subject. A reader compares it with the digest that it expects.
- `nookku gate verify GATE --json` checks the seal, the copy of the seal and the pinned files of each test, and computes the result again. It exits with 0 for `pass`, 1 for `fail`, and 3 for `inconclusive`. It exits with 2 if the result cannot be used.
- A seal is a list of SHA-256 values. It has no key and no signature. It shows a change after the run. It does not show who made the record.
- Nookku states a known limit: the gate trusts the tested code, because a tested entry runs with the permissions of the account.

## Decisions

| Question of #189 | Decision |
|---|---|
| Where the result goes | In the status of the gated object (`status.evidence` of the AppVersion). No separate resource for the Nookku source. |
| Who makes the record | The controller makes the gate Job and reads its report. A user cannot write the record. |
| Rollout tool | The endpoint weights of #183. Koodam adds no Argo Rollouts dependency. |
| Signals that stop a rollout | The verdict of the gate run. The verdict includes the limits of the gate file. |
| Signals during a canary | Not in this design. See "Out of scope". |

A separate record resource is necessary only for a record that a user delivers. Such a record needs a signature, because a user can write any bytes. This is the approval source of #190, not the Nookku source.

## The record

The controller makes one record from each source. The record has the same fields for each source:

| Field | Type | Meaning |
|---|---|---|
| `source` | string | `nookku-gate` or `approval`. |
| `subject` | string | The subject digest of the record. |
| `verdict` | string | `pass` or `fail`. A denied approval is `fail`. |
| `recordKind` | string | Only for `nookku-gate`: `gate-result` for one gate file, or `release-record` for the [release form](#the-release-form). A record with no value is a `gate-result` from a release before v0.7.4. |
| `id` | string | The Nookku gate id, the id of the release record, or the identity of the approval record. |
| `digest` | string | The SHA-256 of the bytes of the record: `result.json`, `record.json` of the release record, or the approval record. |
| `integrity` | string | `seal` for a Nookku result. `signature` for an approval record. |
| `nookkuVersion` | string | Only for `nookku-gate`: the Nookku version of the verify step. |
| `checkedAt` | time | The time of the check by the controller. |
| `expiresAt` | time | Optional. Only for an approval record with a TTL. |

The record has no key value, no token and no text from a test. The gate id and the subject have a fixed form, so they cannot hold a credential.

## The subject digest

For an AppVersion, the controller computes the subject from the spec:

```text
koodam.dev/appversion/v1:<namespace>/<name>:<uid>:<image digest>
koodam.dev/appversion/v2:<namespace>/<name>:<uid>:<image digest>:<content digest>
```

The first form is for a gate with no `contentDigest`. The second form is for a gate with a `contentDigest`.

- `<image digest>` is the `sha256:` digest of the image of the `app` container. A gated version must name this image by digest (`image@sha256:...`). Else the gate refuses the version with the reason `ImageNotPinned`.
- `<uid>` binds the record to this AppVersion object. A record of a deleted version with the same name does not match.
- The admission policy keeps `spec.template` immutable after the condition `Started`. Thus the subject of a version does not change after the gate starts.

### The content digest

An app can load content or modules by digest at run time, for example a price list from a versioned store. Then one image can serve different content. Set `spec.gate.contentDigest` to the `sha256:` digest of the content. Two versions with the same image and different content digests have different subjects, so a record of one version does not apply to the other. You can use `contentDigest` with `gateFile` and with `releaseGates`.

**Trust limit.** The controller checks that the content digest is in the subject. It does not check that the app loads that content, and it does not give the digest to the app pod. The app must load content only by the declared digest.

### The check of the subject

The controller gives the subject to `nookku gate run --subject`. It accepts a record only if the subject of the record is the subject that it computes again at the time of the check.

## The gate Job

The App owner adds `spec.gate` to the AppVersion. The field is immutable.

```yaml
spec:
  gate:
    nookku:
      # An image with Nookku, the project, the gate file, the scripts and the entries.
      image: registry.example.com/shop-gate@sha256:...
      # The project root and the gate file in the image.
      root: /project
      gateFile: gates/release.json
      deadlineSeconds: 1800
```

The controller makes the Job after each pod of the version is Ready. The Job has these parts:

1. An init container `gate` with the gate image. Its fixed argv copies the project from `<root>` to a work volume, because Nookku writes the tests and the gate folder in `.nookku/` of the project. Nookku accepts an egress answer only for 30 minutes (SPEC.md section 7.11), so the step then registers the answer of the project, `.nookku/egress.json`, with `nookku register`. Then it runs `nookku gate run <gateFile> --subject <subject> --root <copy> --json`. The env `KOODAM_GATE_TARGET` gives the address of the Service `kd-<version>`: a host and the first port of the `app` container. The entries of the project send the test messages to that address. The step does not use the exit code of the run, because the verify step decides.
2. A container `verify` with the same image and a fixed argv. It runs `nookku gate verify --root <copy> --json`. The work volume has only one gate folder, so the newest gate folder is the gate folder of this run. A fixed program then writes a short JSON report to the termination message: the exit code, the gate id, the subject, the verdict, the SHA-256 of `result.json`, the format version of `result.json` and the Nookku version. The full `result.json` stays in the pod log, because a termination message has a small size limit.
3. Volumes: an `emptyDir` work volume for the project copy, and an `emptyDir` for `NOOKKU_HOME` with the seal copies. The `verify` container mounts both read-only. If `nookku gate verify` must write a file, the kind test shows it, and the design changes.

The two fixed programs are Python text in `internal/evidence`. The controller gives each program to `python3 -c`, with the values of the spec as separate arguments. Thus the gate image must have `python3` with the Nookku package, and no value of the spec goes through a shell.

These rules apply to the Job:

- The pod gets no service account token, no gateway key and no Secret. The tested app makes its model calls with the key of its own version.
- The tested app runs in the pods of the version, not in the gate pod. Thus the app code cannot write the gate folder or the seal copy.
- A NetworkPolicy lets the gate pod reach only the pods of the version, or with the signed claim check only the check pods of the version, and the cluster DNS in the namespace `kube-system`. The NetworkPolicy of these pods permits ingress from the gate pod until the gate has an end state. Each reconcile applies the policy of the gate pod again while the Job runs. The controller has no watch on NetworkPolicy (#359). The name of this policy is `kd-<version>.gate`. A version name has no dot, so the name is never the name of the NetworkPolicy of a version.
- With the egress proxy, the first init container of the gate pod is [the start guard](traced-egress.md#the-start-guard). The gate image starts only after the egress part of the NetworkPolicy of the gate pod is active. The policy then also permits the port 8083 of the proxy, which only accepts and closes a connection. The guard adds 2 seconds or more to each gate pod. This time, and the time in which a gate pod waits for the proxy, are a part of `deadlineSeconds`.
- The gate pod has the label `koodam.dev/app-gate`, and not the labels of the version. Thus it is not behind the Service of the version.
- The Job has a `backoffLimit` of 2 and `activeDeadlineSeconds` from `deadlineSeconds`. Each retry is a new pod with new volumes.
- The name of the Job is `kd-<version>-gate`. A Job name has 63 characters or fewer, so a long version name gets a short form with a hash of the name.
- A revoke of the version deletes the Job and its pods after the block of the key.
- The controller reads the report from the pod status with the existing `list` verb on pods. The controller already has the Job verbs. Thus the gate adds no RBAC verb.
- The controller parses the report with fixed limits: exactly the known keys, each one time, no null value, a gate id of the Nookku form, and the subject. A report that does not parse gives `NotVerified`. A format version of `result.json` that the parser does not know also gives `NotVerified`.
- The controller reads the report only from a pod that the Job controls, that succeeded, and that has the containers of the gate Job: the same names, images, argv and env. The start guard must also be the first container, with no mount. If the Job has more than one such report, the controller accepts none.

## The release form

A release can need more than one gate file, for example one for orders and one for refunds. Set `releaseGates` in place of `gateFile`. The spec must have exactly one of the two fields.

```yaml
spec:
  gate:
    # Optional. The digest of the content that the app loads.
    contentDigest: sha256:...
    nookku:
      image: registry.example.com/shop-gate@sha256:...
      root: /project
      releaseGates:
      - gates/orders.json
      - gates/refunds.json
      deadlineSeconds: 3600
```

`releaseGates` has 1 to 200 paths, relative to `root`. The list is immutable, and its order too. The gate image must have Nookku 1.1.0 or later, which has the release record (Nookku SPEC.md section 7.20). The Job has the same containers, volumes and rules as [the gate Job](#the-gate-job), with two other fixed programs.

The container `gate` does these steps:

1. It computes the SHA-256 of each gate file in the image, before an entry of the project starts. If a file is missing, or two files have the same bytes, no gate runs.
2. It copies the project to the work volume.
3. For each gate file, it registers the egress answer of the image and runs `nookku gate run` with the subject. Nookku removes the answer from the project copy in each gate run, so one registration is not sufficient. The program reads the answer from the image, because an entry can change the copy. It takes the gate id only from the output of that run. If a gate file gives no result, it goes on with the next gate file.
4. It writes the release file: the version name as the release ID, the subject, and the path and the SHA-256 of each gate file.
5. It removes each earlier release record from the project copy, for example a record that is in the image. The container `verify` reads the newest record, so an old record must not stay.
6. It runs `nookku gate release` with each gate id of step 3.

The container `verify` does these steps:

1. It runs `nookku gate release verify --json`. Nookku verifies each named gate result again and computes the record again.
2. It makes the expected release file from its own argv and from the gate files in its own image. It compares this file with the release file of the record. This step is necessary, because an entry can write to the work volume. Without it, a release file with fewer gate files can pass.
3. It writes the report, with the version 2 and the id of the release record. If step 1 or step 2 refuses the record, the report has the exit code 2.

The controller selects the parser from the spec. It refuses a report of the other form.

These limits apply:

- `deadlineSeconds` is the time for all gate files together, with the retries of the Job. No limit applies to one gate file. Set it to the sum of the times.
- The program reads 16 MiB of the output of one gate run at most. A larger output gives no gate id for that gate file.
- The log of `gate` has the gate id or the cause for each gate file. The log of `verify` has the release record.

The verdict of the release is the verdict of Nookku: `fail` if a gate file fails or has no result, else `inconclusive` if a gate file is inconclusive, else `pass`. Thus a gate file that gives no result gives `Failed` in the release form. In the single form, it gives `NotVerified`. If no gate file gives a result, no record exists, and the reason is `NotVerified`.

### A stored record and a new field

A controller before v0.7.4 ignores `contentDigest` and `releaseGates`. If the CRD of v0.7.4 is in the cluster and the old controller still runs, that controller can write a `pass` for less than the spec declares. Thus, for a spec with one of these fields, the controller compares the stored record with the spec at each reconcile: the subject and the record kind. If they do not agree, the condition is `False/SubjectMismatch`, and the version gets no traffic. The App controller does the same compare before it gives a weight.

A spec with none of these fields does not get this compare. Its record from an earlier release keeps its condition and its weight.

## The check

The controller accepts a record only if each of these is true:

1. The Job completed, and the `verify` container wrote a report that parses.
2. The exit code of `nookku gate verify`, or of `nookku gate release verify` in the release form, is 0 or 1. Only these exit codes give a record. Exit code 3 gives the reason `Inconclusive` and no record.
3. The subject of the report is the subject that the controller computes again.
4. The verdict agrees with the exit code: `pass` with 0, `fail` with 1.

Then the controller writes the record to `status.evidence` and sets the condition `Evidence`. It writes the record one time. A later Job of the same version cannot change it.

Exit code 3 must have the verdict `inconclusive`. If the subject also matches, the controller sets the reason `Inconclusive` and leaves `status.evidence` empty. Exit code 2 or an unknown exit code gives `NotVerified`. A verdict that does not agree with the exit code also gives `NotVerified` if the subject matches.

## Failure states

The condition `Evidence` of the AppVersion has these states:

| Status | Reason | Meaning | Traffic |
|---|---|---|---|
| `Unknown` | `Waiting` | Not all pods of the version are Ready. | none |
| `Unknown` | `Running` | The gate Job runs. | none |
| `True` | `Passed` | The controller accepted a record with the verdict `pass`. | the weights of the spec |
| `False` | `Failed` | The controller accepted a record with the verdict `fail`. | none |
| `False` | `NotVerified` | Exit code 2, a report that does not parse, or a verdict that does not agree with the exit code. In the release form, also a missing gate file, two gate files with the same bytes, a release file that is not the declaration of the spec, or a Nookku with no release record. | none |
| `False` | `Inconclusive` | A cause outside the app made the gate run inconclusive. Create a new AppVersion after the cause is gone. | none |
| `False` | `SubjectMismatch` | The subject of the report is not the expected subject, or a stored record does not apply to a spec with a [new field](#a-stored-record-and-a-new-field). | none |
| `False` | `JobFailed` | The Job failed after its retries, or its deadline ended. The message also names the start guard if the controller found that the guard kept the pod from its start. | none |
| `False` | `ImageNotPinned` | The image of the `app` container has no digest. | none |

- "none" means that the App controller gives the version the weight 0 in effect. The header `Koodam-App-Version` also sends no request to the version. `status.endpoints` of the App shows the weight 0.
- Each `False` state is terminal for the version. The template is immutable, so a new run tests the same code. To test again, make a new AppVersion. A field to start a second run is an open question.
- The App controller gives the weights of the spec only if the condition is `True` and the record has the verdict `pass`.
- A failed verdict thus stops the rollout: the old version keeps its traffic, and the new version gets none.
- A version with no `spec.gate` has no condition `Evidence`, and its weights work as today.

A platform team can require a gate with a `ValidatingAdmissionPolicy`: each AppVersion must have `spec.gate`, and the gate image must be on a list of digests. Then the platform team owns the tests, and the App owner cannot select a gate that always passes.

## Key source

- **Nookku source.** A seal has no key. The integrity check is the seal and its copy, which `nookku gate verify` checks. The origin check is the Job: the controller makes its spec, and the kubelet writes the report to the pod status. No user can write `status.evidence`.
- **Approval source.** The caller gives the verifier the bytes of a trusted key set that the admin selects separately from the signed record. #190 owns the choice of key source.

## Threat model

The gate protects against these failures:

- A version gets traffic before its declared tests pass.
- A version gets traffic with a result of a different version, or of an older object with the same name.
- A file of the gate folder changes after the run.
- A namespace user writes a record by hand.

The gate does not protect against these actors:

- An App owner who selects the gate image. That owner selects the tests and the entries, and can already set the weights. The admission policy above removes this case.
- A gate image that is not safe. Nookku states that the gate trusts the tested code, and the entries of the project run in the gate container. Thus pin the gate image by digest.
- An entry of one gate file that acts on another gate file of the same release. The gate files of one release share one work volume and one account, so they are one trust domain. The gate refuses a changed gate file, a removed gate file and a gate folder that no run named. It does not refuse a changed script, a changed entry, or a false result that an entry seals again under a named gate id.
- An app that loads content with a different digest than `contentDigest`.
- A user who can make pods or Jobs in the namespace. That user can already put a pod behind the Service of a live version. The compare of the pod containers stops a pod with a different program, and it does not examine each field of the pod.
- A user who can write `status` of an AppVersion. That user can write a record by hand.

## Paused runs (#190 and #246)

An Agent with `spec.approval` uses the approval source. It waits before its Job starts, with no key and no pod.

- **Subject.** The controller makes the request document `koodam.dev/approval-request/v1` of the run: a JSON object with the keys `format`, `namespace`, `agent`, `uid`, `specSHA256` and `grant`, in this order and with no white space. `specSHA256` is the SHA-256 of the JSON text of the spec, and `grant` is empty. The subject is `sha256:` and the SHA-256 of this document. The controller writes the document to `status.approval.request` and the subject to `status.approval.subject`. An approver integration reads these fields, and it gives the exact bytes of the request to the issuer as the content item of the approval. The message of the condition `Approval` also shows the subject for a person.
- **Record.** An `ApprovalRecord` in the namespace of the Agent carries 3 parts: the signed decision, the stored bytes of the snapshot record, and the bytes of a content manifest. The controller reads 64 records of an Agent at most in one check. If the check reads 64 records and finds no valid reject, the run waits, because a record that the check did not read can be a reject.
- **Binding.** The controller checks a chain of hashes. Each compare is exact.
  1. The manifest has exactly one item, with the id `request` and the subject as its digest. A different item set gives `SubjectMismatch`.
  2. The `candidate.kind` of the snapshot is `content`, and the scope of the snapshot is the scope of the Profile.
  3. The `candidate.ref` of the snapshot is `sha256:` and the plain SHA-256 of the manifest bytes. It is not the `manifest_ref`, which has an envelope.
  4. The `snapshot_ref` of the decision is `sha256:` and the SHA-256 of `application/vnd.cel-lifecycle.snapshot+json`, a zero byte and the snapshot bytes. The snapshot bytes are the canonical stored form.
  5. The signed decision passes the signature check, and its `kind` is `human`.

  The controller does steps 1 to 4 before the checks of the dates and of the disposition. Thus a signed decision of a different run never stops a run. A failure of a step gives `SubjectMismatch` or `NotVerified`, and the run stays paused. The verifier checks the `kind` and the disposition before the dates. Thus only a valid human decision gives `Expired` or `NotYetValid` (#503).
- **Trust.** The key set, the scope, the function and the maximum age are in `spec.approval` of the Profile of the namespace. The Agent owner cannot select them.
- **Result.** An accept starts the run, and the controller writes it to `status.evidence`. A signed reject, a decision that is older than `maxAgeSeconds`, a check at or after the `until` date, a Profile with no `spec.approval` or the end of `waitSeconds` stops the run. An accept that was decided after the end of `waitSeconds` also stops a run that has no key (#502). Each other refusal keeps the run paused. If the records give more than one state, a reject comes before an accept.
- **Start.** The controller does the check again at each start attempt, until the Job exists. If a start attempt made a key and the next check gives no approval, the run stops and the controller blocks the key. If the Job of the run exists, for example after a failed status update, the check does not apply again (#495). After that, a later reject does not stop the run (#364). To stop it, use a Hold.

The condition `Approval` of the Agent has these states:

| Status | Reason | Cause | Run |
|---|---|---|---|
| `Unknown` | `Waiting` | No record. | stays paused |
| `True` | `Approved` | A valid human `accept` that binds the subject. | starts |
| `False` | `Denied` | A valid human `reject` that binds the subject. | stops |
| `False` | `Expired` | A valid human decision that is older than `maxAgeSeconds`, or a check at or after its `until` date. | stops |
| `Unknown` | `NotYetValid` | A check before the `from` date of a valid human decision. | stays paused |
| `Unknown` | `SubjectMismatch` | A record that does not bind the subject, for example after a change of the spec. | stays paused |
| `Unknown` | `NotVerified` | A refusal of the signature, the key, the format, the purpose, the `kind`, the disposition, the binding or the `decided_at`. The message has the code. | stays paused |
| `False` | `NoKeySet` | A Profile with no `spec.approval`, or no bound Profile. | stops |
| `False` | `ApprovalTimeout` | No end state before `waitSeconds`, or an accept that was decided after it, before the run has a key. | stops |

The `from` and `until` dates of a decision are the date range of the approved revision, and not an expiry. A signature has no trusted time. Thus the admin sets the expiry: `maxAgeSeconds` of the Profile, from the `decided_at` of the decision.

## Out of scope

- Signals during a canary. The spend for each call and the denied egress spans need data that the gate pod does not have. A later issue can add them as Nookku proof files with a bound (SPEC.md section 7.15), or as a separate check in the controller.
- A gate run in an outside CI job. Such a record needs a signature, so it uses the approval source.
- The model evaluation of Nookku. A gate run of version 1 uses no model judgment.

## Seam test

The seam test proves that Koodam reads the Nookku format of the pinned release.

- **Pin.** `internal/evidence/nookku.pin` pins Nookku 1.1.0 by its version, by the SHA-256 of its wheel and by the commit of its tag. The seam job and the kind test read this file. To use a new release, change the 3 values together. Nookku has the Apache-2.0 licence.
- **Report parser.** A Go unit test covers `pass`, `fail`, `inconclusive`, exit code 2 and an unknown exit code. It also covers a report that is not JSON, an unknown key, a verdict that does not agree with the exit code, and a wrong subject.
- **Seam.** The CI job `seam` installs the pinned wheel. The program `pip` refuses a wheel with a different SHA-256. The job gets `conformance/gate/` of the pinned commit. The program `internal/evidence/testdata/seam_case.py` uses the record of each test in a case to make a sealed gate folder. The test `TestSeam` runs the fixed verify program on that folder and gives the report to the Go parser.
  The cases cover a `pass`, a `fail`, a missing test, a persona set with one failing persona, and a second message that passes or is late. They also cover a change to `result.json` after the seal and a subject that does not match.
  The case `outside_failure_retried` passes. The cases `inconclusive_provider_limit` and `inconclusive_local_service` give `Inconclusive`.
  The program `seam_case.py` writes the key `during` of a script message, the keys `second_messages` and `outside_failures` of `findings.json` and the persona copy in `inputs/`.
  The test gives the expected reason of each case. If the pinned release writes a format version of `result.json` that the parser does not know, the test fails and names the version that the parser knows.
  The test `TestSeamRelease` runs the two programs of the release form with the pinned release, on a toy shop project. The cases cover a `pass`, a `fail`, an `inconclusive`, a gate file with no result, a missing gate file, a changed `result.json` and a release file with a removed gate file. They also cover an entry that changes the second gate file, a false gate folder that no run names, and the known limit: a false result under a named id. `TestSeamNoGateFile` shows that a controller of v0.7.3 gives `NotVerified` for a version with only `releaseGates`.
- **Controller tests.** Envtest checks the Job spec, gate conditions from pod status, and the weight 0 in effect until `Passed`. A test with a fake client checks the `Inconclusive` condition, the weight 0 and the terminal stop.
- **kind.** `test/e2e/gate_test.go` builds a gate image from the pinned release, with one gate that passes and one that fails, and the same for a release of two gate files. The test checks the condition, the record, the weights in effect and the weights of the HTTPRoute. The gate image is in `test/e2e/testdata/gate`.

The approval seam uses the signed record protocol of Entelos tag `v1.1.0` (commit
`742bd142b2e708e8635bb64f7b48c35d621c171b`). `internal/evidence/approval/entelos.pin` pins the
tag, the commit and the SHA-256 of the signed record vectors. The CI job `seam` checks out the tag, fails if the tag is not on the pinned commit
or the vectors file has a different SHA-256, and then runs the tests of the package. `TestSeam`
checks that the copy of the vectors is the source file with no `keys` object.
`internal/evidence/approval/testdata/README.md` has the pins of a static fixture set with an
accept chain and a reject chain. The caller gives the expected
`scope`, `function` and subject, and the time of the check. The verifier refuses a decision with
a different `scope`, `function` or `snapshot_ref`. It also refuses a decision when the UTC date
of the check is before `from`, or at or after `until`. The decision must have the `kind`
`human`. A `model` or `policy` verdict, or a verdict without `kind`, is refused (Entelos
`KINDS.md`, rule 3). A disposition of `accept` gives `pass`. A disposition of `reject` gives
`fail`. The signed decision's `record_ref` gives both the evidence ID and digest. The tests
`TestFixtureChains` and `TestBindingRefusals` check the binding with the fixture set: each
chain, one changed byte of the snapshot or of the manifest, an extra or a missing item, a
different scope and a candidate that is not `content`.

A valid record does not show that it is the current selection. A later reject,
a suspension or a new snapshot can replace it, and only the Host answers that.
The Entelos signed record format states this limit in its section "Use by an
outside consumer" ([#364](https://github.com/mohanraj00/koodam/issues/364)).

## Open questions

- The signed claim check. If the check is on, the gate pod uses the Service of the check. That Service refuses a request with no claim, and the gate pod has no claim. [#354](https://github.com/mohanraj00/koodam/issues/354) tracks the decision.
- The cluster DNS. The egress rule of the gate pod names port 53 of the namespace `kube-system`. A cluster DNS at a different location, for example a node-local cache, is not in the rule. Then the gate fails closed.

## Build plan

Each PR stays at about 400 changed lines or fewer, not counting generated files.

1. The API: `spec.gate`, `status.evidence` and the condition. Level 1. Done in #342.
2. The gate Job, the report parser and the check, with the unit tests and envtest. Done in #342.
3. The weight 0 in effect in the App controller, and the NetworkPolicy rule. Done in #342.
4. The seam test with the pinned release, and the kind test. This is #343.
5. The doc in `docs/apps.md`. Done in #342.
