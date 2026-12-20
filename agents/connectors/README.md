# Connector agents

Each folder adds one hosted MCP server and one agent that uses it for a team
outside engineering. They are off until you put the key in `.env`; Tilt then
stores it as a Secret and applies the folder.

| Folder | MCP server | Agent | For | Key in `.env` |
|---|---|---|---|---|
| [`stripe/`](stripe/stripe.yaml) | `https://mcp.stripe.com` | `revenue-analyst` | Finance: MRR, churn, failed payments, refunds | `STRIPE_API_KEY` |
| [`linear/`](linear/linear.yaml) | `https://mcp.linear.app/mcp/readonly` | `project-coordinator` | Ops and program managers: status updates from issues and projects | `LINEAR_API_KEY` |
| [`linear/identity/`](linear/identity/kustomization.yaml) | the access broker's gateway, which calls `https://mcp.linear.app/mcp/readonly` as the person | `project-coordinator` | The same, each person seeing their own Linear | `LINEAR_PER_USER=1` with `LAB_IDENTITY` (no key) |
| [`github/`](github/github.yaml) | `https://api.githubcopilot.com/mcp/readonly` | `release-notes-writer` | Marketing and support: customer-facing release notes from merged PRs | `GITHUB_TOKEN` |
| [`github/`](github/coder.yaml) | the same, plus `https://api.githubcopilot.com/mcp/` for writes | `coder` | Engineering: a coding agent that opens pull requests | `GITHUB_TOKEN` with write access |
| [`github/`](github/pr-checks.yaml) | the read-only endpoint | `pr-checks-watcher` | Engineering: reports all checks on a repository's open pull requests, polled by the bridge's `polls:` rule (see [triggers](../../triggers/README.md)) | `GITHUB_TOKEN` with Checks and Commit statuses read |

Each agent also gets the company handbook tools and skills from the Acme
library, so for example the release notes come out in the brand voice from
[`skills/acme/brand-voice`](../../skills/acme/brand-voice/SKILL.md).

```bash
make invoke AGENT=revenue-analyst PROMPT="Which payments failed this week, and why?"
make invoke AGENT=project-coordinator PROMPT="Write this week's update for the Mobile project."
make invoke AGENT=release-notes-writer PROMPT="Draft release notes for the PRs merged in owner/repo since Monday."
make invoke AGENT=coder PROMPT="In owner/repo, fix the typo in the README's install section and open a pull request."
```

In Slack, use the `revenue:`, `projects:`, `releases:` and `code:` aliases.

The GitHub agents are also sub-agents of the concierge while `GITHUB_TOKEN` is
set, so a plain question in Slack reaches them. A connector opts in with a
[`concierge.yaml`](github/concierge.yaml) in its folder, which Tilt merges
into the concierge's tools and prompt. `release-notes-writer` joins as a
sub-agent, inside the concierge's runtime. `coder` stays a separate agent: the
concierge starts a Session on it with the kagent API's `invoke_agent` tool, so
it still runs on the Claude harness with its shell and git, and its Session
and approval prompts appear under `coder` in the kagent UI.

## The coding agent

[`coder`](github/coder.yaml) is the one agent here that does not run on
kagent's own runtime. Its `harnessRef` is `claude-default`, so it runs as
Claude Code inside the sandbox, with a shell, file tools and git as well as
the MCP tools.

- **Reading** goes through GitHub's read-only MCP endpoint, or a
  `git clone` of a public repository (an `EgressPolicy` allows
  `https://github.com`; no token is attached to git).
- **Writing** goes through the full MCP endpoint, bound to seven tools
  (`create_branch`, `push_files`, `create_pull_request` and so on), each with
  `requireApproval`. A run pauses at every one until you approve it in the
  kagent UI. The prompt forbids commits to the default branch and merges.
- **The token** needs Contents and Pull requests read/write on the
  repositories it may change. A read-only token still lets it review code.
- **The model** must speak the Anthropic API. `claude-openrouter` in the same
  file reaches Claude through OpenRouter's Anthropic-compatible endpoint with
  `OPENROUTER_API_KEY`; with an Anthropic key, use
  [`agents/models/anthropic.yaml`](../models/anthropic.yaml) instead.
- **Limits.** The sandbox has git but no compilers or interpreters, so the
  agent cannot build or test what it writes, and it says so.

## How the key reaches the server, and not the model

`hack/secrets.sh` writes `Authorization: Bearer <key>` into a Secret
(`kagent/mcp-stripe` and so on). The `RemoteMCPServer` reads the header from
the Secret with `headersFrom`. kagent keeps the value out of the agent's
compiled config and binds it to the MCP server's address in the egress policy,
so the header is attached to requests to that server only. The model never
sees the key, and the sandbox can only reach the hosts kagent inferred from
the agent's tools and model.

## Linear as the person asking

With `LAB_IDENTITY` and `LINEAR_PER_USER=1` in `.env`, Tilt applies
`identity/agents/connectors/linear` instead of this folder: the `linear`
RemoteMCPServer points at the access broker's MCP gateway
(`http://access-broker.access-broker.svc.cluster.local:8080/mcp/linear`) with
`tokenPassthrough: true` and no `headersFrom`, so kagent sends the asking
person's Keycloak token and the broker calls Linear with that person's own
Linear token. Nobody's Linear key is shared: `hack/secrets.sh` removes
`kagent/mcp-linear` in this mode even if `LINEAR_API_KEY` is still in `.env`.

Each person connects Linear once, from the Connect Linear button the Slack
bot shows after an answer that needed it, or with `/agents connect linear`.
Until then the Linear tools answer that their account isn't connected, and
`project-coordinator` says so and stops. kagent's tool discovery is off for
this server (the gateway needs a person's token), so the template lists the
Linear tools it uses by name. Walkthrough and offboarding:
[docs/identity.md](../../docs/identity.md#linear-as-the-person).

## Keep them safe to play with

- **Read-only where the vendor offers it.** Linear and GitHub point at their
  `readonly` endpoints, so those agents cannot change anything. The `coder`
  agent is the exception, and every write it makes needs approval.
- **Approval for writes.** The Stripe agent can read freely, but
  `stripe_api_write` has `requireApproval: true`: a run that wants to refund or
  update something pauses in the kagent UI (and the Slack reply links there)
  until a person approves it.
- **Sandbox and test keys.** Use a Stripe sandbox, a Linear workspace you can
  experiment in, and a fine-grained GitHub token limited to a few repositories.
  Stripe's MCP server only accepts agent API keys from January 11, 2027.

## Add another connector

Copy a folder, change the `RemoteMCPServer` URL, the Secret name and the
agent's instructions, and add the key to the `CONNECTORS` list in the
`Tiltfile` and to `hack/secrets.sh`. Most hosted MCP servers that accept a
static token work this way: Notion, Atlassian, HubSpot, Sentry and others.
Servers that only offer an interactive OAuth sign-in need a token you obtain
yourself first, or an MCP proxy in the cluster that holds the OAuth session.

## Not tested here

The manifests pass a server-side dry run against the kagent 1.1.0 CRDs. No
call to Stripe, Linear or GitHub was made while building this, so the tool
names in each `tools` list come from the vendors' documentation and should be
checked against `kubectl -n kagent get remotemcpserver <name> -o yaml`
(`.status` lists the tools kagent discovered) on the first run.
