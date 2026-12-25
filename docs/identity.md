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
| `demo` | Keycloak with realm `acme` and two people, `alice` and `bob` |
| `locked` | reserved for the later step that makes kagent itself check tokens |

With it set, Tilt shows an `identity` group:

| Resource | What it does | Local URL |
|---|---|---|
| `keycloak` | Keycloak in dev mode (`platform/keycloak`), realm `acme` imported from `realm.json` | <http://localhost:8094> |
| `keycloak-seed` | `hack/keycloak.sh`: users, groups, redirect URIs and client secrets | |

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
