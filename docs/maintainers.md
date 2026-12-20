# Maintainer notes

Settings that live in the GitHub UI rather than in the repository. Nothing here
is applied by a file in the repo; a maintainer has to set it. Recommended
values, not requirements.

## Branch protection for `main`

Settings → Branches → add a rule (or a ruleset) for `main`:

- Require a pull request before merging; require 1 approval.
- Require review from Code Owners (see [`.github/CODEOWNERS`](../.github/CODEOWNERS)).
- Dismiss stale approvals when new commits are pushed.
- Require status checks to pass, and require branches to be up to date. Pick
  the checks from the list GitHub offers after the workflows have run once,
  since the exact names come from the workflow files:
  - `test`: `go (<module>)` for each module, and `skills-digest`
  - `lint`: `go (<module>)`, `shellcheck`, `kustomize`
  - `security`: `govulncheck (<module>)`, `dependency-review`, and CodeQL
  - `images`: `build (...)` runs only when image sources change, so do not
    make it required unless you want PRs that touch other paths to wait for it.
- Block force pushes and deletion of `main`.
- If you are the only maintainer, GitHub will not let you approve your own
  pull request; either leave "require approval" off or add a second
  maintainer.

## Security features to switch on

Settings → Code security:

- Private vulnerability reporting (`SECURITY.md` relies on it).
- Dependabot alerts and security updates (version updates are configured in
  [`.github/dependabot.yml`](../.github/dependabot.yml)).
- Secret scanning and push protection.
- CodeQL results from [`security.yaml`](../.github/workflows/security.yaml)
  show up here; the workflow needs `security-events: write`, which it declares.

Settings → Actions → General: set the default `GITHUB_TOKEN` permission to
read-only. The workflows declare what they need.

## Pinned actions and images

Third-party actions in `.github/workflows/` are pinned to commit SHAs with the
tag in a trailing comment; Dependabot (`github-actions`) proposes updates.
When adding an action, resolve the tag to a commit with
`git ls-remote --tags https://github.com/<owner>/<repo>.git '<tag>*'` and, for
annotated tags, use the `^{}` (peeled) commit.

**TODO: Docker base images are not digest-pinned.** The three Dockerfiles use
`golang:1.27` and `gcr.io/distroless/static-debian12:nonroot`, and the cluster
manifests use tags such as `grafana/alloy:v1.23.0`. The digests could not be
verified when this was written, so nothing was pinned. To pin one:
`docker buildx imagetools inspect <image:tag>` and write
`image:tag@sha256:...`. Dependabot's `docker` ecosystem will then keep
Dockerfile digests current.

## Stacked pull requests

If a change is split into a stack, merge the bottom pull request first, then
retarget the next one to `main` (GitHub does this automatically if the merged
branch is deleted) and re-run its checks.
