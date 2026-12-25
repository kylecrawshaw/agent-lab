# Security posture of the lab

agent-lab is a local lab, not a hardened deployment. This page lists what is
and is not protected, so you can decide what to change before pointing it at
anything real. To report a problem, see [SECURITY.md](../SECURITY.md).

Statements below were checked against the manifests and Go code in this
repository. Behaviour of kagent, Agent Substrate, minikube and the hosted MCP
servers is theirs and is not verified here.

## The webhook endpoints have no authentication

The trigger bridge (`triggers/bridge`) serves `POST /webhooks/{rule}` and
`POST /invoke/{namespace}/{agent}`. The handler code in
`internal/webhook/handler.go` checks no credential. `/invoke/...` sends the
request body as the prompt to **any** agent the caller names. The bridge's
Service (`triggers/bridge/deploy/bridge.yaml`) is a ClusterIP Service, so it is
reachable from inside the cluster and from your machine through Tilt's
port-forward on `localhost:8090`, and there is no NetworkPolicy in the
repository restricting who inside the cluster can call it.

What that means: anything that can reach the bridge can start a run of any
agent, including agents with write tools. Writes still wait for approval where
the agent requires it (see below), but the run, its model spend and its read
access do not.

Mitigations, none of which is applied by default:

- **Do not expose it.** Keep `localhost:8090` local; do not add an Ingress or
  LoadBalancer for the bridge.
- **NetworkPolicy.** Allow ingress to the bridge pods only from the namespaces
  that need it. Whether minikube's default CNI enforces NetworkPolicy has not
  been verified for this lab, so test that a blocked call really fails. A
  starting point (not applied by any kustomization):

  ```yaml
  apiVersion: networking.k8s.io/v1
  kind: NetworkPolicy
  metadata:
    name: trigger-bridge-ingress
    namespace: kagent-triggers
  spec:
    podSelector:
      matchLabels:
        app.kubernetes.io/name: trigger-bridge
    policyTypes: [Ingress]
    ingress:
      - from:
          - namespaceSelector:
              matchLabels:
                kubernetes.io/metadata.name: monitoring   # e.g. an Alertmanager
        ports:
          - port: 8080
  ```

- **A shared secret.** Not implemented. A reasonable design is a
  `WEBHOOK_TOKEN` environment variable from a Secret, checked by a middleware
  in front of `Routes` with a constant-time comparison, and sent by callers as
  `Authorization: Bearer ...`. Alertmanager's `webhook_config` supports an
  `http_config.authorization` block for this. Until someone writes it, treat
  the endpoints as open.

## The GitHub listener is the one public endpoint

`hack/github-tunnel.sh` (Tilt's `github-tunnel` resource, on only when
`GITHUB_APP_ID` or `GITHUB_WEBHOOK_SECRET` is in `.env`) publishes the
bridge's second port, 8081, at a random `trycloudflare.com` address through a
Cloudflare quick tunnel running on your machine. That port serves only the GitHub routes in
`internal/github/handler.go`, and each request there is authenticated before
it is parsed or routed:

- `POST /github/webhook` requires a valid `X-Hub-Signature-256` HMAC under the
  App's webhook secret, and refuses everything when no secret is set. Each
  delivery id runs once.
- `POST /github/actions/{rule}` requires a GitHub Actions OIDC token for the
  configured audience whose `repository` (and optionally ref, workflow,
  environment, event, repository id) the rule allows. A rule cannot be loaded
  without `allow.repositories`. Each token starts one run.

The tunnel targets Tilt's port-forward of port 8081 alone, so the
unauthenticated routes above are not reachable through it. The random address
is not a secret; the checks above are the gate. The GitHub App's private key
(`GITHUB_APP_PRIVATE_KEY_FILE`) is read only on your machine, by
`hack/github-app-url.sh`, to update the App's webhook URL; it never goes into
the cluster. What a
caller that passes these checks can do is limited to the prompts the rules
render; the payload text still reaches the agent, so treat issue and pull
request text as untrusted input to the model, and keep `requireApproval` on
write tools. Details: [triggers/github/README.md](../triggers/github/README.md).

## Who can approve a tool call

Tools marked `requireApproval: true` (for example the coder's seven GitHub
write tools and `stripe_api_write`) pause a run until someone approves it in
the kagent UI or, for the Slack bot, in Slack by the people its approval policy
names. The lab uses kagent's default auth, which is unsecured (see the comment
in `triggers/bridge/internal/config/config.go`); the UI at `localhost:8082`
has no login. Anyone who can reach the UI can approve.

## Pod hardening is uneven

| Workload | State (from the manifests) |
|---|---|
| `trigger-bridge`, `company-kb`, `design-studio` | `runAsNonRoot`, seccomp `RuntimeDefault`, no privilege escalation, read-only root filesystem, all capabilities dropped |
| `slack-bot` | the same; also disables the service account token mount (as does `company-kb`) |
| `kube-state-metrics` | the same as the first row |
| `mcp-grafana` | seccomp, no privilege escalation, capabilities dropped; **no** `runAsNonRoot`, **no** read-only root filesystem |
| `lgtm`, `alloy` | **no** `securityContext` at all |

`trigger-bridge` has a ClusterRole that can `get`, `list` and `watch` Events
cluster-wide. Closing the gaps in the table needs a cluster to confirm the
images still start; they are listed in [good-first-issues.md](good-first-issues.md).

## The coding agent's token

`GITHUB_TOKEN` in `.env` is stored as the `mcp-github` Secret and used by every
GitHub-backed agent, but the read-only agents point at GitHub's `readonly`
MCP endpoint, which limits what they can do with it. The `coder` agent also
uses the full endpoint, so the token's own scopes are the real limit on what it
can change:

- Use a fine-grained token limited to the few repositories you want it to touch,
  with Contents and Pull requests read/write (and Checks and Commit statuses
  read, for the checks polling).
- Do not use a classic token or one with organisation-wide access.
- The sandbox has git and a shell, and the `coder`'s egress policy allows
  `https://github.com` for cloning. No credential is attached to git there. The
  token is not given to the model by kagent, but anything an approved tool call
  does is done *as* the token.
- Rotate or revoke the token when you are done experimenting.

## Prompt injection

Several inputs are rendered into prompts or read by agents and are written by
people or systems you may not control: Slack messages, webhook bodies and
Alertmanager payloads, Kubernetes Event notes, GitHub issues, pull requests and
file contents, and the handbook. Any of them can contain text that tries to
make an agent ignore its instructions, leak data it can read, or call a tool.

This lab does not detect or filter that. What limits the damage is structure:

- read-only endpoints and tools wherever the vendor offers them;
- `requireApproval` on write tools, so a person sees the call and its
  arguments first (read them; do not approve by habit);
- an egress policy per runtime that only allows the model and tool hosts;
- secrets held by MCP servers or injected as headers rather than given to the
  model.

Treat an agent's output as untrusted input to whatever consumes it, keep
secrets out of the handbook, and give each agent the fewest tools it needs.
