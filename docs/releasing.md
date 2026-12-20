# Releasing

## Versioning policy

agent-lab follows [Semantic Versioning](https://semver.org/). The project has
no tagged release yet, so it is in the `0.y.z` range, where:

- a **minor** bump (`0.y.0`) may change anything below;
- a **patch** bump (`0.y.z`) is for fixes that should not require changes from
  people who deploy or fork the lab.

From `1.0.0` on, breaking changes need a **major** bump. What counts as the
public surface:

- container image names and tags (`company-kb`, `design-studio`,
  `trigger-bridge`; see [published-images.md](published-images.md));
- the bridge's HTTP endpoints and the `rules.yaml` and slack-bot config formats;
- `make` targets and `hack/` script flags documented in the README;
- the kustomize entry points (`agents`, `company`, `triggers/*/deploy`, ...).

Not part of it: the example prompts, the fictional Acme handbook and skills,
and the pinned versions of kagent and Agent Substrate (changing those is
recorded in the changelog but is not by itself a breaking change).

Pre-release tags such as `v0.2.0-rc.1` are marked as pre-releases.

## Where the version lives

Only in git tags. No file in the repository holds the project version, so
there is nothing to bump besides the changelog. (`KAGENT_VERSION` in
`hack/lib.sh` is the kagent dependency, not this project's version.)

## Cutting a release

1. Make sure `main` is green (`test`, `lint`, `security`).
2. In a pull request, move the `[Unreleased]` entries in
   [CHANGELOG.md](../CHANGELOG.md) under a new `## [X.Y.Z] - YYYY-MM-DD`
   heading, leave a fresh empty `[Unreleased]`, and update the link
   references at the bottom. Merge it.
3. Tag the merge commit and push the tag:

   ```bash
   git switch main && git pull
   git tag -a vX.Y.Z -m "vX.Y.Z"
   git push origin vX.Y.Z
   ```

4. Two workflows start on the tag:
   - `images` publishes `ghcr.io/kylecrawshaw/agent-lab/<image>:X.Y.Z` and
     `:X.Y`;
   - `release` rejects tags that are not SemVer and creates the GitHub release
     with generated notes (marked pre-release if the tag has a `-` suffix).
5. Check both finished, and paste the changelog section into the release notes
   if you want them to read better than the generated ones.
6. First release only: set each GHCR package's visibility to public if clusters
   should pull without a secret (see [published-images.md](published-images.md)).

A bad tag: delete the release and the tag (`git push --delete origin vX.Y.Z`),
fix, and tag again. Published image tags cannot be un-published by this
process; prefer a new patch release.
