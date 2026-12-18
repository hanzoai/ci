<p align="center"><img src=".github/hero.svg" alt="ci" width="880"></p>

# hanzoai/ci

[![Open in Hanzo](https://hanzo.app/badges/open-in-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/ci&ref=main&action=open) [![Edit with Hanzo](https://hanzo.app/badges/edit-with-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/ci&ref=main&action=edit) [![Deploy with Hanzo](https://hanzo.app/badges/deploy-with-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/ci&ref=main&action=deploy)

One reusable CI/CD workflow for every Hanzo / Lux / Zoo repo. Build + test +
publish, driven entirely by the repo's root **`hanzo.yml`**. No per-repo build
logic — repos import this and declare their specifics in `hanzo.yml`.

A build ends at a published image. What RUNS is declared in `hanzo/universe`,
and cd.hanzo.ai applies that within one poll — see [Deploying](#deploying).

**ci.hanzo.ai** is this repo's other half: the dashboard that shows what the
pipeline did — see [The fleet view](#the-fleet-view).

## The fleet view

`ci.hanzo.ai` answers one question per service: **is what we wrote what is
running?** Four values answer it, and they are one causal line rather than four
opinions:

```
head ──build──▶ built ──pin──▶ declared ──reconcile──▶ running
```

| value | read from | means |
|---|---|---|
| **head** | the repo's default branch | what we wrote |
| **built** | the newest commit whose run produced an image | what we proved |
| **declared** | `charts/app/values/<ns>/<name>.yaml` in `hanzo/universe` | what CD was told to run |
| **running** | the workload's image in the cluster, by digest | what serves traffic |

Every arrow is a job of the pipeline above, so a service is current exactly when
all four agree, and each way they disagree names the arrow that did not happen:

- `unbuilt` — head produced no image. Counted only once a build has STOPPED
  without one, so a push in flight is not drift.
- `unshipped` — an image was proved that the pin never named.
- `unsynced` — the pin and the cluster disagree, compared by digest.
- `untested` — a passing build whose tests did not execute.

Three matching values are not health, which is why head is read at all: built,
declared and running can agree perfectly while main has moved on and nothing
since has built.

Two readings the page depends on, both from a run's JOBS rather than its one
conclusion. A run that fails at `gate` built nothing; a run that fails at
`receipt` has already built, pinned and proved the release live. Both report
`failure`. And a commit Hanzo Git never constructed a run for is `absent`, not
failed — there is no log to open, so it is drawn as a different shape.

It reads and never writes: no deploy, no retry, no promotion. Drive a sync at
cd.hanzo.ai.

### What it needs

`ci` reads the cluster through its own ServiceAccount — get and list on
workloads, nothing else, no stored credential — and reads `hanzo/universe`
with the read credential the owner of the `hanzo` organization minted for it through IAM
(`HANZO_IAM_ASSERTION`, a mounted file): no account of its own, so what it reads is that
organization's and what it used is billed to it. IAM is `HANZO_IAM_URL`, reached over https and
nothing else (the service does not start with another address). The bearer IAM returns for that
credential is read before it is held: its Factory scopes must be exactly `read:repository`, it must
be addressed to `hanzo-git`, its `azp` must be the client named in `HANZO_IAM_CLIENT` (required),
and neither its `owner` nor the first of its `orgs`, which is where Factory reads a SuperAdmin
from, may be `admin`. A token that says less (Factory reads one that names no Factory scope as
write) or more is refused and never sent.
In `charts/app/values/hanzo/ci.yaml`:

```yaml
rbac:
  create: true
  clusterRules:
    - apiGroups: ["apps"]
      resources: ["deployments", "statefulsets", "daemonsets"]
      verbs: ["get", "list"]
```

| env | default | |
|---|---|---|
| `CI_UNIVERSE` | `hanzo/universe` | repo holding the declared state |
| `CI_FLEET_SECONDS` | `300` | how often the four values are re-read |

## Use it

A repo needs two files. First, `hanzo.yml` at the root (the config):

```yaml
images:
  - { name: api, context: ./api, repo: ghcr.io/<org>/<repo>, tag-suffix: api }
test:
  - { name: api, run: "pytest -q" }
kms: { path: /deploy, environment: prod }
```

Second, a short caller that just imports this. The calling job grants what
build.yml declares at its top level (`contents: write`, `packages: write`,
`id-token: write`): a caller that grants less fails at startup, with no job, log
or message to read.

```yaml
name: CI/CD
on:
  push: { branches: [main], tags: ["v*"] }
  pull_request:
  workflow_dispatch:
jobs:
  cicd:
    permissions:
      contents: write
      packages: write
      id-token: write
    uses: hanzoai/ci/.github/workflows/build.yml@v2
    secrets: inherit
```

That's it. The build/test/publish logic lives here, once.

### `.hanzo/workflows/`, and nothing left in `.github/workflows/`

Hanzo Git collects workflows from the **first** entry of `WORKFLOW_DIRS` that
exists — not the union. So the moment one file lands in `.hanzo/workflows/`,
every remaining file under `.github/workflows/` stops running. It stops
*silently*: the checks that would go red are the ones no longer running, so the
repo reports green over a pipeline that is not there. A half-finished migration
runs neither lane.

Find them in any repo:

```bash
comm -23 <(ls .github/workflows) <(ls .hanzo/workflows)   # anything listed is dead
```

Moving a file is not reviving it. Two things break on the way across:

- **`runs-on: ubuntu-latest` matches no runner in this fleet**, deliberately —
  Hanzo Git hosts ~1400 mirrored repos whose upstream workflows all ask for it,
  and advertising it hands the fleet to their CI. An unmatched label does not
  fail, it **queues until the timeout**. Use `hanzo-build-linux-amd64`, or
  another label declared in the `git-runner-config` ConfigMap (ns `hanzo`).
- **Anything reading a GitHub-only surface** — `github.event.pull_request`, PR
  comments, GH Releases, the compare API, GH App tokens, CodeQL's
  `security-events` upload, OIDC trusted publishing — has no equivalent here and
  must be ported deliberately or dropped and said out loud.

In a fork, most files under `.github/workflows/` are the *upstream project's*
CI: PR labelers, reviewer assignment, stale bots, and release trains for
packages we do not publish. Moving those runs someone else's automation on our
fleet. Sort every file into revive / rewrite / drop, then **delete the
directory** — a dead file cannot accumulate in a directory that does not exist.

## Bases — one axis, six answers

The final stage is chosen by one question: **what does the artifact link?** Not
the language, not the repo, not who wrote it.

| The artifact needs | Final stage | Compressed, per arch |
|---|---|---|
| nothing but itself | `scratch` | 0 |
| CA certs, zoneinfo, `/tmp`, `/etc/passwd`, `/etc/nsswitch.conf` | `gcr.io/distroless/static-debian12:nonroot` | 0.7 MB |
| glibc — `CGO_ENABLED=1`, or a Rust gnu target | `gcr.io/distroless/base-debian12` | 7.8 MB |
| libstdc++ or libgomp | `gcr.io/distroless/cc-debian12` | 8.8 MB |
| a shell, at run time, on purpose | `alpine:3.24` | 3.7 MB |
| an interpreter | that runtime's own `-slim` | — |

Take the row you need, never the row above it. `base` is `static` plus glibc,
gconv and the OpenSSL engines, and nothing else — the two image trees differ by
those and by nothing more. A `CGO_ENABLED=0` Go binary opens none of them, so a
static binary on `base` carries 7.1 MB it cannot call. `cc` is `base` plus
libstdc++, libgcc_s and libgomp; ask for it only when `ldd` names them.

`static` already holds `/etc/ssl/certs/ca-certificates.crt`, the whole of
`/usr/share/zoneinfo`, `/tmp`, `/etc/passwd` and `/etc/nsswitch.conf`. A final
stage that installs `ca-certificates` at run time is asking a package manager
for a file the smaller base ships — and paying a network fetch inside the build
to get it.

`scratch` beats every distroless variant and 32 repos already use it. It has no
`/tmp`, no zoneinfo and no account database, so a binary that reads a timezone
by name, writes a temporary file or resolves a uid needs `static` instead. Go
compiled with `-tags timetzdata` carries its own zoneinfo and stays on `scratch`.

### `platforms:` — the architectures an image must run on

The lab is one amd64 node and one arm64 node. An image built for one of them
deploys on half the fleet, and a base published for one wedges every dependent
onto that half. Declared once, on the image entry:

```yaml
images:
  - { name: api, context: ., repo: ghcr.io/<org>/<repo>, platforms: [linux/amd64, linux/arm64] }
```

**Default `[linux/amd64]`**, which is what every image in the estate serves
today, so a repo that says nothing keeps the image it already had.

**A platform is built on a machine of that architecture.** Emulation is not a
fallback here: it is several times slower than the native build, and the node it
runs on is the node already carrying every other build. So the two lanes divide
the work by what each can actually do.

| lane | what it builds | a platform it is not |
|---|---|---|
| `buildx` (default) | the runner's own architecture, natively | refuses, and names the two ways below |
| `mode: delegate` | every declared platform, each on a node of that architecture | — |

So a repo wanting both arches either delegates, or is called twice with a
`runner:` of each architecture. `binaries:` is unaffected and still defaults to
both: a Go cross-compile is native work, and there is no manifest to join.

**Both lanes read the manifest back before the run goes green.** A push exiting 0
is the writer's account of a write; the tag shape is decided by how many
platforms were asked for (`bin/imgtags`: single-arch keeps the architecture in
the `sha-` tag, multi-arch is the arch-neutral one), and writing an arch-neutral
name onto one architecture is a tag that resolves, pulls, and dies at container
start with `exec format error`. `bin/imgplat` reads what the registry serves and
fails the run on a mismatch. Measured live before it existed:
`ghcr.io/hanzoai/cloud:sha-ac39bda` is an index with a single `linux/amd64`
manifest under the arch-neutral name. The same read, by hand:

```bash
crane manifest <ref> | jq -r '.manifests[].platform | .os+"/"+.architecture'
```

Every base in the table above carries both, measured. Every single-arch image
found across the estate is one of **ours** — `hanzoai/static` v0.5.1 through
v0.5.9, `hanzoai/spa` 1.4.8 and 1.4.11, `hanzoai/nodejs` v24.18.0, and
`hanzoai/datastore` 26.6.1.1, which is arm64 alone and so fails the other way.
The upstreams are not the problem; publishing is.

### Not everything can be small

These are exempt, by what they run rather than by who owns them:

- `git` — a forge runs git, ssh and shell hooks. `alpine:3.24`.
- `sql`, `sql-vector` — postgres's entrypoint runs initdb and locale setup.
- `datastore` — ClickHouse's entrypoint and its bundled tool symlinks.
- `kv`, `redis` — built from source, and they open libssl at run time.
- the 13 node and 10 python repos — there, the runtime *is* the base.
- `live`, `painter`, `stream-legacy`, `open-instruct` — the CUDA driver stack.
- `cd`, `deploy`, `pkg`, `o11y-operator`, `zrok`, `insights`, `bot-hub` — a
  vendored upstream runtime, which we take as it is published.

### Why these are pulled and not mirrored

The licence permits a mirror. `static-debian12` is five Debian packages —
base-files, ca-certificates, media-types, netbase, tzdata — each carrying its
copyright file in the image, all redistributable.

The cost is not the 1.4 MB. A mirror is a subscription: distroless rebuilds
whenever Debian patches one of those five, and a copy nobody re-syncs pins us to
the CVE while reporting healthy. That experiment has already run twice.
`ghcr.io/hanzoai/alpine:3.22` and `ghcr.io/hanzoai/nodejs:v24.18.0` sit in the
registry with no repo, no `hanzo.yml` and no build that produces them; the first
answers 403 to a pull, the second is amd64 alone. Both are worse than the
upstream they stand in for. Mirror when a job owns the refresh — not before.

## Deploying

This workflow does not deploy. It builds an image and publishes it.

What runs in a cluster is declared in `hanzo/universe`, which cd.hanzo.ai reads:

- Helm services — `charts/app/values/<ns>/<svc>.yaml` (`image.tag`, and
  `image.digest`, which wins over the tag when both are set)
- plain manifests — e.g. `infra/k8s/monitoring/<svc>.yaml`

Change the declaration and cd applies it within one poll. The cluster enforces
this: a `ValidatingAdmissionPolicy` named `cd-owns-the-fleet` rejects a direct
edit, whoever makes it.

  This cluster is reconciled, not edited. A workload changes by changing what
  DECLARES it — the values file cd.hanzo.ai reads — and cd applies it within
  one poll.

## `client:` — one document, eight generated clients

A generated SDK is a **projection** of one API document at one version. This lane
is the only place in the fleet that says how a projection is made, so the eight
client repos (`python-sdk`, `js-sdk`, `go-sdk`, `rust-sdk`, `java-sdk`,
`kotlin-sdk`, `cpp-sdk`, `cli`) stop carrying eight copies of the same eight
lines.

```yaml
client:
  spec: { repo: hanzo-inc/cloud, path: openapi.yaml }  # these are the defaults
  generate: ./scripts/generate.sh        # $SPEC is the fetched document
  version:  'package.json:jq -r .version package.json'   # optional; see below
```

There is deliberately **no `build:`**. The repo already declared how it proves
itself, in `test:`, and that block runs over the regenerated tree — which is
exactly the gate. A second declaration would be one assertion written twice.

It fires on `repository_dispatch: spec-update`, which **hanzoai/cloud sends once
per release**:

```yaml
on:
  repository_dispatch: { types: [spec-update] }
  workflow_dispatch:
```

The coupler is the document, **passed by value at a pinned ref**. The payload
carries `(version, sha, spec_sha256)`; the lane fetches `openapi.yaml` at that
sha and refuses if the bytes hash to anything else — every projection of one
release is generated from one digest. Reading a live host instead would be a lie
about which deploy the client describes.

Three gates, in order:

| gate | refuses |
|---|---|
| digest | a client generated from a different document than its siblings |
| `test:` | a spec change that produces a client which does not compile — **including its examples** |
| `.spec-lock` | is committed beside the code: `ref` + `sha256`, so anyone can ask a client repo *which document are you?* without running a generator |

On a delta — and only after `test:` has passed over exactly those bytes — the
lane commits the projection, bumps the **patch** (derived, never typed: a
projection never earns a minor or a major) and pushes the tag. The repo's own tag
lane publishes it, so the registry credential stays where the publish is.

`version:` says **where this client's version lives**, because that answer is
genuinely different per language:

| value | meaning |
|---|---|
| `"<file>:<command printing it>"` | it lives in a file — rewrite it, commit, tag |
| `tag` | the tag **is** the version (a Go module has nothing to rewrite) |
| absent | CI cannot derive one — the projection is committed and gated, nothing is cut |

The third state is not a gap to fill later. A repo whose version is not `x.y.z`
(a `-alpha.N` gradle build) has no patch for this lane to derive, and guessing
one would tag bytes under a number nobody chose.

Credential: the push goes to the host the run belongs to, with that host's
token. github.com takes the hanzo-platform App's **contents:write** token for
this repository alone (`bin/apptoken`, minted for the push); the forge takes the
org's IAM token. The per-job token is never used: on github.com its
push starts no workflow, so the tag would publish nothing.

## `binaries:` — publish a plugin once, install it everywhere

`images:` ships an OCI image a **cluster** runs. `binaries:` ships an
executable a **running host** installs: a [zip](https://github.com/zap-proto/zip)
plugin, fetched at run time by URL and verified against its SHA-256 before it is
ever made executable. Build it once per OS/arch here; every host picks up the
same bits, and nobody rebuilds the world to ship a plugin.

```yaml
binaries:
  - name: billing
    main: ./cmd/billing              # the Go package; default "."
    platforms: [linux/amd64, linux/arm64]   # this is the default
    ldflags: "-s -w"                 # default
```

`main:` is the zero-config **Go** lane. Every other toolchain uses the same block
with `run:` (the command that builds) and `out:` (the glob of what it produced) —
which is how a repo with no Dockerfile and no Go still publishes an artifact:

```yaml
binaries:
  - name: sdk
    run: npm install && npm run build && npm pack --pack-destination .
    out: "*.tgz"
    image: node:22-bookworm          # the toolchain — see below
```

`image:` names the container the **platform** lane runs `run:` in
(`POST /v1/runner`, one initContainer per entry, in-cluster). Here the toolchain
IS the runner, so this workflow reads past it. It is not a second recipe: both
lanes read the same `binaries:` block out of the same `hanzo.yml` and publish the
same `binaries.json` at the same URL.

Artifacts land under `<name>` in the index regardless of lane; a `run:` entry is
`os: any, arch: any`, because an npm tarball or a wheel is not per-platform and
an index entry that claimed one would be a lie a host acts on.

Built on every push (an arm64 cross-compile that breaks fails the PR that broke
it) and **published on a tag**, after the `test:` gate — a host installs an
artifact unattended, so the tests gate the bits. Each artifact lands on the
GitHub Release for that tag:

```
https://github.com/<owner>/<repo>/releases/download/<tag>/<name>-<os>-<arch>
```

plus `binaries.json` beside them — `{name, os, arch, url, sha256}` for every
artifact, so the bits and the digest that authorizes them ship as one release
and a host reads both from one place. The job summary prints the
`zip.Load(zip.Plugin{URL, Sum})` a host pastes.

Add a top-level `bucket:` and they publish to **hanzoai/s3** instead — same
artifacts, same index, only the url changes:

```yaml
bucket: plugins   # → https://s3.hanzo.ai/plugins/<owner>/<repo>/<tag>/binaries.json
```

Credentials are the `S3_ADMIN_*` names the services already read, pulled from
KMS at run time; a declared bucket with no credential fails the publish rather
than shipping an index whose artifacts are missing. Use it for anything large or
frequent — a GitHub release stores it on a quota we do not own.

Builds are `CGO_ENABLED=0 -trimpath`: the host that installs this runs it on
whatever base image the host is, and the digest must be a function of the
source, not of the checkout path.

## `site:` — a static export, promoted to an immutable release

`images:` ships an OCI image a **cluster** runs; `binaries:` ships an executable
a **host** installs. `site:` ships a static export an **edge** serves — no image,
no CR, no replicas. Building a container so a Go binary can serve `/public` is
the shape this retires.

```yaml
site:
  slug: hanzo-console         # the project on the Sites plane
  dir: out                    # the built export; needs index.html at its root
  build: npm ci && npm run build   # optional; run first
  on: [main]                  # branch gate; tags always publish
```

That is the whole configuration. **There is no credential to provision**: the
bearer is the IAM JWT the workflow already mints from `KMS_CLIENT_ID` /
`KMS_CLIENT_SECRET`, so a repo that can build can publish. CI names no bucket and
no org — the org segment is prepended server-side from the validated principal,
which is what makes the prefix unforgeable.

The export ships through [`bin/site`](bin/site):
`POST /v1/projects/<slug>/deployments` answers with a prefix-scoped, 30-minute
presigned grant, every file goes straight to S3 against it, and the completion
carries the manifest cloud reconciles the prefix against — deleting whatever the
build no longer produces. CI never holds a bucket key.

**One size boundary, and it is the server's.** cloud's public edge caps a request
body at 16 MiB (`GATEWAY_BODY_LIMIT`, `internal/edge/edge.go`) and refuses a
larger POST before any handler runs — answering only `Error when parsing
request`, which names neither size nor cause. So every body either lane posts is
measured against that number *first* and refused *with* it, and the size is
printed on every publish whether or not it is near the limit:

```
release: 116.2 MiB / 627 files; manifest 13.5 KiB of the 16.0 MiB edge limit
```

The release bytes are not what the edge bounds here — they stream per file. What
it bounds is the completion manifest, which grows with the object **count**, so
a full prerender is what walks a site toward the cap. Measured before the
enqueue, so a refusal costs nothing and leaves no deployment open.

[`bin/sitepublish`](bin/sitepublish) is the other transport, and there the zip is
the body, so the cap lands on it directly: it posts the export whole to
`/v1/projects/<slug>/deploy` and promotes it via `/v1/sites/<slug>/publish` into
an **immutable release** whose id digests its object manifest, then re-reads the
release list and refuses unless the release it just published is the one that is
live. Rollback is the same pointer aimed at an older release. Of the 24 built
exports in the estate 22 fit that body; the two that do not (`hanzo.ai`, 27.9 MiB
zipped over 8,536 files, and `trillerfest.com` at 76.7 MiB) can only stream —
`hanzo.ai` is past the server's own 5,000-entry release cap besides.

### `agent:` — an export AI agents can read

One line makes a published site readable by agents, from one definition
([`agent/`](agent/main.ts)) rather than one per site:

```yaml
site:
  slug: docs-hanzo-ai
  dir: apps/docs/out
  agent: docs.hanzo.ai              # the host it is served at, then any opt-outs
```

The site action takes the same value (`agent: hanzo.ai`), or with `sites:` one
`slug=host [flags]` line per site that opts in. A site that names no `agent:`
ships exactly as it was built. Before the smoke check and before anything
publishes, the export gains, each only where the site wrote none of its own:

| file | what it is |
|---|---|
| `<page>.md` | every public page as Markdown (`/` → `/index.md`, `/a/b` → `/a/b.md`, `/models/zen5.8` → `/models/zen5.8.md`): `# Title`, the description as a quote, the page's main content with absolute links, tables and code |
| `<link rel="alternate" type="text/markdown">` | in each page's `<head>`, naming its twin; every other byte of the page is unchanged |
| `robots.txt` | the canonical file (named AI crawlers Allow, `Content-Signal: search=yes, ai-input=yes, ai-train=yes`, Sitemap); a site's own gains only the Content-Signal line inside its first `User-agent: *` group and a Sitemap line it lacks |
| `sitemap.xml` | every public page's canonical URL |
| `llms.txt` | the pages with their twins and where an agent goes next; a site's own gains only a link to `/auth.md` it lacks |
| `/.well-known/api-catalog` | the Hanzo API catalog (RFC 9727) |
| `/auth.md` | how an agent signs in: [`agent/auth.md`](agent/auth.md), one text for every site |

Public means not closed to `*` by the site's robots.txt, not `noindex`, not an
error page (404, 500) and not a framework internal (`_next/`, any `_` or `.`
segment). A site opts out of a piece, with its reason in a comment beside the
line: `--no-twins --no-links --no-robots --no-sitemap --no-llms --no-catalog
--no-auth`. `--skills <dir>` writes `/.well-known/agent-skills/index.json`
(agent-skills-discovery v0.2.0) from a directory of `SKILL.md` files.

It runs on the runner's Node (22.18 or later, type stripping, no build step),
installs `turndown` and its parser from `agent/package-lock.json`, and spreads
the pages over at most eight threads (`--jobs`).

`node agent/sweep.ts <host> [--from <file>]` fetches every URL a live site's
sitemap.xml and llms.txt name, and every URL or path in a `--from` file (a
redirect table's sources), as ClaudeBot, Meta-ExternalAgent and Googlebot, six
at a time, and prints each one that does not end 2xx with the file that linked
it. Exit 1 when any failed.

### `sourcemaps:` — readable browser errors, private source

One line stamps the build with its release and keeps its sourcemaps off the
edge:

```yaml
site:
  slug: hanzo-app
  dir: dist
  sourcemaps: true                  # or the path it is served under: /post
```

A site that names it is built with its git sha in `HANZO_RELEASE`,
`VITE_HANZO_RELEASE`, `NEXT_PUBLIC_HANZO_RELEASE` and `PUBLIC_HANZO_RELEASE`, so
the bundle can stamp it on every error it reports (`@hanzo/event` reads
`NEXT_PUBLIC_HANZO_RELEASE`; a Vite app passes `import.meta.env.VITE_HANZO_RELEASE`
as its `release`). After the build and
before the smoke check, [`bin/sourcemaps`](bin/sourcemaps) uploads every script's
`.map` to cloud (`PUT /v1/event/sourcemaps`, keyed by that release and the path
the script is served at; a script is paired with the map its `sourceMappingURL`
comment names, so Turbopack maps hashed apart from their scripts go up too), then removes every `.map` from the export and drops
the `sourceMappingURL` comment that named it. Cloud maps that release's error
frames back to the original file and line when it ingests them, before it
groups them, so one fault keeps one issue across deploys; the maps are kept in
the org's storage and never served.

No secret is added. The upload uses the org identity the run already minted —
on GitHub, the run's ID token exchanged for the org's CI application (the job
grants `id-token: write`); on Hanzo Git, the org's client. An upload that fails
is a warning and the publish goes on; the maps are removed either way. Build
with external maps (Vite `build.sourcemap: 'hidden'` or `true`, Next
`productionBrowserSourceMaps: true`): an inline map publishes the source with
the script, and the step warns when it finds one. A site that names no
`sourcemaps:` builds and ships exactly as before.

## Runners — our fleet or your own

By default the build runs on the **Hanzo `git-runner` fleet** on git.hanzo.ai
(we run it; metered as build minutes) — the only pool that serves the default
`hanzo-build-linux-amd64` label. To run on **your own** self-hosted runners,
pass their labels:

```yaml
    uses: hanzoai/ci/.github/workflows/build.yml@v2
    with:
      runner: '["self-hosted","my-pool","linux","amd64"]'
    secrets: inherit
```

### Stages

One run walks these stages in order. A pull request (any `pull_request*` event,
fork or not) stops at `sign`; only a release-authorized run continues.

| stage | where | pull request | release |
|---|---|---|---|
| build | `test` / `test-amd64`: toolchains, `binaries:` cross-compile | yes | yes |
| test | `test`: hanzo.yml `test:`, invariants | yes | yes |
| security | `test`: commit-message and structural gates | yes | yes |
| package | `cicd`, Build step: image built from the same Dockerfile, args and secrets | candidate, one native arch, OCI archive on the runner | pushed, all platforms |
| sign | same step: SBOM + max-mode provenance attached | yes | per the build door / buildx |
| release-authorization | step `Release authorization`, `HANZO_CI_RELEASE` | `candidate` | `release` |
| publish | registry login, build door, client tag, PyPI, sites | never | yes |
| deploy | site publish, universe pins printed for the human | never | yes |
| live acceptance | `verify` (hanzo.yml `verify:`) | never (needs a release) | yes |

A candidate's identity is `<repo>:sha-<full 40-hex commit>`; it is written to
an OCI archive on the runner and **pushed nowhere**: no restricted staging
registry exists (the cluster registry is read-only, `oci.hanzo.ai` mirrors
ghcr, ghcr is the release registry). The digest is in the job summary.
No semver, tag or pin moves, and no push credential is logged in.

Release is authorized by a non-PR event (a push, a tag, a dispatch is made by
an identity with write access: a tag still names the version) and the org or
repo variable `HANZO_CI_RELEASE` not being `false`. Set it `false` to freeze
publishing for a repo or the org.

### Pull requests from forks

A pull request whose head repository is not the caller's own (a fork, or a
head that was deleted) runs its tests on `ephemeral-linux-<arch>`: a label only
the platform's one-job sandboxed runners advertise, so no host runner and no
`runner:` of your own ever receives it. It reads no credential (no KMS login, no
GitHub App token, no Go cache), skips the advisory leg, and runs no publish job — no
build door, no registry. Pull requests from branches of the repository itself
are unchanged. The org setting that holds a fork's run until a maintainer
approves it is the other half; hanzo.yml `fork-is-sandboxed` pins this one.

## Delegate the build (skip runner buildx)

By default the build runs buildx **on** the runner. To instead hand the build to
the fabric's build door — `POST /v1/build` on **api.hanzo.ai**, which launches a
BuildKit Job in-cluster and pushes the image — pass `mode: delegate`:

```yaml
    uses: hanzoai/ci/.github/workflows/build.yml@v2
    with:
      mode: delegate
    secrets: inherit
```

The job gates the commit exactly as it always does, then POSTs each image in
`hanzo.yml` to that one door and exits in **seconds** — no runner buildx, no
runner-side publish, no runner-side deploy. It is the same door this pipeline
already names as the publisher for `binaries:`, and it needs **no secret of its
own**: it presents this org's IAM identity, which the KMS login in the same job
already mints from `KMS_CLIENT_ID` / `KMS_CLIENT_SECRET`. The build states the
repository, the commit this run gated, the output image and the Dockerfile; the
organization is the door's to read off that identity, so there is no field for
one and nothing for a caller to get wrong. The door builds only into the
registry namespaces that org owns — hanzo: `ghcr.io/hanzoai`, `hanzo-inc`; lux:
`ghcr.io/luxfi`, `lux-cpp`, `lux-gpu`; zoo: `ghcr.io/zooai` — and refuses every
other, whoever asks.

Two declarations the door cannot express, and the lane refuses each before it
POSTs rather than publishing an image that is not the one the repo asked for:
`build_secrets` (it mounts no KMS) and a `context` below the repository root (its
context is the whole repository at one commit).

`platforms:` is the reason to delegate rather than a reason not to. The door
schedules a build per architecture and the cluster holds a node of each, so this
is the lane that produces a two-manifest index without emulating anything. The
POST carries the list, and `image` is the ref every platform shares:

```json
{ "repo": "...", "sha": "...", "dockerfile": "Dockerfile",
  "image": "ghcr.io/<org>/<repo>:sha-<short7>",
  "platforms": ["linux/amd64", "linux/arm64"] }
```

One ref, one index, every declared platform under it — which is why the sha- tag
loses its architecture suffix as soon as there is more than one (`bin/imgtags`).
A door that builds fewer than the list publishes an index the lane then refuses,
because `bin/imgplat` reads the manifest back before the run goes green.

`mode: buildx` (the default) is unchanged — existing repos keep running buildx on
the fleet runner, so delegation is strictly opt-in.

## Credentials

The only GitHub secrets a repo sets are `KMS_CLIENT_ID` / `KMS_CLIENT_SECRET`
(plus the `KMS_WORKSPACE` repo variable), held once per GitHub org. They are that
org's own CI identity: the IAM service application `<org>-ci` — `hanzo-ci` for
the hanzo* orgs, `lux-ci` for luxfi, `zoo-ci` for zooai — whose secret lives in
KMS at `<org>/iam/clients/<org>-ci`. A token minted from it names that org and
no other, so a repo's CI reads its own org's secrets and publishes into its own
org's registry. Everything else — the GHCR push token,
the cluster kubeconfig, `HANZO_GIT_TOKEN` — is pulled from KMS (`kms.hanzo.ai`,
Universal Auth) at run time. No long-lived registry or cluster credentials live
in GitHub.

`HANZO_GIT_TOKEN` is git.hanzo.ai's, and only the reads the per-job token cannot
serve name it: a private repo this run does not belong to (`hanzoai/openapi`, a
sibling Go module) and the client lane's push past a protected branch. Everything
else on that host — the tools clone of public `hanzoai/ci` — rides the per-job
token and needs nothing sealed. It is not interchangeable with `GIT_TOKEN`, which
is github.com's.

### GitHub: an hour-old token, from the App

Git and the GitHub API are authenticated as the platform's GitHub App
(`hanzo-platform`), never with a personal access token. `bin/apptoken` reads
`platform/GITHUB_APP_ID` and `platform/GITHUB_APP_PRIVATE_KEY` (env `prod`) from
KMS with the IAM token the run already holds, signs the App JWT, and mints an
installation token for the permissions and repositories the caller names:

| Need | Token | Where |
|---|---|---|
| Clone private repositories and fetch private Go modules (`gh_token` in buildx) | `GIT_TOKEN`: the repository owner's installation, `contents:read` | the step after the KMS login |
| Private modules of another owner (the runner's Go gates) | that owner's installation, `contents:read` | the Go gate, one per owner `go.mod` names |
| Push the client lane's commit and tag; write a release | `contents:write` on this repository alone | minted in the step that pushes |

An installation belongs to one account, so a token for one owner reads nothing of
another's. The identity needs a KMS grant for exactly those two keys, and the App
must be installed on the owner (`GET /repos/<owner>/<repo>/installation`).

**ghcr.io is the exception.** It authenticates a personal access token (classic)
or the job's own `GITHUB_TOKEN` and no installation token (GitHub Docs, "Working
with the Container registry"). So the one remaining GitHub secret in KMS is
`GITHUB_TOKEN`, a classic PAT with `write:packages`, exported as `GHCR_TOKEN`; it
signs in to a registry and does nothing else. The step after the login switches to
the cluster's `buildx-ghcr-auth` credential when the run holds a kubeconfig.

## Reading a failed run

The forge's API is at **`/v1/`**, not `/api/v1/` — an unauthenticated `/api/v1/`
call answers `Not found`, which reads like a missing repo rather than a wrong
path, and sends people looking for a permissions problem they do not have.

Three ids are in play and only one of them fetches a log. The number in the run
URL is a **run index**; `/actions/tasks` returns a **task id**; the thing
`/actions/jobs/{id}/logs` wants is a **job id**, which appears in neither. Get it
from the run's job list:

```sh
H="Authorization: token $FORGE_TOKEN"
B=https://git.hanzo.ai/v1/repos/<org>/<repo>/actions

curl -s -H "$H" "$B/tasks?limit=5"            # run_number, status, head_sha, url
curl -s -H "$H" "$B/runs/<run>/jobs"          # -> the JOB ids
curl -s -H "$H" "$B/jobs/<job>/logs"          # the log
```

A run has one job row per attempt and only the last carries a log; the others
answer `404`, so walk the list rather than taking the first.

The log interleaves each step's **script source** with its output, so grepping
for `::error::` mostly finds unfired `echo` lines inside the shell being run.
The step that actually failed is the one marked `❌  Failure - Main <step name>`:

```sh
sed 's/\x1b\[[0-9;]*m//g' job.log | grep -nE '❌|✅  Success - Main|⭐ Run Main'
```

Two failures worth knowing because the message names neither cause:

- **`destination path '/tmp/ci' already exists`** — a `test:` step cloning
  `hanzoai/ci` for a tool. It is already cloned: `RUNNER_TEMP` is `/tmp` on the
  fleet, so the pipeline's own tools checkout *is* `/tmp/ci`, exported as
  `$CI_HOME`. Use `$CI_HOME/bin/<tool>`. And check first whether the tool is
  already run for you — `certclaims`, `ignoretracked`, `modsize`,
  `conflictmarkers` and `vendormark` all run in `Structural invariants` against
  every caller, so declaring one again is a second home for one fact.
- **`This project is configured to use <x> of pnpm. Your current pnpm is <y>`** —
  corepack reads `packageManager` from the package.json in the *current*
  directory. A repo whose package.json is in a subdirectory and whose `run:`
  says `pnpm --dir sub` executes from the root, where there is none, so corepack
  provisions its default and pnpm then refuses the pin it finds. `cd sub` first.

## Platform-native

`hanzo.yml` is also read by platform.hanzo.ai: a repo on the platform webhook
needs **only** `hanzo.yml` — the platform builds it in-cluster and rolls it out, no
workflow file at all. This reusable is the GitHub-Actions path for repos that
trigger through GitHub instead of the platform.
