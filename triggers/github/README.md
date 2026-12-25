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
GitHub App webhook ──┐   https://<random>.trycloudflare.com
                     ├─ cloudflared quick tunnel (on your machine)
Actions job (OIDC) ──┘        │
                              ▼
               localhost:8093 (Tilt port-forward)
                              ▼
               trigger-bridge :8081, GitHub routes only
               verify → route → A2A SendMessage → agent

               :8080 /webhooks /invoke are never tunneled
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

You need the lab running (`make up`), `cloudflared` on your machine
(`brew install cloudflared`), and a GitHub account that can create Apps. No
Cloudflare account is needed.

### 1. Tunnel

The tunnel is a Cloudflare **quick tunnel**: `cloudflared` runs on your
machine, gets a random `https://<words>.trycloudflare.com` address and forwards
it to Tilt's port-forward of the bridge's GitHub port (`localhost:8093`,
`BRIDGE_GITHUB_PORT`). Nothing about it runs in the cluster.

Tilt starts it as the `github-tunnel` resource whenever `GITHUB_APP_ID` or
`GITHUB_WEBHOOK_SECRET` is set in `.env` (`make github-tunnel` runs it by
hand). Its log shows the URL, which is also written to `.tunnel/github-url`.

Things to know about quick tunnels:

- **The address changes every time the tunnel starts.** Step 2's
  `make github-app-url` points the App at the new one; with `GITHUB_APP_ID` set
  the tunnel does it for you on start.
- They are meant for testing: no uptime guarantee, and deliveries sent while
  the tunnel is down fail (redeliver them from the App's Advanced tab).
- `cloudflared` refuses to start one while `~/.cloudflared/config.yaml` exists;
  move that file aside if you also use named tunnels.

The random address is not the gate; the bridge's checks are. The tunnel points
only at the GitHub port, so the unauthenticated `/webhooks` and `/invoke`
routes on 8080 are never reachable through it.

### 2. GitHub App

1. Generate a webhook secret: `openssl rand -hex 32`. Put it in `.env` as
   `GITHUB_WEBHOOK_SECRET`.
2. **Settings → Developer settings → GitHub Apps → New GitHub App** (or the
   same under an organization):
   - **Webhook URL:** any https placeholder, for example
     `https://example.com/github/webhook`; `make github-app-url` replaces it.
   - **Webhook secret:** the value from step 1
   - **Permissions** (read-only is enough to receive these events): Metadata;
     Pull requests; Issues; Checks; Contents. Add others only for events you
     route.
   - **Subscribe to events:** the ones your rules use, for example Pull
     request, Issues, Check run, Release.
   - **Where can this App be installed:** Only on this account.
3. On the App's page, note the **App ID** and **Generate a private key**. Keep
   the `.pem` outside the repository and add both to `.env`:

   ```bash
   GITHUB_APP_ID=123456
   GITHUB_APP_PRIVATE_KEY_FILE=$HOME/.config/agent-lab/github-app.pem
   ```

4. **Install App** and pick the repositories it should send events for. That
   installation list is the first filter; `match.repositories` in the rules is
   the second.
5. Run `make github-app-url` (or press **github-app-url** in Tilt). It signs a
   short-lived App JWT with the private key and calls GitHub's
   `PATCH /app/hook/config`, setting the webhook URL to
   `<tunnel>/github/webhook`, the content type to JSON and the secret to
   `GITHUB_WEBHOOK_SECRET`, so the App and the bridge always agree. Pass
   `URL=https://...` to use another address. From then on the tunnel runs this
   itself each time it gets a new address.
6. In the App's **Advanced** tab, **Redeliver** the `ping` delivery; it should
   show `200`.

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
          bridge-url: ${{ vars.AGENT_BRIDGE_URL }}   # the tunnel URL
          rule: ci-failure
          body: '{"job": "test"}'
          # wait: 'true' holds the step until the agent answers
```

[`examples/on-failure.yaml`](examples/on-failure.yaml) is a full workflow. The
action needs no repository secret: the job's OIDC token is its credential, and
it is only good for a few minutes and one run.

Because the tunnel address changes, keep it in the repository variable
`AGENT_BRIDGE_URL`. List the repositories in `GITHUB_BRIDGE_URL_REPOS` in
`.env` (comma-separated `owner/name`) and `make github-app-url` sets that
variable on each of them with the `gh` CLI, along with the App's webhook URL.
A job that runs while the tunnel is down fails at the call.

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

- **A named Cloudflare Tunnel** gives a fixed hostname on your own domain if
  the changing address gets in the way: create it in the Cloudflare dashboard,
  point its public hostname at `localhost:8093` (or at
  `trigger-bridge-github.kagent-triggers.svc.cluster.local:8081` from a
  connector in the cluster) and run `make github-app-url URL=https://...` once.
- **Tailscale Funnel** can publish the same port from the Mac
  (`tailscale funnel 8093`). Run `make github-app-url URL=https://...` with its
  address. The bridge's checks do not change.
- **Self-hosted runner on the tailnet.** If every caller is an Actions job on a
  runner that can reach the cluster, you can skip the tunnel and call
  `trigger-bridge-github` directly; the OIDC check still applies. App webhooks
  always need a public URL.
