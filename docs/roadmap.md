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

## Testing

- Tests for the Slack live view (`internal/slackbot/live.go`).
- A smoke test that runs against a real cluster. The `extended` workflow only
  checks what does not need one; a cluster needs Kubernetes 1.37, a model key
  and enough memory for a hosted runner, none of which has been tried.

## Content

- More example agents, skills and connectors, following [recipes.md](recipes.md).
