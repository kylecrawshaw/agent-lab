# Connector agents

Each folder adds one hosted MCP server and one agent that uses it for a team
outside engineering. They are off until you put the key in `.env`; Tilt then
stores it as a Secret and applies the folder.

| Folder | MCP server | Agent | For | Key in `.env` |
|---|---|---|---|---|
| [`stripe/`](stripe/stripe.yaml) | `https://mcp.stripe.com` | `revenue-analyst` | Finance: MRR, churn, failed payments, refunds | `STRIPE_API_KEY` |
| [`linear/`](linear/linear.yaml) | `https://mcp.linear.app/mcp/readonly` | `project-coordinator` | Ops and program managers: status updates from issues and projects | `LINEAR_API_KEY` |
| [`github/`](github/github.yaml) | `https://api.githubcopilot.com/mcp/readonly` | `release-notes-writer` | Marketing and support: customer-facing release notes from merged PRs | `GITHUB_TOKEN` |

Each agent also gets the company handbook tools and skills from the Acme
library, so for example the release notes come out in the brand voice from
[`skills/acme/brand-voice`](../../skills/acme/brand-voice/SKILL.md).

```bash
make invoke AGENT=revenue-analyst PROMPT="Which payments failed this week, and why?"
make invoke AGENT=project-coordinator PROMPT="Write this week's update for the Mobile project."
make invoke AGENT=release-notes-writer PROMPT="Draft release notes for the PRs merged in owner/repo since Monday."
```

In Slack, use the `revenue:`, `projects:` and `releases:` aliases.

## How the key reaches the server, and not the model

`hack/secrets.sh` writes `Authorization: Bearer <key>` into a Secret
(`kagent/mcp-stripe` and so on). The `RemoteMCPServer` reads the header from
the Secret with `headersFrom`. kagent keeps the value out of the agent's
compiled config and binds it to the MCP server's address in the egress policy,
so the header is attached to requests to that server only. The model never
sees the key, and the sandbox can only reach the hosts kagent inferred from
the agent's tools and model.

## Keep them safe to play with

- **Read-only where the vendor offers it.** Linear and GitHub point at their
  `readonly` endpoints, so those agents cannot change anything.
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

The manifests pass a server-side dry run against the kagent 1.0.2 CRDs. No
call to Stripe, Linear or GitHub was made while building this, so the tool
names in each `tools` list come from the vendors' documentation and should be
checked against `kubectl -n kagent get remotemcpserver <name> -o yaml`
(`.status` lists the tools kagent discovered) on the first run.
