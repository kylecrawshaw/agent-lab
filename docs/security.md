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
  that need it. A policy does nothing unless the cluster's CNI enforces it,
  and the lab's default minikube cluster is not created with one that is
  known to. `hack/netpol-check.sh` tells you: it fails when a deny-all policy
  does not stop a probe pod. A cluster made with `LAB_IDENTITY=locked` uses
  Cilium or Calico (see [Network policy](#network-policy-lab_identitylocked)).
  A starting point (not applied by any kustomization):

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

### Who owns a webhook run

On main the bridge calls kagent with the header `X-User-Id: admin@kagent.dev`,
so its runs belong to kagent's default user and show up under it in the kagent
UI. With `LAB_IDENTITY` set, the `triggers/bridge/deploy/identity` component
(rendered by `identity/triggers/bridge`) mounts a projected ServiceAccount token for the audience `kagent-invocation`
at `/var/run/secrets/kagent` and the bridge sends it as
`Authorization: Bearer ...` instead of the header. kagent checks that token
with a TokenReview (`config.server.auth.serviceAccount` in
`platform/kagent/values-identity.yaml`, which also makes the chart add the
`tokenreviews` ClusterRole) and records the run's owner as the authority
`agent-lab` plus the `trigger-bridge` ServiceAccount's UID. So these runs no
longer appear under the default user in the kagent UI.

The Slack bot follows and approves those runs (`/watch`, the fallback
channel), so with identity on it runs as the same `trigger-bridge`
ServiceAccount and sends the same kind of token for runs nobody in Slack owns.
Anyone who can create a pod with that ServiceAccount in `kagent-triggers`, or
read the projected token from either pod, can act as the bridge in kagent
until the token expires (about an hour).
kagent forwards a run's bearer to every server with `tokenPassthrough`, so a
bridge-started run hands that ServiceAccount token to company-kb, and to any
other lab service that takes a person's token. Each of them checks for its own
audience and refuses a token for `kagent-invocation`, so the run gets no
handbook tools; a server added with `tokenPassthrough` that does not check the
audience could replay the token at kagent as the bridge.
This does not add authentication to the webhook endpoints themselves: they
are as open as described above.

## Who can approve a tool call

Tools marked `requireApproval: true` (for example the coder's seven GitHub
write tools and `stripe_api_write`) pause a run until someone approves it in
the kagent UI or, for the Slack bot, in Slack by the people its approval policy
names.

- **`LAB_IDENTITY` unset or `demo`.** kagent runs its `insecure` auth mode: it
  believes the `X-User-Id` header a caller sends. On main the UI at
  `localhost:8082` has no login, and anyone who can reach the UI or the API
  can approve any run. In demo mode the UI asks for a Keycloak login, but the
  controller is still reachable around it (see
  [Per-person identity](#per-person-identity)), so the same holds.
- **`LAB_IDENTITY=locked`.** kagent takes the caller from a checked token and
  lets only a Session's owner continue, read or approve it. In the UI, after a
  Keycloak login, a person sees and approves only their own runs. In Slack,
  the bot checks that the person who clicks may approve under its policy and
  then sends the decision to kagent with the *requester's* token, because
  kagent checks the requester's ownership, not the approver's; if the
  requester's sign-in has ended, the bot says so and sends nothing. Runs the
  trigger bridge started belong to its ServiceAccount
  ([Who owns a webhook run](#who-owns-a-webhook-run)): the bot approves them
  with that ServiceAccount's token, and they do not appear in anyone's UI.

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

## Per-person identity

Off by default. With `LAB_IDENTITY` set in `.env`, the lab runs Keycloak and
the access broker ([identity.md](identity.md)).

### What is checked in demo mode (`LAB_IDENTITY=demo`)

- **company-kb checks the token.** With the `company/identity` component it
  refuses a request to `/mcp` without a valid bearer token (HTTP 401): RS256
  signature against Keycloak's keys, issuer
  `http://localhost:8094/realms/acme`, audience `company-kb`, expiry. It shows
  a page with `groups:` front matter only to a token whose `groups` claim
  names one of them, and answers a read of a hidden page exactly as for a
  missing one. It logs the token's subject and the tool, not the token.
- **kagent passes the token on, and nothing else.** The `company-kb`
  RemoteMCPServer has `tokenPassthrough: true`, so kagent copies the A2A
  request's `Authorization` header onto company-kb calls. kagent itself still
  runs in `insecure` mode: it trusts the `X-User-Id` header and does not
  verify the token.

### What is not checked yet in demo mode

- **kagent and the trigger bridge.** The UI on `localhost:8082` is now
  oauth2-proxy, which asks for a Keycloak login and refuses a request whose
  bearer token is missing, badly signed or expired
  ([identity.md](identity.md#the-front-door-oauth2-proxy)). But kagent behind
  it still runs `insecure`, and the controller is still reachable without the
  proxy: Tilt's `kagent-api` port-forward on `localhost:8083`, and any pod in
  the cluster. Anyone who reaches it that way can still claim any
  `X-User-Id`, continue or approve anyone's Session, and start runs. Without
  a person's token they cannot read that person's restricted handbook pages,
  but every other tool works as before. The trigger bridge's webhooks are as
  open as described above; their runs carry the bridge's ServiceAccount
  token, not a person's, so they get no handbook tools. `LAB_IDENTITY=locked`
  makes kagent itself check callers ([Front door](#front-door-lab_identitylocked)).
- **Hand-offs.** When the concierge hands a request to another agent over
  `kagent-agents`, the call now goes through oauth2-proxy with the person's
  token ([identity.md](identity.md#hand-offs)), but in demo mode kagent
  still takes the caller from `X-User-Id`, which that call does not carry, so
  the child Session belongs to the shared identity `admin@kagent.dev` until
  `LAB_IDENTITY=locked`.
- **Tokens in flight.** A person's access token (15 minutes) travels from the
  broker to the bot to kagent to company-kb over plain HTTP inside the
  cluster. Anyone who can read that traffic, or a compromised agent runtime,
  can replay it until it expires.

### Front door (`LAB_IDENTITY=locked`)

`locked` adds `platform/kagent/values-locked.yaml` to the install:
`config.server.auth.mode: trusted-proxy` and `userIdClaim: email`.

**What the proxy checks.** oauth2-proxy (`kagent-oauth2-proxy:4180`, on
`localhost:8082` and, in locked mode, `localhost:8083`) lets a request through
only with a Keycloak session cookie from a login, or with a bearer token
whose RS256 signature matches the realm's keys, whose issuer is
`http://localhost:8094/realms/acme`, whose audience includes `kagent` and
which has not expired. It passes that token on as the request's only
`Authorization` header. Requests for `/agents/` go to the controller; all
others go to the UI's nginx, which passes `/api/`, `/a2a/` and `/mcp` to the
controller and, in this mode, strips `X-User-Id` and `X-Agent-Name`.

**What `trusted-proxy` assumes.** kagent reads the JWT's claims *without
checking its signature* (`proxy_authn.go` in kagent): it relies on the proxy
having done that. The person is `email`; kagent records the owner as
`base64("trusted-proxy:" + iss) + "." + base64(email)`, so the same person is
the same owner whether they signed in to the UI or from Slack. A request
without exactly one `Authorization` header is refused. `X-User-Id` selects
nobody. Kubernetes ServiceAccount tokens for the audience
`kagent-invocation` are a separate path that kagent checks itself with a
TokenReview, whatever the mode: that is how the trigger bridge and the
bot's follow-ups of its runs get in. Sessions made in demo mode belong to the
bare email and cannot be continued; the Slack bot starts a new conversation
and says so in one line.

**What still gets around it.** Anything that reaches the controller's own
ports without the proxy can present an unsigned JWT with anyone's email and
be taken for that person. On this step that is:

- any pod in the cluster, agent sandboxes included, that connects to
  `kagent-controller.kagent:8083`, or to `:8444`, the TLS listener that kagent
  1.1.0 always runs and that serves the same API with the same
  authentication; there is no NetworkPolicy yet;
- any pod that connects to the UI's nginx (`kagent-ui.kagent:8080`) directly,
  which passes `/api/`, `/a2a/` and `/mcp` on;
- anyone with kubectl access to the lab cluster, with
  `kubectl port-forward svc/kagent-controller` (to either port). Tilt no
  longer does that in locked mode: its `kagent-api` resource forwards the
  proxy instead.

So the lock holds against callers outside the cluster that use the
port-forwards Tilt sets up; inside the cluster it rests on nothing else
connecting to the controller, which a NetworkPolicy is needed to enforce.

**Check it.** `make smoke-auth` runs, in locked mode, the cases above:
`X-User-Id` alone and an unsigned JWT are refused on both local ports, Bob
cannot read Alice's tasks or her hand-off, a webhook run still completes, and
`hack/demo-identity.sh` still passes. Offboarding is by hand:
`hack/keycloak.sh --access-ttl 120`, disable `alice` in the Keycloak admin
console, and within 2 minutes her next Slack message asks her to sign in
again; her Sessions stay.

### What identity adds to the picture

- **Plain HTTP.** Keycloak runs in dev mode with `sslRequired: none` and is
  reached on `localhost:8094` through a port-forward. Fine on one machine; not
  for anything reachable by others.
- **`lab-cli` allows password grants.** The realm's `lab-cli` client is public
  and has direct access grants on, so anyone who can reach Keycloak and knows
  a lab person's password can get that person's token without a browser. It
  exists only for the scripts in `hack/` (`hack/token.sh` and the smoke tests),
  and its description in `platform/keycloak/realm.json` says so. Do not copy
  it into a real realm.
- **One password for both people.** `LAB_USER_PASSWORD` in `.env` is alice's
  and bob's password. The realm locks an account after repeated failures
  (`bruteForceProtected`).
- **Generated secrets stay in the cluster.** The Keycloak admin password, the
  client secrets and the broker's keys are generated by `hack/secrets.sh` and
  `hack/keycloak.sh` into Secrets, reach `kubectl` and `kcadm.sh` on stdin, and
  are never written to `.env` or the repository. The admin password is
  readable by anyone with access to Secrets in the `keycloak` namespace.

## Network policy (`LAB_IDENTITY=locked`)

In locked mode kagent trusts the identity in a token it does not verify
itself (`trusted-proxy`), so only the listed callers may open a connection
to it. `platform/kagent-policy` holds three NetworkPolicies, applied by Tilt
as the `kagent-policy` resource in locked mode only. Each selects its pods
and lists who may connect; every other source, and every port not named, is
refused. Egress is not restricted.

| Policy | Pods | Allowed callers |
|---|---|---|
| `kagent-controller-ingress` (`kagent`) | controller (`app.kubernetes.io/component: controller`) | on 8083 only: the kagent UI (its nginx proxies `/api/`, `/a2a/` and `/mcp`); `kagent-oauth2-proxy` (the `/agents/` upstream the Slack bot and `hack/invoke.sh` use); `trigger-bridge` and `slack-bot` in `kagent-triggers` (ServiceAccount tokens); the controller itself (tool discovery for the chart's `kagent` RemoteMCPServer, which points at the controller's own `/mcp`); agent runtimes, through the Substrate egress gateway in `ate-system` |
| `kagent-ui-ingress` (`kagent`) | UI (`app.kubernetes.io/component: ui`) | on 8080: `kagent-oauth2-proxy` only |
| `company-kb-ingress` (`company`) | company-kb | on 8080: agent runtimes, through the egress gateway in `ate-system` |

The controller's TLS listener on 8444, which kagent 1.1.0 always starts and
which serves the same API with the same authentication, is open to nobody:
runtimes use the plaintext URL until `config.runtimeDefaults.controlPlaneUrl`
moves them to https. The metrics listener is off in the lab. Each policy file
names its callers and why they are there.

What it does not stop:

- **`kubectl port-forward`.** A port-forward enters the pod through the
  kubelet and is not subject to NetworkPolicy. Tilt forwards the proxy, not the
  controller, in locked mode, but anyone with kubectl access to the cluster
  can still forward the controller's 8083 or 8444 by hand and reach the path
  that accepts an unsigned JWT.
- **Sources that look the same.** A policy allows a port as a whole: HTTP,
  MCP and gRPC share 8083, so it cannot tell a runtime's TaskStore call from
  an API call. Runtime callbacks are authenticated by Actor JWTs bound to their
  Session, which is what stops a sandbox from acting as a person.
- **Anything in `ate-system`.** The runtime rule admits the whole Substrate
  namespace, because kagent's docs say runtimes reach the controller through
  the egress gateway there but do not name the gateway's pod labels. Narrow it
  with a `podSelector` once a flow log shows the gateway pods (the comment on
  rule 5 in `controller.yaml` says how, including the node-address
  alternative). This rule matters more than the others: in `trusted-proxy`
  mode the controller believes the claims of any JWT that reaches it,
  checked or not, and the egress gateway carries every agent sandbox's
  traffic. Everything in `ate-system` can act as any person, and so can a
  sandbox, unless the gateway replaces the `Authorization` header with the
  run's Actor JWT on the way to the controller. No NetworkPolicy can fix that
  case, so `make smoke-auth` checks it in locked mode: from inside the
  `handoff-probe` Agent's sandbox it sends the controller an unsigned JWT with
  Alice's claims, and fails if that gets a task.

**Checked so far.** The policies were written against the kagent 1.1.0 chart's
pod labels and its docs, and rendered and tested without a cluster
(`test/hack/netpol.bats`). The oauth2-proxy pod labels are the oauth2-proxy
chart's usual selector labels (`app.kubernetes.io/name: oauth2-proxy`,
`app.kubernetes.io/instance: kagent`); the subchart itself was not read. No
run on a cluster with an enforcing CNI is recorded yet (spike S4): whether
Substrate sandboxes keep working under Cilium or Calico, and which source the
controller sees for runtime callbacks. Until that run, check a locked lab with
`hack/netpol-check.sh --lab` (which also fails when a selector, such as the
oauth2-proxy labels, matches no pod; `make smoke-auth` runs it) and a full
demo pass (`make smoke-auth`,
`make demo-identity`, a trigger run, a concierge hand-off). Substrate installs
its own NetworkPolicies in `ate-system`; an enforcing CNI applies them for the
first time.

### Which clusters enforce it

The policies use only `networking.k8s.io/v1` NetworkPolicy (pod, namespace and
port selectors), never Calico or Cilium resources, so the same files apply on
any cluster whose network plugin enforces NetworkPolicy:

- **minikube.** `hack/cluster-up.sh` starts the cluster with `--cni cilium`
  in locked mode, or `--cni calico` with `LAB_CNI=calico` in `.env`. On a
  cluster that is already running it runs `hack/netpol-check.sh` and stops if
  the check fails, because the CNI is chosen when a cluster is created:
  `make nuke && make up` recreates it (see
  [identity.md](identity.md#moving-from-demo-to-locked)).
- **EKS.** Turn on network policy in the Amazon VPC CNI add-on
  (`enableNetworkPolicy: "true"` in its configuration), or run Calico or
  Cilium.
- **GKE.** Standard clusters need GKE Dataplane V2 or network policy
  enforcement turned on; Autopilot clusters already enforce it.

On any of them, `hack/netpol-check.sh` confirms enforcement before you rely
on it. Standard NetworkPolicy cannot match hostnames or URL paths. That is
fine here: it only guards who reaches the controller, the UI and company-kb,
and Substrate's egress policy already limits where agents go.

## Per-person vendor tokens

With `LINEAR_PER_USER` (see [identity.md](identity.md#linear-as-the-person)),
each person's Linear tokens are held by the access broker, and nothing else in
the lab holds a Linear credential: `hack/secrets.sh` removes the shared
`kagent/mcp-linear` Secret in that mode.

- **Where they live.** In the broker's SQLite file
  (`/var/lib/access-broker/broker.db` on the `access-broker-data` volume),
  table `vendor_tokens`: one row per person and vendor with the access token,
  the refresh token, the scopes and the expiry. The broker's own Linear OAuth
  client (registered once, or the hand-made one from
  `LINEAR_OAUTH_CLIENT_ID`/`LINEAR_OAUTH_CLIENT_SECRET`) is in
  `oauth_clients`.
- **How they are encrypted.** Every token and client secret column holds a
  random nonce and an AES-256-GCM ciphertext under `VAULT_KEY`, with the
  table, column and row key as additional data, so a ciphertext copied to
  another person's row does not decrypt. In memory the broker keeps tokens in
  a type that prints `[redacted]`, and its logs carry no token values.
- **Who can read the key.** `VAULT_KEY` is generated once by
  `hack/secrets.sh` into Secret `access-broker/access-broker`, which only the
  broker mounts. Anyone who can read Secrets in the `access-broker`
  namespace, or exec into the broker pod, can decrypt every stored token;
  on minikube that is whoever has kubectl access. Losing the key (for
  example `make nuke`) means everyone connects again.
- **What the agent runtime sees.** The asking person's Keycloak access token,
  which kagent passes to the broker's gateway as it does to company-kb. A
  compromised runtime could replay it to the gateway, and so read that
  person's Linear through the read-only endpoint, until it expires (15
  minutes). It never sees a Linear token, a refresh token, or another
  person's token: the gateway makes the Linear call itself. Tool results,
  which are Linear data, do reach the model, as with the shared key.
- **What the gateway checks.** Each call's token: signature against
  Keycloak's keys, issuer, audience `access-broker`, expiry. A call without a
  valid token gets HTTP 401 and never touches the vault.
- **When they are deleted.** On Disconnect, on Sign out (every vendor), and
  when Linear refuses a token (HTTP 401 or `invalid_grant`). A failed company
  sign-in refresh clears only the company refresh token.
- **Scope.** Linear's read-only MCP endpoint and OAuth scope `read`, so the
  stored tokens cannot change anything in Linear.

None of this was run against Linear while building it; the scopes, the
refresh behaviour and dynamic client registration are Linear's and are
checked on the first real connect.

