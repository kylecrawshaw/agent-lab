# Contributing to agent-lab

Thanks for helping. agent-lab is a small lab for running AI agents on
Kubernetes with [kagent](https://kagent.dev) and Agent Substrate on minikube.
Please read the [Code of Conduct](CODE_OF_CONDUCT.md) first. Security issues
go through [SECURITY.md](SECURITY.md), not public issues.

## Prerequisites

You do not need a cluster to contribute most changes. What you need depends
on what you touch:

| Tool | Needed for |
|---|---|
| Go (version in each `go.mod`) | Go code and `make test` |
| `kubectl` | `make test` renders kustomizations with `kubectl kustomize` (no cluster connection needed) |
| `shellcheck` | `hack/*.sh` (`make test` skips it with a notice if missing; CI runs it) |
| Docker, minikube, Helm, Tilt, kagent CLI, `jq`, `curl` | running the lab itself; see the [README](README.md#prerequisites) |

`make preflight` checks the full lab toolchain (including the cluster tools).
You only need it if you are going to run the lab.

## Testing without a cluster

`make test` mirrors what CI runs, and needs no cluster:

- `go test -race` and `go vet` in `triggers/bridge`, `company/mcp-kb`,
  `company/mcp-studio` and `tools/skillpack`
- `shellcheck` on `hack/*.sh`, and `bats test/hack` when bats is installed
- `make skills-check`, which fails if `skills/` and the pinned digest disagree
- `kubectl kustomize` renders of every kustomization

Run it before opening a pull request. CI also runs `gofmt -l .` per module
and CodeQL, `govulncheck` and dependency review (`security` workflow).
Run `gofmt -w` on Go files you change.

## Which changes need a cluster

| You change | Verified by | Cluster needed? |
|---|---|---|
| Go code in `triggers/bridge`, `company/*`, `tools/skillpack` | unit tests (`make test`) | No |
| `hack/*.sh` | `shellcheck` and `bats test/hack` (`make test`) | No for lint and the bats tests; yes to exercise the scripts for real |
| Kustomize / manifests under `agents/`, `platform/`, `triggers/`, `company/` | `kubectl kustomize` render | No to render; yes to confirm they apply and agents behave |
| Agent prompts, tools and connectors | `make invoke` against a running lab | Yes (and a model API key, and real keys for connectors) |
| `skills/` | `make skills`, then try the skill with an agent | Digest: no. Behaviour: yes |
| Slack manifest / slack-bot behaviour in Slack | a Slack app you create | Yes |

If you could not run something, say so in the pull request. "Rendered with
kustomize, not applied to a cluster" is a perfectly good statement.

## Editing skills

After you edit anything under `skills/`, run:

```bash
make skills
```

This re-packs the library and rewrites
`agents/skills-library/skills-digest.yaml`. Commit that file in the same
pull request. (No registry push happens; Tilt pushes when you run the lab.)

## Pull requests and commits

- Keep a pull request to one change; small is easier to review.
- Branch from `main` and open the pull request against `main`.
- Write commit subjects in the imperative, short, and explain *why* in the
  body when it is not obvious ("Poll PR checks instead of waiting on webhooks").
- Update the README or the relevant folder README when you change behaviour.
- Adding an agent, skill, connector or trigger? See [docs/recipes.md](docs/recipes.md) and, for skills, [docs/skills-review.md](docs/skills-review.md).
- Add or update tests for Go changes.
- Fill in the pull request template: say what you ran and what you did not.
- CODEOWNERS requests review automatically; CI must pass before merge. See
  [docs/maintainers.md](docs/maintainers.md) for the branch protection settings.

## No real secrets or company data

- Never commit tokens, keys, passwords, `.env` files or kubeconfigs. `.env`
  is gitignored; keep it that way. See the
  [README](README.md#model-api-keys) for how keys reach the cluster.
- Use sandbox/test accounts for Stripe, Linear and GitHub.
- The "Acme" handbook and skills are fictional. Do not paste real company
  documents, customer data or personal information into issues, pull
  requests or the handbook.

## Licence

By contributing you agree that your contribution is licensed under the
[Apache License 2.0](LICENSE), the same as the project.
