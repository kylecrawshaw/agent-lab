# Roadmap

Ideas the maintainers think are worth doing, in no particular order and with no
dates. This is not a commitment; open an issue to discuss or claim one.
Everything here follows from gaps in the repository as of this writing.

## Project

- Cut a first tagged release (`v0.1.0`) following [releasing.md](releasing.md),
  and make the GHCR packages public.
- Turn on the repository settings listed in [maintainers.md](maintainers.md):
  branch protection, private vulnerability reporting, secret scanning.

## Security

- Authentication for the bridge's webhook endpoints, and a NetworkPolicy
  ([security.md](security.md)).
- Consistent pod hardening for `mcp-grafana`, `lgtm` and `alloy`.
- Digest-pinned Docker base images ([maintainers.md](maintainers.md#pinned-actions-and-images)).

## Per-person identity (later)

What [identity.md](identity.md#linear-as-the-person) leaves out on purpose,
each with what should start it:

- **Stripe and GitHub as the person.** Start when Linear has run for a week
  without vault or gateway fixes, and a short spike per vendor shows whether
  its OAuth accepts the broker's own client. Each is a new vendor and catalog
  in the broker; where OAuth is closed to custom clients, a paste-your-own-key
  page writes the same stored row. `coder` keeps its own token: the Claude
  harness rejects token passthrough.
- **Connect by pause and resume.** kagent 1.1.0's URL elicitation could pause
  a run at the missing tool and resume it after Connect, without the Run again
  tap. Start when people complain about that tap. About one PR across the
  gateway and the bot; it does not cover approvals, `AsTool` sub-agents,
  synchronous hand-offs or callers without the HITL extension, so Run again
  stays.
- **Token exchange with agentgateway.** Swap the one 15-minute token valid at
  kagent, company-kb and the broker for a short token per destination
  (RFC 8693). Start when a second internal MCP server arrives, or when that one
  token is judged too broad.
- **Admin page and audit dashboard.** `GET /admin/connections` with a revoke
  action behind the kagent login and a Keycloak group, and a Grafana panel
  over the broker's audit logs. Start at the first real offboarding, or when
  someone other than the lab owner needs to see who connected what.

## Testing

- Tests for the Slack live view (`internal/slackbot/live.go`).
- A smoke test that runs against a real cluster. The `extended` workflow only
  checks what does not need one; a cluster needs Kubernetes 1.37, a model key
  and enough memory for a hosted runner, none of which has been tried.

## Content

- More example agents, skills and connectors, following [recipes.md](recipes.md).
