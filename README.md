# SagarSetu

**Crowdsourced ocean-hazard reporting for India's coast.** A return channel to the national warning system: fishermen and coastal residents report what they see (abnormal waves, coastal flooding, erosion, unusual sea behaviour) from an offline-first Android app. Officials get a de-duplicated hotspot map, verify incidents, and push alerts back to phones in the affected area.

Built for Smart India Hackathon problem SIH25039 (INCOIS, Ministry of Earth Sciences) as a DevOps/SRE portfolio project. The platform is designed for the moment traffic peaks: during a cyclone, while networks and infrastructure are failing.

> **Status: Phase 2 complete.** Reports from phones (offline-first, signed, exactly once) are grouped into incidents with hotspot scores. Officials log in to a moderation console, verify incidents and issue alerts, and the push reaches phones in the affected area, in their language, and no others. The cloud platform (OpenTofu, k3s, Argo CD GitOps, Gateway API with TLS, signed images enforced by Kyverno, SOPS secrets) is written and rehearsed on a local k3s cluster; it goes live on Oracle Cloud as soon as Always Free capacity is granted. Then: CI/CD, observability, and load and chaos testing.

## Architecture

```mermaid
flowchart LR
  App[Android app<br/>offline outbox, signed reports] -->|metadata| API[api]
  App -->|media, tus resumable| TUS[tusd]
  API -->|ack after durable enqueue| JS[(NATS JetStream<br/>priority lanes)]
  TUS --> S3[(Garage S3)]
  JS --> ING[ingest-worker] --> PG[(PostgreSQL + PostGIS)]
  JS --> MED[media-worker] --> S3
  JS --> CLU[cluster-worker<br/>incidents + hotspots] --> PG
  MOD[moderation-web] --> PG
  MOD --> KC[Keycloak]
  PG --> MAR[Martin<br/>vector tiles] --> MOD
  MOD -->|verified incident| ALR[alerts] -->|push| App
```

Key design choices:
- **Queue before database.** The API acknowledges a report only once it is durably in JetStream, and its readiness never depends on PostgreSQL. A slow or failing database delays processing, not acceptance.
- **Priority lanes.** Safety metadata, media, clustering and alerts use separate streams with separate limits. Under load, media processing is shed first and safety reports last.
- **Idempotent end to end.** Report IDs are generated on the phone, so retries over flaky 2G collapse to one record.
- **Privacy by design.** Pseudonymous reporters identified by a device keypair, no PII or precise location in logs, EXIF stripped, and precise coordinates kept only as long as needed.
- **Small and free.** Everything is open source or a genuine free tier, sized to run on a 2 OCPU / 12 GB ARM VM. Every image is multi-arch (amd64 + arm64). Build, supply chain and edge run on free tiers for public repos, so the VM's memory stays for the product.
- **No long-lived secrets in CI.** Images will be signed keylessly through GitHub OIDC, and the cluster pulls its desired state from Git, so CI never holds cluster credentials.

## Stack

| Layer | Choice |
|---|---|
| Backend services | Go 1.27, one module, distroless images |
| Mobile | Kotlin, Jetpack Compose, Room (outbox), WorkManager (sync), Android Keystore (signing), OkHttp (tus client); minSdk 26, 1.5 MB APK |
| Queue | NATS JetStream 2.15 |
| Database | PostgreSQL 18 + PostGIS 3.7 on CloudNativePG |
| Object storage | Garage 2.6 (S3-compatible) |
| Uploads | tusd 2.10 (tus resumable protocol) |
| Map tiles | Martin 1.16 |
| Moderator auth | Keycloak 26 (OIDC) |
| Local platform | k3d (k3s), Tilt, Helm, Task |
| Cloud | Oracle Always Free ARM (2 OCPU / 12 GB), OpenTofu, k3s, Argo CD (app-of-apps, staging and prod), Gateway API on Traefik, cert-manager (Let's Encrypt), Kyverno CEL policies, SOPS + age |
| Supply chain | GitHub Actions multi-arch builds, GHCR, cosign keyless signing (Sigstore), SBOM and build provenance; only images signed by this repo's workflow on main are admitted |
| Delivery (planned) | Trivy, Semgrep, CodeQL, Gitleaks in CI, Renovate, OpenSSF Scorecard, canary releases with automatic rollback |
| Edge (planned) | Cloudflare free tier: DNS, Pages (lite map), Workers (failover watchdog), Tunnel |

## Run it locally

**Prerequisites:** Docker (Docker Desktop, Rancher Desktop or a Linux Docker engine) with at least 6 GB of memory for its VM, plus [k3d](https://k3d.io), kubectl, [Helm](https://helm.sh) 3.15+ or 4, [Tilt](https://tilt.dev), [Task](https://taskfile.dev) and [Go](https://go.dev) 1.27. For the app: JDK 17 and the Android SDK (API 37), plus an emulator or a USB-connected phone. Push alerts need your own Firebase project: put its `google-services.json` in `android/app/` (it is gitignored); without it the app builds and works, minus push.

```sh
task doctor   # check the toolchain
task up       # create the cluster, deploy everything, run the acceptance check
```

`task up` creates a local k3d cluster with its own registry, installs the CloudNativePG operator, builds every service image, deploys the stack in dependency order, and finishes by running an in-cluster smoke test. The smoke test checks every service's readiness, PostGIS, an S3 round trip, a real tus upload, NATS JetStream, Martin and Keycloak. Credentials are generated randomly per machine on first run; nothing secret is committed.

| Command | What it does |
|---|---|
| `task dev` | Same stack with Tilt's live UI at http://localhost:10350 and rebuild-on-save |
| `task smoke` | Re-run the acceptance check |
| `task status` | Pods and database cluster state |
| `task test` | Unit tests |
| `task test:integration` | Integration tests against real PostGIS, NATS and Garage containers (Testcontainers) |
| `task lint` | `go vet`, golangci-lint and Helm chart lint |
| `task images` | Build every image for linux/amd64 and linux/arm64 |
| `task down` | Delete the local cluster |
| `task android:build` | Build the debug and release APKs |
| `task android:test` | Android JVM tests (outbox, sync, tus resume, cross-language contract) |
| `task android:e2e` | On a running emulator or device: the airplane-mode acceptance test, then a database check |
| `task e2e:moderation` | With `task dev` running: Keycloak login (PKCE), verify an incident, issue an alert through the console |
| `task fcm:secret FCM_CREDENTIALS=<path>` | Load an FCM service-account JSON (kept outside the repo) so alerts are really pushed; without it, alerts are logged instead |
| `task gitops:validate` | Render the cloud environments exactly as Argo CD does (SOPS-decrypted in memory) and validate every object, CRDs included; then the policy tests |
| `task policy:test` | Kyverno policy tests: good and bad example pods for every rule |
| `task cloud:...` | Oracle: create the VM (retrying until capacity is granted), tunnel, bootstrap Argo CD, release an image tag to an environment |

While `task dev` runs, these are port-forwarded: the API on http://localhost:8090, tusd on http://localhost:1080, the moderation console on http://localhost:8088 (sign in as `moderator.dev`; the generated password is in the `keycloak-realm-secrets` Secret), and Keycloak on http://localhost:8180.

## Repository layout

```
android/         Kotlin reporter app (offline outbox, signed reports, resumable uploads)
services/        Go services: api, ingest-worker, media-worker, cluster-worker, alerts, moderation-web
pkg/             shared Go packages: report format + signing, intake, streams, consumers, db, client, runtime
tools/           smoke test, migrations, Garage bootstrap, local secret generator
contracts/       OpenAPI spec for the public API (tested against server validation)
tests/          cross-component integration tests (Testcontainers)
deploy/helm/     one generic service chart (schema-enforced limits) + per-service values
deploy/base/     the platform every environment runs (Postgres, Garage, tusd, Martin, Keycloak, migrations)
deploy/envs/     local, staging and prod overlays; cloud credentials are SOPS-encrypted
deploy/gitops/   Argo CD app-of-apps, Gateway, TLS issuers, quotas, Kyverno policies and their tests
deploy/local/    k3d cluster config
infra/oci/       OpenTofu for the Oracle VM and network (encrypted state), cloud-init for k3s
.github/         image build: multi-arch, keyless-signed, with provenance
Dockerfile       one multi-arch build for every Go binary
Tiltfile         local dev orchestration
Taskfile.yml     every common command
```

## Roadmap

1. **Foundations.** Local platform, health checks, multi-arch builds *(done)*
2. **Offline-first report loop.** Android outbox and sync, signed payloads, idempotent intake, resumable media *(done)*
3. **Moderation and alerts.** Spatio-temporal clustering, moderation console, area-targeted push in each phone's language *(done)*
4. **Cloud platform on Oracle ARM.** OpenTofu, k3s, Argo CD GitOps, Gateway API with TLS, Kyverno-enforced signed images, SOPS *(built and rehearsed; going live when Oracle capacity is granted)*
5. CI/CD and mobile delivery: SBOMs, scans, attestations, canary with automatic rollback, Maestro
6. Observability and SLOs: traces from tap to map, burn-rate alerts, runbooks
7. Surviving the surge: k6 cyclone-surge profile, KEDA autoscaling, load shedding
8. Chaos engineering, disaster recovery, and a game-day postmortem
9. Security hardening and pilot readiness

## License

[Apache-2.0](LICENSE)
