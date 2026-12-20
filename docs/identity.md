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
| `locked` | reserved for the later step that makes kagent itself check tokens |

With it set, Tilt shows an `identity` group:

| Resource | What it does | Local URL |
|---|---|---|
| `keycloak` | Keycloak in dev mode (`platform/keycloak`), realm `acme` imported from `realm.json` | <http://localhost:8094> |
| `keycloak-seed` | `hack/keycloak.sh`: users, groups, redirect URIs and client secrets | |
| `access-broker` | sign-in pages people open from Slack, and the token API the Slack bot calls (`platform/access-broker`) | <http://localhost:8093/healthz> |
| `try-identity` | `hack/demo-identity.sh` (manual): Alice and Bob ask the same question | |

It also changes existing resources: `company-kb` checks tokens,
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
  `http://localhost:8082/oauth2/callback`), for oauth2-proxy in a later step.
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

**What is not checked yet.** In this step kagent still runs in its `insecure`
mode: it believes whatever `X-User-Id` a caller sends and does not look at the
token. Only company-kb checks it. Anyone who can reach the kagent API can
still act as anyone in kagent itself (Sessions, approvals, the UI); what they
cannot do without a person's token is read that person's restricted handbook
pages. Locking kagent's front door is the next step. See
[security.md](security.md#per-person-identity).

**Where the configuration lives.** The changes are two kustomize components,
next to what they change: `company/identity` (company-kb's token check) and
`agents/company/identity` (token passthrough). The roots in
[`identity/`](../identity/README.md) render each base with its component, and
the Tiltfile applies those roots instead of `company/` and `agents/company`
when `LAB_IDENTITY` is set.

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

## Version

`platform/keycloak/keycloak.yaml` pins `quay.io/keycloak/keycloak:26.2.5` by
tag. To pin by digest when bumping, append the digest the registry reports,
for example `crane digest quay.io/keycloak/keycloak:<tag>`, as
`quay.io/keycloak/keycloak:<tag>@sha256:...`. The manifest relies on options
from Keycloak 26 (`KC_BOOTSTRAP_ADMIN_*`, the management port 9000 for health,
the `basic` client scope), so stay on 26 or later.
