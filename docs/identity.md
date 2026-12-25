# Per-person identity

By default every run in the lab is the same user: the Slack bot, the trigger
bridge and `make invoke` all send `X-User-Id: admin@kagent.dev`, and every MCP
server sees the same caller. Per-person identity gives each person their own
sign-in, so a tool can answer differently for Alice and for Bob.

It is off unless you turn it on, and it is built in steps. This page grows with
each step; what is described here is what the repository does today.

## What `LAB_IDENTITY` turns on

Set it in `.env`:

| Value | What runs |
|---|---|
| empty (default) | the lab as before; nothing below is deployed |
| `demo` | Keycloak with realm `acme` and two people, `alice` and `bob`; the access broker; Slack sign-in; company-kb answering as the person |
| `locked` | all of `demo`, and kagent itself trusts only checked tokens (`trusted-proxy` behind oauth2-proxy); see [security.md](security.md#front-door-lab_identitylocked) |

With it set, Tilt shows an `identity` group:

| Resource | What it does | Local URL |
|---|---|---|
| `keycloak` | Keycloak in dev mode (`platform/keycloak`), realm `acme` imported from `realm.json` | <http://localhost:8094> |
| `keycloak-seed` | `hack/keycloak.sh`: users, groups, redirect URIs and client secrets | |
| `access-broker` | sign-in pages people open from Slack, and the token API the Slack bot calls (`platform/access-broker`) | <http://localhost:8093/healthz> |
| `try-identity` | `hack/demo-identity.sh` (manual): Alice and Bob ask the same question | |
| `kagent-ui` (changed) | forwards oauth2-proxy instead of the UI: Keycloak login, bearer tokens checked | <http://localhost:8082> |

It also changes existing resources: `kagent-ui` forwards oauth2-proxy
instead of the UI, so the UI asks for a Keycloak login (see
[The front door](#the-front-door-oauth2-proxy)), `company-kb` checks tokens,
`company-agents` passes the caller's token on to company-kb, `slack-bot`
asks people to sign in (see [The demo](#the-demo-alice-and-bob)), and
`trigger-bridge` and `kagent` switch webhook runs from the shared
`X-User-Id` to a ServiceAccount token (see
[security.md](security.md#who-owns-a-webhook-run)).

With it empty, `tilt up` prints `identity: off` and deploys the same resources
as before, and `hack/secrets.sh` removes the Secrets it generated for
identity.

## Turn it on

1. Pick two Slack accounts in your test workspace whose profile emails differ.
   A second account with a plus-alias email works. Alice will be in the
   `people-ops` group, Bob in `finance`.
2. Add to `.env`:

   ```bash
   LAB_IDENTITY=demo
   LAB_ALICE_EMAIL=alice@example.com   # Alice's Slack profile email
   LAB_BOB_EMAIL=bob@example.com       # Bob's Slack profile email
   LAB_USER_PASSWORD=pick-a-lab-password
   ```

3. `make up` (or let a running Tilt reload). `keycloak` and `keycloak-seed`
   turn green under the `identity` label.

Keycloak requests 768Mi of memory and is limited to 1Gi. The lab's
default 12 GB cluster has room for it; on a smaller cluster, expect pods to
wait for memory.

## The realm

`platform/keycloak/realm.json` is imported the first time Keycloak starts. It
holds no users and no secrets:

- **Clients.** `slack-bot` (confidential, code flow with PKCE, redirect
  `http://localhost:8093/signin/callback`), used by the access broker when
  people sign in from Slack. `kagent` (confidential, redirect
  `http://localhost:8082/oauth2/callback`), for oauth2-proxy in front of the
  kagent UI and API.
  `lab-cli` (public, password grant only), for the scripts in `hack/`; it
  exists for the lab and nowhere else.
- **Client scopes.** `groups` puts group names in a `groups` claim.
  `agents-audience` adds `kagent`, `company-kb` and `access-broker` to every
  access token's `aud`, and `company-kb` and `access-broker` to the ID token's,
  which oauth2-proxy forwards for a kagent UI login (a realm made before this
  change needs a [Reset](#reset) to get it). Because ID tokens name
  `access-broker` too, the broker takes a token as an access token only if
  it also says `"typ": "Bearer"` and its `azp` is an allowed client
  (`ACCESS_BROKER_ALLOWED_AZP`, comma separated, default `slack-bot`).
  `basic`, `profile` and `email` are defined in the file too, because a realm file that lists client scopes replaces Keycloak's
  built-in ones.
- **Groups.** `people-ops`, `finance`.
- **Lifetimes.** Access tokens 15 minutes; sessions, and so refresh tokens,
  30 days.

`hack/keycloak.sh` runs once Keycloak is up, again whenever `.env`,
`realm.json` or the script changes, and on `tilt trigger keycloak-seed`. It is
safe to re-run: it applies the realm
settings and token lifetimes from the file, creates any group, client scope or
client the realm lacks, sets the clients' redirect URIs for your ports, creates
or updates `alice` and `bob` with their emails, password and group, and sets
the client secrets. It never rotates a client secret: each is generated once
and kept in a Secret.

| Secret | Keys | Made by |
|---|---|---|
| `keycloak/keycloak-admin` | `username`, `password` (Keycloak's bootstrap admin) | `hack/secrets.sh`, once |
| `access-broker/access-broker` | `STATE_KEY`, `VAULT_KEY`, `BROKER_BOT_TOKEN`, `SLACK_BOT_EVENTS_TOKEN` | `hack/secrets.sh`, once |
| | `OIDC_CLIENT_SECRET` (client `slack-bot`) | `hack/keycloak.sh`, once |
| `kagent-triggers/slack-bot-broker` | `BROKER_BOT_TOKEN`, `SLACK_BOT_EVENTS_TOKEN` (copies) | `hack/secrets.sh` |
| `kagent/kagent-oidc` | `client-id`, `client-secret`, `cookie-secret` (client `kagent`) | `hack/keycloak.sh`, once |

None of these values is in `.env` or the repository. `make nuke` discards them
and the next `make up` makes new ones.

## Get a token

```bash
hack/token.sh alice          # or: make token USER=alice
hack/token.sh alice | cut -d. -f2 | base64 -d 2>/dev/null | jq '{iss, aud, email, groups}'
```

`hack/token.sh` uses the `lab-cli` client's password grant against the
Keycloak port-forward and prints an access token. Alice's says
`"groups": ["people-ops"]`, Bob's `["finance"]`, and both have
`"iss": "http://localhost:8094/realms/acme"` and an `aud` with `kagent`,
`company-kb` and `access-broker`.

## The demo: Alice and Bob

Alice and Bob ask the same question and get different answers, because
company-kb answers each of them as themselves.

**What happens to a request.**

1. The caller sends kagent a request with the person's Keycloak access token
   (`Authorization: Bearer ...`) and `X-User-Id: <their email>`. In Slack the
   bot gets the token from the access broker after the person signs in;
   `hack/invoke.sh` gets it with `INVOKE_AS=alice`.
2. kagent passes the same `Authorization` header on to company-kb on every
   handbook tool call (`tokenPassthrough` on the `company-kb`
   RemoteMCPServer, added by the `agents/company/identity` component).
3. company-kb checks the token (signature against Keycloak's keys, issuer,
   audience `company-kb`, expiry; flags added by the `company/identity`
   component) and filters the handbook by the token's `groups`. A page whose
   front matter says `groups: [people-ops]` is listed, found and readable only
   for people in that group; for everyone else it does not exist.

Two sample pages are restricted: `company/handbook/compensation-bands.md`
(`people-ops`, Alice) and `company/handbook/budget-fy27.md` (`finance`, Bob).
With `LAB_IDENTITY` unset no caller has groups, so both pages are hidden from
everyone.

**Try it without Slack.**

```bash
make demo-identity        # or: tilt trigger try-identity
```

`hack/demo-identity.sh` asks the People Ops agent `What is the salary band
for a Senior Engineer?` three times: as Alice, as Bob, and with no token. It
prints the three answers and fails unless Alice's cites
`compensation-bands.md`, Bob's has no band figures, and the run without a
token called no handbook tool. Ask your own questions the same way:

```bash
INVOKE_AS=alice hack/invoke.sh people-ops "What is the salary band for a Senior Engineer?"
INVOKE_AS=bob hack/invoke.sh finance-ops "What is the FY27 engineering budget?"
```

**Try it in Slack.** Each person asks `people: what is the salary band for a
Senior Engineer?`. The first time, the bot shows them an only-you Sign in
button; they sign in as `alice` or `bob` with `LAB_USER_PASSWORD`, and the
answer follows without retyping. Alice gets the band with a citation; Bob is
told the handbook does not cover it. See
[triggers/slack/README.md](../triggers/slack/README.md) for the Slack side.
To see who company-kb answered:

```bash
kubectl --context agent-lab -n company logs deploy/company-kb | jq -r '[.sub, .tool] | @tsv' | tail
```

**What loses the handbook.** A run that reaches kagent without a token gets
no company-kb tools at all in this mode: kagent does not call company-kb
without the caller's token, and the tools are missing from that run. That
covers `make ask` and `make invoke` without `INVOKE_AS`, webhook and
Kubernetes Event runs from the trigger bridge, and the kagent UI. The Tilt
`try-company` and `ask-concierge` buttons ask as Alice in this mode. The
eight agents that bind company-kb all run on the `kagent-default` harness,
the only one that supports token passthrough.

**What is not checked yet.** In demo mode kagent still runs in its
`insecure` mode: it believes whatever `X-User-Id` a caller sends and does not
look at the token. company-kb checks the token, and oauth2-proxy checks it
for traffic that goes through it ([The front door](#the-front-door-oauth2-proxy)),
but the controller itself is still reachable without it (Tilt's `kagent-api`
port-forward on `localhost:8083`, and any pod in the cluster). Anyone who can
reach it can still act as anyone in kagent itself (Sessions, approvals); what
they cannot do without a person's token is read that person's restricted
handbook pages. With `LAB_IDENTITY=locked` kagent checks callers itself
([Locked mode](#locked-mode)). See [security.md](security.md#per-person-identity).

**Where the configuration lives.** The changes are two kustomize components,
next to what they change: `company/identity` (company-kb's token check) and
`agents/company/identity` (token passthrough). The roots in
[`identity/`](../identity/README.md) render each base with its component, and
the Tiltfile applies those roots instead of `company/` and `agents/company`
when `LAB_IDENTITY` is set.

## The front door: oauth2-proxy

With `LAB_IDENTITY` set, the kagent install also runs the oauth2-proxy that
the kagent chart bundles (`platform/kagent/values-identity.yaml`), as Service
`kagent-oauth2-proxy` on port 4180 in namespace `kagent`. It uses the realm's
`kagent` client, whose secret and cookie key `hack/keycloak.sh` writes to
Secret `kagent/kagent-oidc`; that is why the `kagent` resource waits for
`keycloak-seed` in this mode. Tilt's `kagent-ui` resource forwards the proxy,
not the UI, on the same local port.

**The UI.** Open <http://localhost:8082>: you are sent to Keycloak, sign in
as `alice` or `bob` with `LAB_USER_PASSWORD`, and come back to the UI, which
shows who you are (it asks the proxy's `/oauth2/userinfo`). Cookies are not
marked Secure (`cookie-secure: false`) because the lab serves plain http on
localhost. In demo mode kagent still picks the user from `X-User-Id`, not from
your login, so the Sessions the UI lists are not yet filtered to you; with
`LAB_IDENTITY=locked` they are (your token's `email`).

**The API.** A request with `Authorization: Bearer <a Keycloak access token>`
skips the login: the proxy checks the token's signature against Keycloak's
keys, its issuer `http://localhost:8094/realms/acme`, its audience `kagent`
(the realm's `agents-audience` scope adds it to every token) and its expiry,
and passes the same `Authorization` header on. A request with no token, a bad
signature or an expired token is refused (401, or a redirect to the login for
a browser). The Slack bot and `hack/invoke.sh` with `INVOKE_AS` send their
requests here.

**Why two upstreams.** The proxy's usual upstream is the UI's nginx, which
serves the app and passes `/api/`, `/a2a/` and `/mcp` to the controller. It
does not pass `/agents/{namespace}/{name}`, where the controller serves the
A2A JSON-RPC calls the bot and `hack/invoke.sh` make: nginx would answer them
with the app's `index.html`. So the proxy has a second upstream,
`http://kagent-controller:8083/agents/`, for that path, and everything else
goes to the UI.

**Settings that differ from the chart's.** Discovery is off
(`skip-oidc-discovery`), because the issuer in the tokens is the browser's
address of Keycloak, which the proxy's pod cannot reach; the login URL is
given on `localhost:8094` and the token and keys URLs on the Service name.
`upstream-timeout` is 30 minutes instead of 30 seconds, so a run that answers
after 15 minutes still gets through, and `flush-interval` is 200ms, so
streamed events are not held back. `KEYCLOAK_PORT` and `KAGENT_UI_PORT` in
`.env` are applied to the issuer, login and callback URLs by
`hack/kagent-install.sh`, and `hack/keycloak.sh` stops if the `kagent` client
does not allow the callback on your UI port.

**Check it.**

```bash
make smoke-auth                 # SMOKE_QUICK=1 skips the two waits
```

With `LAB_IDENTITY=locked` it also runs the locked-mode cases listed in
[security.md](security.md#front-door-lab_identitylocked).

`hack/smoke-auth.sh` sends requests through the proxy and prints one line per
case: Alice's token gets a task from `hello`; no token, Alice's claims signed
by a throwaway key, and (only with short-lived tokens, after
`hack/keycloak.sh --access-ttl 120`) an expired token are refused;
company-kb's log shows Alice's `sub` on the tool calls of her People Ops
question, so the header arrived unchanged; a streamed answer's first event
arrives within 2 seconds; and a stream stays open through a 65-second tool
call. The last case uses a small Agent the script applies, `handoff-probe`,
which runs a shell command with the runtime's built-in `bash` tool.

**Not tried yet.** That oauth2-proxy routes `/agents/` to the second upstream
given as a comma-separated `upstream`, verifies Keycloak tokens with discovery
off, and streams without buffering was read in its documentation and the
chart, not yet run on the lab (spike S3; `make smoke-auth` is that check). If
the second upstream cannot carry the A2A path, the fallback is for the Slack
bot and `hack/invoke.sh` to call the controller directly
(`http://kagent-controller.kagent.svc.cluster.local:8083`, as on main) and
for the network policy to admit only the bot and trigger-bridge pods; the
proxy then guards the UI and `/mcp` only.

## Hand-offs

The concierge hands a request to another Agent (for example `code:` to
`coder`) with the `invoke_agent` tool of the `kagent-agents` MCP server, which
is kagent's own API. On main that server is
`http://kagent-controller.kagent.svc.cluster.local:8083/mcp` and the call
carries no identity, so the child Session belongs to kagent's default user,
`admin@kagent.dev`. With `LAB_IDENTITY` set, the `agents/company/identity`
component changes three things on it:

- `url` is oauth2-proxy's `/mcp`
  (`http://kagent-oauth2-proxy.kagent.svc.cluster.local:4180/mcp`), so the
  call from the concierge's sandbox passes the proxy's signature check like
  any other request with a person's token;
- `tokenPassthrough: true`, so the concierge's runtime sends the person's
  token from the incoming request on that call;
- `kagent.dev/discovery: disabled`, because the controller's own tool
  discovery has no person's token; the concierge names its two tools.

**Who owns the child Session.** kagent makes the child Session for whoever
called `invoke_agent`. With `LAB_IDENTITY=locked`, kagent takes that from the
token, so the child belongs to the person who asked, and the Slack bot reads
it and shows its approvals with that person's token. In demo mode kagent is
still `insecure` and takes the caller from `X-User-Id`, which the runtime does
not send on this call, so the child still belongs to `admin@kagent.dev`; only
the token check at the proxy is new. `make smoke-auth` checks whichever
applies: it asks the concierge, as Alice, to hand `Reply with the single word
probe-ok.` to `coder` (when `GITHUB_TOKEN` is in `.env`) or to the
`handoff-probe` Agent it applies, then reads the child's task through the
proxy, as Alice in locked mode and as the default user in demo mode.

**What it costs.** A run that reaches the concierge without a person's token
(`make ask` without `INVOKE_AS`, a webhook run of the concierge) cannot hand
off in this mode. The child's runtime also receives the person's token, as any
agent reached with one does; `coder` runs on the Claude harness and does not
use it.

**Check it in Slack.** With the GitHub connector on, ask `code: review the
README in <owner>/<repo>` as Alice; the request reaches `coder`, and its
approval buttons appear in the thread and work. That has not been run on the
lab yet (spike S5).

## Locked mode

`LAB_IDENTITY=locked` keeps everything demo mode runs and switches kagent from
`insecure` to `trusted-proxy` (`platform/kagent/values-locked.yaml`): a
header alone no longer selects a user, and kagent takes the person from the
`email` of a token that oauth2-proxy has checked.

```bash
sed -i 's/^LAB_IDENTITY=.*/LAB_IDENTITY=locked/' .env && tilt trigger kagent
make smoke-auth
```

What changes for you:

- Tilt's `kagent-api` (`localhost:8083`) forwards oauth2-proxy instead of the
  controller, so nothing on localhost reaches the controller without a
  checked token. Tilt prints a line saying so.
- `hack/invoke.sh` needs `INVOKE_AS` or `KAGENT_BEARER` and sends the token
  without `X-User-Id`; the Tilt `try-*` resources and prompt buttons ask as
  `alice`. `make sessions` points you to the UI, because the kagent CLI can
  only send `--user-id`, which kagent now ignores.
- `hack/demo-identity.sh` skips its third question, the one without a token:
  kagent now refuses it before any agent runs.
- Sessions from demo mode belong to a different owner and cannot be
  continued. A Slack thread started before the switch carries on as a new
  conversation, with one line saying so.

**Who owns a Session.** In demo mode the Slack bot sends a person's token
together with `X-User-Id: <their email>`, and kagent, still `insecure`, files
the Session under that email, not under the default user that the UI and
`make sessions` show in this mode (`kagent agent session list --user-id
<email>` lists one person's); the concierge's hand-offs run as the shared
`admin@kagent.dev`. In locked mode the bot sends the token alone (the bot's
`identity.tokenOnly`, which the root `identity/triggers/slack-locked` sets
and the Tiltfile renders only in this mode), kagent files the Session under
the token's issuer and email, and hand-offs run as the person who asked.
`hack/invoke.sh` and `make smoke-auth` send the same headers as the bot in
each mode.

What the lock does and does not cover yet, including the ways around it that
remain inside the cluster, is in
[security.md](security.md#front-door-lab_identitylocked).

## One issuer for the browser and the cluster

People's browsers reach Keycloak at `localhost:8094` through Tilt's
port-forward; pods reach it at
`http://keycloak.keycloak.svc.cluster.local:8080`. Keycloak runs with
`KC_HOSTNAME=http://localhost:8094` and `KC_HOSTNAME_BACKCHANNEL_DYNAMIC=true`,
so every token says `iss=http://localhost:8094/realms/acme` while pods use the
Service name for the token, JWKS and logout endpoints. Services that check
tokens are therefore given the issuer string and the in-cluster JWKS URL
separately, for example:

```text
issuer    http://localhost:8094/realms/acme
JWKS      http://keycloak.keycloak.svc.cluster.local:8080/realms/acme/protocol/openid-connect/certs
```

That this split works with Keycloak's backchannel mode was read in Keycloak's
documentation, not yet tried on the lab cluster.

`KEYCLOAK_PORT` and `ACCESS_BROKER_PORT` in `.env` move the two port-forwards.
Both ports are part of the issuer or the sign-in redirect, so the Tiltfile
rewrites `localhost:8094` and `localhost:8093` in the identity manifests, and
`hack/keycloak.sh` (`tilt trigger keycloak-seed`) must run again after a change.

## Two people on one computer

Keycloak remembers who signed in last, in a cookie per browser profile. When
you play both Alice and Bob yourself, open each person's Sign in link in their
own browser profile, or in a private window: in a browser still signed in as
Alice, Bob's link signs in as Alice, and the access broker refuses it because
the email is not the one his Slack profile gives.

## Shorter tokens for a test

```bash
hack/keycloak.sh --access-ttl 120   # access tokens last 2 minutes
hack/keycloak.sh                    # back to the 15 minutes in realm.json
```

## Reset

Keycloak keeps its database on the `keycloak-data` volume, so sessions and
refresh tokens survive a restart. Its admin password is fixed when that
database is first made, from Secret `keycloak/keycloak-admin`. If the two ever
disagree (`hack/keycloak.sh` says Keycloak refused the admin password), or you
changed an existing client or client scope in `realm.json`, start Keycloak
over:

```bash
kubectl --context agent-lab delete namespace keycloak
kubectl --context agent-lab -n access-broker scale deploy/access-broker --replicas=0
kubectl --context agent-lab -n access-broker delete pvc access-broker-data
make secrets && tilt trigger keycloak && tilt trigger access-broker
```

The new Keycloak gives alice and bob new subjects, and the access broker
keeps each Slack account bound to the subject it first signed in as, so its
database goes too: deleting `access-broker-data` drops the stored sign-ins
(and, from step 3, Linear connections), and `tilt trigger access-broker`
makes a new volume and starts the broker again. Everyone signs in again
afterwards.

## Look at it

- Admin console: <http://localhost:8094/admin/master/console/#/acme>. The
  admin user and password are in Secret `keycloak/keycloak-admin`:
  `kubectl --context agent-lab -n keycloak get secret keycloak-admin -o jsonpath='{.data.password}' | base64 -d`.
- In-cluster JWKS:
  `kubectl --context agent-lab -n keycloak run curl --rm -it --image=curlimages/curl -- -s http://keycloak.keycloak.svc.cluster.local:8080/realms/acme/protocol/openid-connect/certs`.

## Linear as the person

With `LINEAR_PER_USER=1` beside `LAB_IDENTITY` in `.env`, the Linear
connector stops using the shared `LINEAR_API_KEY`: each person connects their
own Linear account once, and `project-coordinator` sees only what that
person can see in Linear. No `LINEAR_API_KEY` is needed; if one is still in
`.env`, `hack/secrets.sh` says it is not used and removes `kagent/mcp-linear`.

```bash
echo 'LINEAR_PER_USER=1' >> .env     # with LAB_IDENTITY=demo or locked
tilt up                              # connector-linear now waits for access-broker
kubectl --context agent-lab -n kagent get remotemcpserver linear \
  -o jsonpath='{.spec.url}{"\n"}{.spec.tokenPassthrough}{"\n"}'
# http://access-broker.access-broker.svc.cluster.local:8080/mcp/linear
# true
```

**What happens to a request.**

1. kagent calls the `linear` RemoteMCPServer with the asking person's
   Keycloak token (`tokenPassthrough`, from the component
   `agents/connectors/linear/identity`). The server is the access broker's
   MCP gateway, `/mcp/linear`.
2. The gateway checks the token (signature, issuer, audience
   `access-broker`, expiry) and looks up that person's Linear token in its
   vault, refreshing it when it has expired.
3. It calls Linear's read-only MCP endpoint with the person's Linear token and
   returns Linear's answer unchanged.
4. A person who has not connected Linear still gets the tool list; a tool
   call answers `Linear isn't connected for <email>` and the broker records
   the miss. The bot then offers that person Connect Linear.

**Connect, in Slack.** Ask `projects: which of my issues are late?`. Bob, not
connected yet, gets an answer that says Linear isn't connected, and an
only-you **Connect Linear** button. It opens a broker page that says which
Acme account is being linked (`Connect Linear for bob@...`); Continue goes to
Linear, he approves, and the page says Linear is connected. Back in Slack a
**Run again** button repeats the question in the same thread, now with his
issues. `/agents connect linear` gives the button before asking anything, and
`/agents connections` shows what is connected, with Disconnect and Sign out.

**Connect, by hand.** `hack/broker.sh connect-link <Slack user ID> linear`
prints the same link (the Slack member ID is under the person's profile, the
three dots, Copy member ID). `hack/broker.sh connections <Slack user ID>`
shows the result.

**Look at what the broker holds.** `access-broker inspect connections` lists
every connection (email, Slack user, vendor, scopes, when) and never a token:

```bash
kubectl --context agent-lab -n access-broker exec deploy/access-broker -- /access-broker inspect connections
```

**Linear's tool list.** The gateway answers `tools/list` from a stored
catalog, so a person who has not connected yet still gets the tool list. It
starts from the seed built into the broker,
`platform/access-broker/internal/vendors/linear/catalog.json`, which is
written by hand until someone captures Linear's own list; the first connected
session then stores Linear's real list over it. To capture that list as a
person who has connected Linear, and commit it as the new seed:

```bash
sub="$(hack/broker.sh token <Slack user ID> | jq -r .subject)"   # a person who has connected Linear
kubectl --context agent-lab -n access-broker exec deploy/access-broker -- \
  /access-broker catalog refresh linear --as "${sub}" --print \
  >platform/access-broker/internal/vendors/linear/catalog.json
bats test/hack/linear.bats    # each tool project-coordinator names is still in the catalog
```

Without `--print` it only stores the list in the broker. If `linear.bats`
then names a tool that is not in the catalog, Linear renamed or dropped it:
the tool list in `agents/connectors/linear/identity/kustomization.yaml` must
match the catalog, because kagent's discovery is off for this server and the
agent asks for its tools by name.

**The demo.** With Bob connected and Alice not, `make demo-identity` also
asks `project-coordinator` the same Linear question as both, and fails
unless Bob's answer quotes issue identifiers and Alice is told her account
isn't connected (`DEMO_LINEAR=0` skips it).

**If Linear refuses the broker's client.** The broker registers its own OAuth
client with Linear the first time someone connects. If Linear refuses that
registration, make an OAuth application in Linear with the redirect URI
`http://localhost:8093/connect/linear/callback`, put
`LINEAR_OAUTH_CLIENT_ID` and `LINEAR_OAUTH_CLIENT_SECRET` in `.env`, and run
`make secrets && tilt trigger access-broker`. With such an app the broker
uses Linear's own OAuth endpoints (`https://linear.app/oauth/authorize`,
`https://api.linear.app/oauth/token` and `.../revoke`) instead of the MCP
server's; `LINEAR_OAUTH_AUTHORIZE_URL`, `LINEAR_OAUTH_TOKEN_URL` and
`LINEAR_OAUTH_REVOKE_URL` in `.env` override them, and `hack/secrets.sh`
copies each only when it is set.

**Offboarding: what removes a person's Linear token.**

| Action | Company sign-in | Linear token |
|---|---|---|
| Disconnect in `/agents connections` | kept | revoked at Linear where it supports that, then deleted |
| Revoking the app in Linear's settings | kept | deleted at the next call, when Linear refuses it; the person sees Connect again |
| `/agents signout` | ended | every vendor token deleted |
| Disabling the person in Keycloak | ends at the next refresh; they are asked to sign in | kept, but unusable once their last access token expires (15 minutes at most) |
| `make nuke`, or losing `VAULT_KEY` | gone | gone; everyone signs in and connects again |

An ordinary sign-in expiry never deletes vendor tokens, so a person who signs
in again does not have to reconnect Linear.

**Deliberately not built yet.** Each has a trigger in
[roadmap.md](roadmap.md#per-person-identity-later).

- Stripe and GitHub as the person. `coder` keeps its own GitHub token: the
  Claude harness does not support token passthrough.
- Connect by pause and resume (kagent 1.1.0's URL elicitation) instead of the
  Run again button.
- Token exchange with agentgateway: one token is valid at kagent, company-kb
  and the broker for its 15 minutes.
- An admin page and audit dashboard for connections.
- Writes to Linear. The connector uses Linear's read-only endpoint and scope
  `read`.
- Linear for runs with no person: webhook and Kubernetes Event runs, and
  `make invoke` without `INVOKE_AS`, carry no token, so they get no Linear
  tools in this mode.

## Moving from demo to locked

`LAB_IDENTITY=locked` adds a NetworkPolicy around the kagent controller, the
UI and company-kb (`platform/kagent-policy`, the `kagent-policy` resource in
Tilt; [security.md](security.md#network-policy-lab_identitylocked) lists who
may connect). A policy only works on a cluster whose CNI enforces it, and a
CNI is chosen when the cluster is created. So moving a demo lab to locked
recreates the cluster:

```bash
sed -i 's/^LAB_IDENTITY=.*/LAB_IDENTITY=locked/' .env
make nuke && make up        # new cluster with --cni cilium
```

`hack/cluster-up.sh` adds `--cni cilium` in locked mode; set `LAB_CNI=calico`
in `.env` for Calico. If a locked lab finds a cluster that is already running,
it runs `hack/netpol-check.sh` (a throwaway namespace, a deny-all policy and a
probe pod) and stops with the `make nuke && make up` advice when the probe
still gets through. A cluster that you created with `LAB_CNI=cilium make up`
before switching passes the check and is kept.

What the recreation loses, as any `make nuke` does:

- **Sessions.** Every kagent Session and its history. Slack threads that
  carried on a demo-mode conversation start a new one, with one line saying so.
- **Keycloak.** Its database. `keycloak-seed` creates alice and bob again from
  `.env`, with new client secrets, so everyone signs in again from Slack.
- **Generated Secrets.** The broker's keys (`STATE_KEY`, `VAULT_KEY`,
  `BROKER_BOT_TOKEN`) are generated anew, so the broker's stored sign-ins, and
  from step 3 the vendor connections, are gone: people sign in and connect
  again.

Check the lock afterwards:

```bash
hack/netpol-check.sh --lab   # a stray pod cannot reach the controller or UI; the proxy answers;
                             # every policy selector matches a pod (make smoke-auth runs this too)
```

## Version

`platform/keycloak/keycloak.yaml` pins `quay.io/keycloak/keycloak:26.2.5` by
tag. To pin by digest when bumping, append the digest the registry reports,
for example `crane digest quay.io/keycloak/keycloak:<tag>`, as
`quay.io/keycloak/keycloak:<tag>@sha256:...`. The manifest relies on options
from Keycloak 26 (`KC_BOOTSTRAP_ADMIN_*`, the management port 9000 for health,
the `basic` client scope), so stay on 26 or later.
