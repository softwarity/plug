# Releasing plug

Notes for whoever cuts a release. The user-facing documentation is the
[site](https://plug.softwarity.dev/); this file is the part that only a
maintainer needs, and that would otherwise live in somebody's memory.

## Cutting a release: approve the green run

Every CI run on `main` ends on a job named "Release (approve to publish)",
waiting on the `release` environment. Nothing is released until somebody
approves it, in the run's page (Review deployments) or from a terminal:

```bash
gh run list -R softwarity/plug --branch main --status waiting
gh api -X POST repos/softwarity/plug/actions/runs/<run-id>/pending_deployments \
  -F 'environment_ids[]=<env-id>' -f state=approved -f comment=minor
```

`<env-id>` is the `release` environment's id:
`gh api repos/softwarity/plug/environments --jq '.environments[] | select(.name=="release") | .id'`.
It goes with `-F`, which sends it as a number: with `-f` the API answers that it
is not an integer and approves nothing.
The job takes about ten minutes, and its summary names the images and the tag.

The bump rides in the approval's comment: empty is a patch, `minor` or `major`
say so. Approving releases the build that run tested, in this order: the two
images are rebuilt from that commit with the version compiled in and pushed by
digest, with no name; they are checked for the stamp and signed; release-flow
writes the notes under their version, and the version commit and its tag reach
`main` in one atomic push; the digests are then given their names (`x.y.z`,
`x.y`, `x`, `latest`, and the `-hosted` ones); the GitHub Release is created
last. Nothing can be pulled by name before the tag exists, so a job that stops
before the push has published nothing and can simply be approved again on a
new run. The version commit is pushed with `[skip ci]`: it changes one
Markdown file and would otherwise start a pipeline that republishes the same
tags and cancels the release job mid-way.

#### A release that stopped after its tag

Past the push the job does not give up easily: the names are put and read
back up to five times over two minutes, and whether the tag reached `main` is
asked of the remote, so a job cancelled during the push still names what it
tagged. If it stops all the same, its last step says where the release stands,
in the run's summary, and there are two states:

- **Tagged, not named**: the images are in the registry by digest, signed, and
  no name points at them. The step prints the two
  `docker buildx imagetools create` commands that put the names on the digests
  it built; run them logged in to Docker Hub, then create the GitHub Release.
- **Tagged and named, no GitHub Release**: the site was not redeployed and
  Meerkat was not told. Create the release for the tag from its section of
  `RELEASE_NOTES.md`:
  `gh release create vX.Y.Z --verify-tag --title vX.Y.Z --notes-file <its notes>`.
  The site and Meerkat follow from it.

Never run the job again to finish a release: with the version commit at the
head of `main` it would cut the next version, and it refuses to start for
that reason.

Not approving costs nothing: the next push to `main` cancels the waiting run.
A run whose commit says `[skip release]` offers no release. Release notes
pushed with `[skip ci]` after the run do not block it: the job accepts a
`main` that moved by `RELEASE_NOTES.md` alone and takes the notes from there.
Any other difference, code pushed without a pipeline, makes it refuse: start a
new run on `main` and approve that one.

The tag lands on the notes commit, one step after the commit that was tested,
which is the one the images' `revision` label names. The compiled sources are
the same.

### What the environment needs (once, in the repository settings)

Settings > Environments > New environment, named exactly `release`:

- Deployment protection rules: **Required reviewers**, the maintainer(s) who
  may release, with **Prevent self-review** left unchecked (the reviewer is
  also the one who pushed, by design) and no wait timer. Without a reviewer the job's first step stops with "nobody
  approved this release": GitHub creates an unprotected environment the first
  time a job names one, and an unprotected one would release every push.
- Deployment branches: `main` only.
- Environment variable `RELEASE_APP_ID` and environment secret
  `RELEASE_APP_PRIVATE_KEY`: a GitHub App installed on this repository with
  Contents read and write, the same App the other Softwarity repositories
  release with. The App needs no webhook and no other permission. It must be
  installed on `meerkat` too: once the release exists, the job tells Meerkat
  with a `repository_dispatch` (a token for that repository, Contents write).
  That step never fails the release, so an App missing there goes unnoticed
  until Meerkat's daily run catches up. The job mints a one-hour token from it to push the version
  commit and the tag and to create the Release. Keeping the key on the
  environment is the point: it reaches the approved job and no other.

`PLUG_RELEASE_KEY` stays a repository secret, and `DOCKERHUB_USERNAME` and
`DOCKERHUB_RW` organization secrets: the CI builds need them before any
approval. Nothing is published to
GitHub Packages, so no packages permission is involved.

One more environment is involved, `github-pages`: the documentation site
redeploys on `release: published`, a run whose ref is the TAG, so that
environment must allow tags `v*` as well as `main` (Settings > Environments >
github-pages > Deployment branches and tags). Without the tag rule the deploy
is refused ("Tag "vX.Y.Z" is not allowed to deploy to github-pages") and the
site keeps showing the previous version, since the version
commit itself is pushed with `[skip ci]` and starts no deploy.

### What protects main and the version tags (two rulesets)

Settings > Rules > Rulesets, both active:

- **`main: no force-push, no deletion`**, on `refs/heads/main`: a push that
  rewrites main, or deletes it, is refused, for everybody. It asks for no pull
  request: an ordinary push to main goes as before. Rewriting history on
  purpose means disabling this ruleset for the time it takes.
- **`v* tags: the release job only`**, on `refs/tags/v*`: creating, moving or
  deleting a version tag is the release App's alone (it is the ruleset's one
  bypass actor, by its App id, the `RELEASE_APP_ID` of the `release`
  environment). A tag is the point of no return of a release and nobody puts
  one by hand; an App replaced by another one must be put in that list, or the
  job's push of the version commit and its tag is refused, with nothing
  published.

## The release signing key

plug runs the core with the privilege it holds: root on macOS, `CAP_SYS_ADMIN`
on Linux. The core is fetched from the agent, and which agent is asked is chosen
by whoever launches plug (`-H`, or a `host =` line in a profile the user owns).
So the bytes that get executed as root come from a party the attacker can pick.

A digest cannot close that, because the same party announces it. Only a signature
made with a key that party cannot reach does. That key is the release key.

### Where it lives

| Where | What | Why |
|---|---|---|
| `cli/keys/release_ed25519.pub` | public half, committed | compiled into every plug binary with `go:embed`; this is the trust anchor, and it has to be somewhere the attacker cannot write |
| GitHub secret `PLUG_RELEASE_KEY` on `softwarity/plug` | private half, base64 | the only place CI reads it. `_docker.yml` passes it to the image build as a BuildKit **secret mount**, never a build-arg: a build-arg is recorded in the image history and readable by anyone who pulls |
| Your own vault, outside GitHub | private half | see below, this one is not optional |

**A GitHub secret is write-only.** Once set it can never be read back, by you or
by anyone. If the secret is your only copy, you have no copy. Keep the private
half in a password manager or an offline vault as well.

### Setting it

```sh
gh secret set PLUG_RELEASE_KEY --repo softwarity/plug < release_ed25519.key
```

The file is base64 of the 64-byte ed25519 private key, one line.

### What a build does with it

`agent/Dockerfile` mounts it for the length of one `RUN` and calls
`cli/cmd/plug-sign`, which writes a `.sig` next to each `plug-<os>-<arch>`
binary. The download account (`agent/download.go`) then answers `sig=` alongside `sha256=` on the
`digest` verb, and the launcher verifies it before executing the core, on a
cache hit as well as on a download, and before `plug update` overwrites plug
itself.

A build with no key mounted signs nothing and says so: that is the normal case
for a local `docker build` and for a fork, and the launcher refuses an unsigned
core, as it refuses an unsigned launcher or WinTUN DLL on `plug update` (the same
`plug-sign` step signs the DLLs, served by `digest wintun`). A release build that took that path silently would publish an
image whose CLI refuses to run, so the message it prints is worth grepping for
if a release ever looks wrong.

### If it is lost or stolen: replace it

**One key at a time.** There is no spare, and that is a decision rather than an
omission. A list of trusted keys makes recovery from a lost key cheaper, and
makes recovery from a stolen one worse: the stolen key keeps working until
somebody deliberately deletes its line. With a single key, replacing it and
revoking it are the same act, and there is no second step to forget.

The procedure is the same either way:

1. Generate a new pair.
2. Put the public half in `cli/keys/release_ed25519.pub`, replacing the old one.
3. `gh secret set PLUG_RELEASE_KEY` with the new private half.
4. Release.

**Every CLI already installed stops working at that point**, immediately: a
signature that does not verify is refused, and there is nothing that tolerates
it. Those CLIs print the reinstall command and their users run it. That is the accepted cost, and it is why the failure message is worth keeping
accurate.

This works because an install checks the new binary against the key that binary
carries, not against the one a plug already installed carries. The installer asks
the plug it has just written to verify its own bytes (`plug verify-release`)
before it grants it any privilege: after a key change that plug holds the new
key and was signed with it, so a reinstall goes through.

Be exact about what that check is worth. It stops the honest failures: an image
built without the release key, bytes damaged on the way, a file in the image that
is not the one the release signed. It cannot stop an agent that lies on purpose,
since that agent serves both the binary and the installer that checks it, and
that is accepted: installing is an act aimed at a host the user typed, while they
are watching. Fetching the core is the opposite: automatic, invisible, at every
launch, from an address read out of a profile file that any code running as the
user can rewrite, and it is checked against the key of the launcher already on
the machine. That is the check a key change breaks, and the reinstall is what
repairs it.

### No grace period

A signature is required, always. There is no date after which it starts mattering
and no version below which an unsigned core is tolerated, because every value
such a rule could read is announced by the party being checked: an agent that
wanted the tolerant branch would claim whatever bought it.

It costs nothing to anyone who has not moved. An old CLI never asks for a
signature, so an untouched CLI/agent pair keeps working exactly as it did. The
only pair this refuses is one where half has already been updated, and there the
answer is to update the other half.

One consequence to know when cutting the first signed release: the e2e update
cells drive `plug update` against an agent on the PREVIOUS release, which is
unsigned until that previous release is itself a signed one. That is a one-cycle
condition and it clears by itself.

## Re-running a red CI

Start a new run, `gh workflow run ci.yml --ref main -R softwarity/plug`, so the
red one keeps its history. Never `gh run rerun --failed`.

The e2e legs reach clusters dispatched by a separate job, under names carrying
the run ATTEMPT. `--failed` re-runs only what failed, that dispatch job is not
among them, and the new attempt's legs then look for clusters nobody created.
They all report that the cluster never became reachable, which reads like broken
infrastructure and is really a re-run that could not have worked. It cost an hour
once; the same words are in ci.yml beside the line that builds the name.

## The other secrets this repo uses

- `DOCKERHUB_USERNAME` / `DOCKERHUB_RW`: the account images are pushed as.
  Declared explicitly by `_docker.yml` and passed by name, never inherited.
- `RELEASE_APP_PRIVATE_KEY` (secret) and `RELEASE_APP_ID` (variable), both on
  the `release` environment: the GitHub App the release job writes the
  repository with (version commit, tag, GitHub Release). They exist only for
  the approved job.
- `TAILSCALE_CLIENT_ID` / `TAILSCALE_CLIENT_SECRET`: the OAuth client the clusters
  and the e2e legs join the CI tailnet with (`tag:ci`).
