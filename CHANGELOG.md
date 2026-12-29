# Changelog

All notable changes to vals-operator are documented in this file.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).
Vals-operator uses [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Security

- Deleting a `DbSecret` deleted the Secret named in `spec.secretName` even if the `DbSecret` did not own it, so a user able to create and delete `DbSecret` resources could delete any Secret in the same namespace. A `DbSecret` naming a Secret it does not own could also renew or revoke the lease recorded on that Secret, and requested credentials it could not store. Such a Secret and its lease are now left alone, and no credentials are requested. This includes a Secret whose owner reference is missing or has the UID of an earlier `DbSecret`, for example after a restore. See docs/upgrading.md before upgrading.
- A user able to create a `ValsSecret` could read the operator's ServiceAccount token, its environment and files through the `file`, `exec`, `envsubst` and `echo` providers, make it fetch from hosts of their choosing through providers such as `httpjson`, and bypass `-allowed-backend-paths` by placing a second reference after an allowed one in the same `ref`, by adding `user@` before the host, or by passing query parameters such as `address` or `token_file`. Every `ref` must now be a literal or exactly one reference with no surrounding text, may not use `.`, `..`, `%` or `\` in its path or `@` before its first `/`, must name an Azure Key Vault host for `azurekeyvault`, and may only use the query parameters listed in docs/security.md. Only providers backed by an operator-configured secrets backend are enabled by default; the others are rejected unless listed in the new `-allowed-extra-providers` flag (Helm: `allowedExtraProviders`). `ref+k8s://` must be spelled exactly, so it cannot reach vals' own k8s provider and skip the namespace-sync checks. Values read through `ref+k8s://` are no longer expanded again. See docs/upgrading.md before upgrading.

### Added

- ClickHouse + OpenBao e2e test stack (`hack/docker-compose-e2e.yml`): rotation path, DbSecret path, and failure cases. ([#107](https://github.com/digitalis-io/vals-operator/issues/107))
- Cassandra profile for the e2e stack and `make test-cassandra-e2e`: dynamic credentials issued by OpenBao (login, lease revocation, TTL expiry), password rotation, and failure cases. ([#123](https://github.com/digitalis-io/vals-operator/issues/123))
- The `gcpparams` provider of vals for GCP Parameter Manager (`ref+gcpparams://project/parameter`), enabled by default, with the query parameters `location` (a lower-case DNS label) and `render`.
- The annotation `vals-operator.digitalis.io/refresh-requested-at` on a `ValsSecret` reads its backend again on the next reconcile, without waiting for the TTL and without a spec change, in the way `reconcile.fluxcd.io/requestedAt` works for Flux. Each new value is one backend read; the value handled is recorded in a new status field, `status.lastHandledRefreshAt`, only after the read and the write of the Secret or custom target succeeded, so a failed refresh stays pending and is retried with the usual backoff. The Secret is rewritten and its rollouts run only when the data changed, and the annotation is not copied to the Secret. A change of the annotation triggers a reconcile at once. `DbSecret` is not covered. With `manageCrds: false`, apply the updated `ValsSecret` CRD before using it: an older CRD drops the status field, so the operator logs an error and remembers the handled request in memory only, and a restart reads the backend once more for every `ValsSecret` that still carries the annotation. ([#131](https://github.com/digitalis-io/vals-operator/issues/131))

### Changed

- `hack/docker-compose-e2e.yml` services are grouped by compose profile (`clickhouse`, `cassandra`); `clickhouse` and `configure` now need to be named explicitly or enabled with `--profile clickhouse`. `openbao` still starts by default.
- vals 0.45.0 → 0.52.0 and controller-runtime 0.24 → 0.25 (Kubernetes libraries 0.37).
- Go 1.27.3 → 1.27.4, including the devcontainer and `.go-version`.

### Deprecated

- The annotation `vals-operator.digitalis.io/force: "true"` on a `ValsSecret`. It only ever applied to `spec.target`, where it re-applies the target on every reconcile for as long as it is set. Use `vals-operator.digitalis.io/refresh-requested-at` instead; the operator logs a deprecation message while `force` is set. ([#131](https://github.com/digitalis-io/vals-operator/issues/131))

### Fixed

- The `rollout` of a `ValsSecret` panicked for a `StatefulSet` without pod template annotations, so the workload was not restarted. The same rollout of a `Deployment` or from a `DbSecret` was not affected.
- `ref+gcpsecrets://` leaked goroutines and memory: vals created a Secret Manager client for every read and never closed it, so the operator was eventually killed for running out of memory. vals 0.52.0 reuses one client per process.
- A change to a `ValsSecret`'s spec, such as a new key under `spec.data`, did not reach its Secret until the Secret's TTL expired, so a workload that mounts the new key failed until then. The operator now records the generation it last applied in a new status field, `status.secretGeneration`, and rewrites the Secret on the first reconcile after the generation changes. A spec change that leaves the data unchanged (for example `spec.ttl`) only updates the field: the Secret is not rewritten and nothing is restarted. A `ValsSecret` without a recorded generation (last applied by an earlier version, or taking over an existing Secret) waits for its TTL once, so upgrading does not re-read every backend at once. With `manageCrds: false`, apply the updated `ValsSecret` CRD; until then the operator keeps the TTL-only behaviour. ([#120](https://github.com/digitalis-io/vals-operator/issues/120))
- Race condition on startup: `Start()` now performs the initial Vault/OpenBao login synchronously before returning, so `VAULT_TOKEN` is set in the environment before the reconciler processes any `ValsSecret` resources. The `tokenRenewer` goroutine receives the already-obtained token and skips the redundant second login. ([#115](https://github.com/digitalis-io/vals-operator/issues/115))

## [0.10.0] - 2026-08-27

### Added

- `ValsSecret.spec.target` renders the resolved data into any namespaced resource — a ConfigMap, a `FlinkDeployment`, any CRD — instead of a Secret. `mode: create` creates and owns the object; `mode: patch` writes only the templated fields into an existing, GitOps-managed object with Server-Side Apply (field manager `vals-operator`) and removes them again on deletion. The feature is off by default: enable with `-enable-custom-targets` and list the permitted resources in `-allowed-target-resources`; `-target-dry-run` (default `true`) runs a server-side dry-run before each apply (Helm: `customTargets.enabled`, `customTargets.allowedResources`, `customTargets.dryRun`; the chart also renders the matching RBAC). Resources in the `rbac.authorization.k8s.io`, `admissionregistration.k8s.io`, `apiextensions.k8s.io`, `authentication.k8s.io` and `authorization.k8s.io` groups, core ServiceAccounts, Pods, Nodes, Namespaces and PersistentVolumes, and any cluster-scoped kind can never be targeted; the target is always in the `ValsSecret`'s own namespace. Status is reported through `status.conditions` (`Ready`) and `status.target`, new `kubectl get` columns, events and the `vals_operator_target_*` metrics. ([#83](https://github.com/digitalis-io/vals-operator/issues/83))
- The operator's ClusterRole now includes `valssecrets/status`, required for the new status reporting.

## [0.9.0] - 2026-08-25

### Added

- New `-disable-namespace-sync` flag to block all cross-namespace `ref+k8s://` references. When enabled, any `ref+k8s://` reference targeting a namespace other than the `ValsSecret`'s own namespace is rejected. Same-namespace references are unaffected. ([#91](https://github.com/digitalis-io/vals-operator/issues/91))
- New `-allowed-namespaces-for-sync` flag to allowlist specific namespaces for cross-namespace `ref+k8s://` access. References targeting namespaces outside the list are rejected. An empty value (the default) permits all namespaces. `-disable-namespace-sync` takes precedence over this flag when both are set. ([#91](https://github.com/digitalis-io/vals-operator/issues/91))
- Helm chart is now published as an OCI artifact to `oci://ghcr.io/digitalis-io/helm-charts/vals-operator` on every release, enabling installation without `helm repo add` on Helm 3.8+. ([#95](https://github.com/digitalis-io/vals-operator/issues/95))
- New `-allowed-backend-paths` flag (Helm value `allowedBackendPaths`) restricts which backend paths each namespace may read. It governs both `ValsSecret` references — every backend, not only `ref+k8s://` — and the mount and role named by a `DbSecret`, so that restricting one resource cannot be sidestepped through the other. Semicolon-separated `namespace=prefix[,prefix...]` entries, where a namespace of `*` applies to all; prefixes match on path-segment boundaries. Denied references are rejected before any backend call and recorded as an event naming the namespace and the rejected path. An empty value (the default) permits all, preserving existing behaviour. Recommended on any cluster where namespaces are not all equally trusted. ([#102](https://github.com/digitalis-io/vals-operator/issues/102))
- ClickHouse is now supported as a database backend for password rotation (`databases[].driver: clickhouse`). Connects over the native protocol on port `9000` by default, logs in as `default` when no username is given, and supports the HTTP protocol and TLS through the new `protocol` and `tls` fields or a per-host scheme (`tcp://`, `tls://`, `http://`, `https://`). Rotation uses `ALTER USER`, which requires SQL-driven access control. ([#103](https://github.com/digitalis-io/vals-operator/issues/103))
- New `clickhouse` CI workflow runs the ClickHouse unit and integration tests on every pull request touching the database backends, exercising rotation over the native, native+TLS, HTTP and HTTPS endpoints of a real server. Run the same suite locally with `make test-clickhouse`. ([#103](https://github.com/digitalis-io/vals-operator/issues/103))
- `DbSecret` resources now validate `spec.vault.mount`, `spec.vault.role`, `spec.secretName` and `spec.rollout[].kind` at the API level.

### Documentation

- Restructured the documentation. `README.md` is now a 200-line overview — what the operator is, a quick start, two worked examples, the operator flag table and links onward — and the detail moved into `docs/`: [installation](docs/installation.md), [backends](docs/backends.md), [usage](docs/usage.md), [security](docs/security.md), [configuration reference](docs/configuration.md) and [upgrade notes](docs/upgrading.md). `docs/index.md` indexes every page, and the EKS example is now reachable from the README. ([#105](https://github.com/digitalis-io/vals-operator/issues/105))
- Added a threat model and multi-tenancy guidance to the new [security page](docs/security.md), covering trust boundaries, the threats each control addresses, and what is out of scope. ([#102](https://github.com/digitalis-io/vals-operator/issues/102), [#105](https://github.com/digitalis-io/vals-operator/issues/105))
- Added a Helm values reference covering every key in `charts/vals-operator/values.yaml`, including the `openbao.*` and `vault.*` blocks and the environment variable each renders to. ([#105](https://github.com/digitalis-io/vals-operator/issues/105))
- `config/samples/digitalis.io_v1beta1_dbsecret.yaml` was a kubebuilder stub whose spec was `# TODO(user): Add fields here` and could not be applied. Both samples are now realistic, commented and validated against the CRDs. ([#105](https://github.com/digitalis-io/vals-operator/issues/105))
- Corrected documentation that did not match the code: `DbSecret.renew` defaults to `false`, not `true`; the MySQL rotation login user defaults to `root`, not `mysql`; `userHost` names a key in the login credentials secret rather than holding the host itself; rollouts are triggered with the `vals-operator.digitalis.io/restartedAt` annotation; the EKS install command was missing its chart reference; and `-disable-namespace-sync` was shown as `extraArgs`, which is not a value this chart has. ([#105](https://github.com/digitalis-io/vals-operator/issues/105))
- The Helm chart README's values table was generated from an older chart and listed none of the `openbao.*`, `vault.*` or namespace-restriction values, and carried no descriptions at all. `values.yaml` now has helm-docs annotations for every key, and the README is regenerated from a `README.md.gotmpl` so the custom sections survive future runs. ([#105](https://github.com/digitalis-io/vals-operator/issues/105))
- Documented that `DbSecret` against ClickHouse needs a third-party database secrets engine plugin such as [openbao-plugin-database-clickhouse](https://github.com/digitalis-io/openbao-plugin-database-clickhouse); Vault and OpenBao do not ship one. ([#105](https://github.com/digitalis-io/vals-operator/issues/105))
- The `kind` field of `ValsSecret.spec.rollout[]` no longer documents `Pod`, which was never implemented. This changes the CRD field description only; no validation changed. ([#105](https://github.com/digitalis-io/vals-operator/issues/105))

### Security

- Container images and the Helm OCI chart are now signed on every release using cosign keyless signing via GitHub Actions OIDC. Consumers can verify signatures without trusting any long-lived key. See [docs/installation.md](docs/installation.md#verifying-signatures) for `cosign verify` commands. ([#98](https://github.com/digitalis-io/vals-operator/issues/98))
- Secret templates in `ValsSecret` and `DbSecret` are no longer rendered with the full sprig function set. The functions that read the operator's process environment or resolve hostnames (`env`, `expandenv`, `getHostByName`) are no longer available to template authors. **Breaking:** a template using one of them now fails with a `function "env" not defined` error; move the value into your secrets backend and reference it from `data` instead.
- Vault and OpenBao leases issued for a `DbSecret` are now revoked on rotation and on deletion. They previously were not, leaving credentials valid until their natural TTL. Leases orphaned before this release are not tracked by the operator and must be revoked in the backend directly — see [docs/upgrading.md](docs/upgrading.md).
- A `DbSecret` will no longer write to a Secret it does not own. Because `spec.secretName` is free-form, naming an existing unrelated Secret previously replaced its contents and placed it under the `DbSecret`'s ownership.
- Hardened parsing of lease IDs returned by the secrets backend, and of StatefulSet rollout targets with no pod template annotations. Both could previously crash the operator.
- SPDX 2.3 JSON and CycloneDX 1.5 JSON SBOMs are now generated for every released container image and attached as GitHub Release assets. The SPDX SBOM is additionally recorded as a cosign attestation on the image digest, verifiable with `cosign verify-attestation --type spdxjson`. See [docs/installation.md](docs/installation.md#software-bill-of-materials) for download and verification commands. ([#99](https://github.com/digitalis-io/vals-operator/issues/99))

### Changed

- Updated all Go module dependencies to latest stable versions; fixed `ENVTEST_K8S_VERSION` and bumped `CONTROLLER_TOOLS_VERSION`. ([#94](https://github.com/digitalis-io/vals-operator/issues/94))
- Pinned all GitHub Actions workflow steps to SHA references. ([#94](https://github.com/digitalis-io/vals-operator/issues/94))
- A `DbSecret` whose Secret could not be written is now retried with backoff instead of being left until its spec changed.
- **Breaking:** `spec.rollout[].kind` on a `DbSecret` is now restricted to `Deployment` and `StatefulSet` at the API level. `Pod` was named in the field documentation but was never implemented — a `DbSecret` using it was accepted and then failed during reconciliation. Such a resource is now rejected by `kubectl apply` instead.

### Fixed

- The container image build failed for every architecture because `github.com/1password/onepassword-sdk-go` v0.4.0 raises a deliberate compile-time error when built with `CGO_ENABLED=0`. Upgraded to v0.4.1, which returns a runtime error from `WithDesktopAppIntegration` instead, restoring the cross-compiled release build.

## [0.8.1] - 2026-02-10

### Added

- Bump vals and Go dependency versions. ([#93](https://github.com/digitalis-io/vals-operator/pull/93))

## [0.8.0] - 2026-01-19

### Added

- OpenBao backend support alongside HashiCorp Vault. The operator automatically selects the backend based on `BAO_ADDR` or `VAULT_ADDR` environment variables. `BAO_*` variables fall back to `VAULT_*` equivalents for backwards compatibility. ([#92](https://github.com/digitalis-io/vals-operator/pull/92))

### Security

- Upgraded `golang.org/x/oauth2` to address advisory ([#89](https://github.com/digitalis-io/vals-operator/pull/89), [#90](https://github.com/digitalis-io/vals-operator/pull/90))
- Upgraded `golang.org/x/crypto` to address CVE-2024-45337 ([#87](https://github.com/digitalis-io/vals-operator/pull/87))
- Upgraded `golang.org/x/net` to address CVE-2024-45338 ([#88](https://github.com/digitalis-io/vals-operator/pull/88))

## [0.7.12] - 2024-11-22

### Fixed

- Do not trigger a rollout when a secret value was checked but not updated. ([#86](https://github.com/digitalis-io/vals-operator/pull/86))

[Unreleased]: https://github.com/digitalis-io/vals-operator/compare/v0.8.1...HEAD
[0.8.1]: https://github.com/digitalis-io/vals-operator/compare/v0.8.0...v0.8.1
[0.8.0]: https://github.com/digitalis-io/vals-operator/compare/v0.7.12...v0.8.0
[0.7.12]: https://github.com/digitalis-io/vals-operator/compare/v0.7.11...v0.7.12
