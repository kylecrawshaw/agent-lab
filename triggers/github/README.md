# GitHub → agents

The trigger bridge has a second, public-facing listener for GitHub. It takes
two kinds of caller and starts kagent agents for them over A2A, like every
other bridge input:

| Caller | Route | How it is authenticated |
|---|---|---|
| A **GitHub App**'s webhooks (pull requests, issues, check runs, releases...) | `POST /github/webhook` | HMAC-SHA256 of the body under the App's webhook secret (`X-Hub-Signature-256`) |
| A **GitHub Actions** job | `POST /github/actions/<rule>` | the job's own OIDC token (`Authorization: Bearer ...`), checked against GitHub's signing keys, the audience and the rule's allow list |

Agents never verify anything themselves and never hold the webhook secret.
Routing is in the `github:` section of
[`../bridge/deploy/rules.yaml`](../bridge/deploy/rules.yaml): event, action and
repository (for webhooks) or repository, ref, workflow, environment and event
(for Actions) pick an agent and a prompt template.

```
GitHub App webhook ──┐                     ┌─ trigger-bridge :8081 (GitHub routes only)
                     ├─ Cloudflare Tunnel ─┤     verify → route → A2A SendMessage → agent
Actions job (OIDC) ──┘   (cloudflared pod) └─ :8080 /webhooks /invoke stay in-cluster
```

## What is checked

**Webhooks** (`internal/github/handler.go`):

- The body is read up to `maxBodyBytes` (5 MB), then the signature is checked
  before anything else is parsed. Missing, malformed, SHA-1-only or wrong
  signatures get `401`; nothing is logged from the body. Comparison is
  constant-time.
- No secret configured means every delivery is refused (`503`), not accepted.
- Two secrets can be set at once (`GITHUB_WEBHOOK_SECRET` and
  `GITHUB_WEBHOOK_SECRET_PREVIOUS`) so you can rotate without dropping
  deliveries. The bridge reads the mounted Secret on each delivery, so
  `make secrets` is enough; no restart.
- **Replays.** GitHub signs the body but no timestamp, so a captured delivery
  stays validly signed. Each `X-GitHub-Delivery` id runs once: the bridge keeps
  ids for 72 hours (GitHub's redelivery window) and kagent drops a repeated A2A
  `messageId`, which is derived from the rule and the delivery id. A delivery
  whose dispatch failed (`502`) is forgotten, so "Redeliver" in the App's
  Advanced tab retries it.
- `ping` gets `200 {"pong": true}`. A delivery no rule wants gets
  `202 {"matched": 0}`.

**Actions calls**:

- The token must be signed by GitHub's Actions issuer
  (`https://token.actions.githubusercontent.com`, keys from its
  `/.well-known/jwks`), carry the configured `audience`, and not be expired.
- The rule's `allow.repositories` is **required**. Any workflow on GitHub can
  mint a token for any audience, so the audience alone proves nothing. Narrow it
  further with `refs`, `workflows`, `environments` (a protected environment
  means a reviewer approves the job before it can call), `events` and
  `repositoryIDs` (names can be reused after a rename or delete; ids cannot).
- An unknown rule and a refused one both get `403`, so callers cannot list rule
  names.
- Each token (its `jti`) starts one run. A retry after a failed dispatch is
  allowed; a second call with a used token gets `409`.

## Setup

You need the lab running (`make up`), a Cloudflare account with a domain on it,
and a GitHub account that can create Apps.

### 1. Tunnel

1. In the Cloudflare dashboard, **Zero Trust → Networks → Tunnels → Create a
   tunnel → Cloudflared**. Name it (for example `agent-lab`) and copy the token
   from the install command.
2. Add a **public hostname**, for example `agents.example.com`, with service
   `HTTP` and URL
   `trigger-bridge-github.kagent-triggers.svc.cluster.local:8081`. Set the path
   to `^/github/` so nothing else is forwarded.
3. Put the token in `.env` as `CLOUDFLARE_TUNNEL_TOKEN`. Tilt runs
   `hack/secrets.sh` and starts the `cloudflared` resource.

Do not put Cloudflare Access in front of this hostname: GitHub cannot sign in
to it. The bridge's own checks are the gate. The tunnel forwards only to
`trigger-bridge-github`, a Service with just the GitHub port, so the
unauthenticated `/webhooks` and `/invoke` routes on 8080 stay unreachable from
outside.

### 2. GitHub App

1. Generate a webhook secret: `openssl rand -hex 32`. Put it in `.env` as
   `GITHUB_WEBHOOK_SECRET`.
2. **Settings → Developer settings → GitHub Apps → New GitHub App** (or the
   same under an organization):
   - **Webhook URL:** `https://agents.example.com/github/webhook`
   - **Webhook secret:** the value from step 1
   - **Permissions** (read-only is enough to receive these events): Metadata;
     Pull requests; Issues; Checks; Contents. Add others only for events you
     route.
   - **Subscribe to events:** the ones your rules use, for example Pull
     request, Issues, Check run, Release.
   - **Where can this App be installed:** Only on this account.
3. **Install App** and pick the repositories it should send events for. That
   installation list is the first filter; `match.repositories` in the rules is
   the second.
4. In the App's **Advanced** tab, the `ping` delivery should show `200`.

The App only delivers events here. The agents still call GitHub with
`GITHUB_TOKEN` from `.env` (the `mcp-github` Secret); switching them to the
App's installation tokens is a separate change.

### 3. Rules

Uncomment or add rules under `github:` in
[`../bridge/deploy/rules.yaml`](../bridge/deploy/rules.yaml). The GitHub
listener starts once there is at least one rule; Tilt rolls the bridge when the
file changes.

### 4. Calling from Actions

Add a `github.actions` rule whose `allow` names your repository, then call it
from a job with `id-token: write`, using the composite action in this repo:

```yaml
jobs:
  ask-agent:
    runs-on: ubuntu-latest
    permissions:
      id-token: write
      contents: read
    steps:
      - uses: kylecrawshaw/agent-lab/.github/actions/invoke-agent@<commit sha>
        with:
          bridge-url: ${{ vars.AGENT_BRIDGE_URL }}   # https://agents.example.com
          rule: ci-failure
          body: '{"job": "test"}'
          # wait: 'true' holds the step until the agent answers
```

[`examples/on-failure.yaml`](examples/on-failure.yaml) is a full workflow. The
action needs no repository secret: the job's OIDC token is its credential, and
it is only good for a few minutes and one run.

## Trying it locally

Tilt port-forwards the GitHub listener to `localhost:8093`
(`BRIDGE_GITHUB_PORT`). Sign a payload with the same secret and send it:

```bash
body='{"action":"published","release":{"tag_name":"v0.0.1"},"repository":{"full_name":"kylecrawshaw/agent-lab"},"sender":{"login":"me","type":"User"}}'
sig="sha256=$(printf '%s' "$body" | openssl dgst -sha256 -hmac "$GITHUB_WEBHOOK_SECRET" -hex | awk '{print $NF}')"
curl -sS localhost:8093/github/webhook \
  -H 'Content-Type: application/json' -H 'X-GitHub-Event: release' \
  -H "X-GitHub-Delivery: local-$(date +%s)" -H "X-Hub-Signature-256: $sig" \
  -d "$body" | jq .
```

Without the right signature the answer is `401 invalid signature`. Actions
calls cannot be faked locally: they need a real token from a workflow run.

Outside the cluster:

```bash
cd triggers/bridge
GITHUB_WEBHOOK_SECRET=... go run ./cmd/trigger-bridge --config deploy/rules.yaml \
  --no-events --listen :8090 --github-listen :8093
```

## Other ways in

- **Tailscale Funnel** can publish the same port from the Mac
  (`tailscale funnel`), if you would rather not use Cloudflare. Point it at the
  `8093` port-forward. The bridge's checks do not change.
- **Self-hosted runner on the tailnet.** If every caller is an Actions job on a
  runner that can reach the cluster, you can skip the tunnel and call
  `trigger-bridge-github` directly; the OIDC check still applies. App webhooks
  always need a public URL.
