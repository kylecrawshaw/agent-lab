# Changelog

All notable changes to this project are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and versions follow
[Semantic Versioning](docs/releasing.md#versioning-policy). No version has been
tagged yet, so everything below is unreleased.

## [Unreleased]

### Added
- Open-collaboration files: `LICENSE` (Apache-2.0), `SECURITY.md`,
  `CONTRIBUTING.md`, `CODE_OF_CONDUCT.md`.
- Issue forms, pull request template, `CODEOWNERS`, Dependabot configuration.
- `security` workflow (CodeQL, `govulncheck`, dependency review).
- `make skills-check` and a CI job that fails when the skills digest is stale.
- Tests for the Slack bot's approval policy and wait store.
- `docs/`: architecture, troubleshooting, maintainer notes, first issues,
  releasing, security posture.
- Release workflow for `v*` tags, `GOVERNANCE.md`, `MAINTAINERS.md`,
  `SUPPORT.md`, `.editorconfig`, `.gitattributes`, `.pre-commit-config.yaml`,
  a devcontainer.
- Docs index, recipes, skills review criteria, roadmap; bats tests for `hack/`
  (`make test-hack`); an `extended` workflow (weekly and on demand).
- Optional per-person identity, step 1a: with `LAB_IDENTITY=demo` in `.env`,
  Tilt runs Keycloak (`platform/keycloak`, realm `acme` with clients
  `slack-bot`, `kagent` and `lab-cli`, groups `people-ops` and `finance`) and
  `hack/keycloak.sh` seeds `alice` and `bob` from `LAB_ALICE_EMAIL`,
  `LAB_BOB_EMAIL` and `LAB_USER_PASSWORD`. `hack/token.sh alice|bob` (`make
  token USER=alice`) prints a lab access token. `hack/secrets.sh` generates the
  Keycloak admin and access-broker keys once. Off by default: with the flag
  unset nothing changes. See `docs/identity.md`.
- `company-kb` can restrict handbook pages to groups (`groups: [people-ops]` front matter) and, with `--oidc-issuer`, `--oidc-jwks-url` and `--oidc-audience`, checks the caller's bearer JWT (RS256, `iss`, `aud`, `exp`) and shows each caller only the pages their `groups` claim allows. Off by default: without the flags every caller is anonymous and sees only unrestricted pages.
- `access-broker` (`platform/access-broker`, behind `LAB_IDENTITY`): Slack people sign in to the lab's Keycloak through a single-use link, their refresh token is kept encrypted in SQLite, and the Slack bot gets short access tokens for them from `POST /v1/token` (bearer `BROKER_BOT_TOKEN`). No token is ever logged.
- Slack bot: `userIDMode: identity`. The A2A client asks a credentials hook before every request (including stream reconnects) and sends the person's bearer token and email; the bot gets both from the access broker (`internal/identity`) with `BROKER_BOT_TOKEN`. Enabled by the `triggers/slack/deploy/identity` overlay when `LAB_IDENTITY` is set.
- Slack bot sign-in gate (identity mode): a person who is not signed in gets an only-you **Sign in to Acme** button; their message is held (`held.json` under `STATE_DIR`, 10 minutes, at most 5 per person) and answered once the access broker reports the sign-in on `POST /identity/events`. Approvals and answers wait for the requester's sign-in. `hack/secrets.sh` generates `SLACK_BOT_EVENTS_TOKEN` once and gives the broker and the bot the same value, so that endpoint asks for a bearer.
- Per-person identity demo (`LAB_IDENTITY=demo`): kagent passes the caller's
  token on to company-kb (`tokenPassthrough`, component
  `agents/company/identity`), company-kb checks it against Keycloak (component
  `company/identity`), and two restricted sample pages
  (`compensation-bands.md` for `people-ops`, `budget-fy27.md` for `finance`)
  join the handbook. `make demo-identity` (Tilt `try-identity`) shows Alice
  and Bob getting different answers to the same question; `hack/invoke.sh`
  sends a person's token with `INVOKE_AS=alice` or `KAGENT_BEARER`. With the
  flag unset the two new pages are hidden from every caller and nothing else
  changes. See `docs/identity.md`.
- trigger-bridge: with `LAB_IDENTITY` set (`identity/triggers/bridge`, which adds the `triggers/bridge/deploy/identity` component), the bridge sends a projected ServiceAccount token (audience `kagent-invocation`) instead of `X-User-Id`, so kagent owns the runs it starts by that ServiceAccount. New rule-file key `tokenFile`, overridden by `KAGENT_SA_TOKEN_FILE`.
- Slack bot (identity mode): the bot runs as the `trigger-bridge` ServiceAccount and follows and decides runs with no Slack requester (`/watch`, the approval fallback channel) with that account's token.
- With `LAB_IDENTITY` set, the kagent install runs the chart's oauth2-proxy
  against Keycloak (`platform/kagent/values-identity.yaml`): Tilt's
  `kagent-ui` port-forward now asks for a Keycloak login, bearer tokens are
  checked before they reach kagent, and `/agents/` (the A2A JSON-RPC path the
  Slack bot and `hack/invoke.sh` use) goes to the controller as a second
  upstream. `hack/invoke.sh` sends a person's token through the proxy.
  `make smoke-auth` (`hack/smoke-auth.sh`) checks what the proxy lets
  through, including paths through the proxy's own sign-in pages
  (`/login/../agents/...`). See `docs/identity.md`.
- Locked mode network lock (`LAB_IDENTITY=locked`): standard
  `networking.k8s.io/v1` NetworkPolicies in `platform/kagent-policy` (Tilt
  resource `kagent-policy`) let only the kagent UI, `kagent-oauth2-proxy`,
  trigger-bridge, the Slack bot, the controller itself and agent runtimes
  (through the Substrate egress gateway in `ate-system`) reach the kagent
  controller on 8083; its TLS port 8444 is closed. The UI accepts only the
  proxy, and company-kb only agent runtimes. `hack/cluster-up.sh` starts
  minikube with `--cni cilium` in locked mode (`LAB_CNI=calico` for Calico),
  and the new `hack/netpol-check.sh` stops a locked lab on a running cluster
  whose CNI does not enforce NetworkPolicy (`make nuke && make up` recreates
  it); `hack/netpol-check.sh --lab`, which `make smoke-auth` runs in locked
  mode, checks the lab's own policies and that each of their selectors
  matches a pod. `make smoke-auth` also checks that an unsigned token sent
  from inside an agent's sandbox gets nothing from the controller. The same
  policies work on EKS and GKE; see `docs/security.md`.
- `access-broker` vault and Connect pages (step 3, behind `LAB_IDENTITY`): a signed-in person connects their own Linear account from a single-use link (`POST /v1/connect-links`, `/connect/linear/start`, which names the account before leaving for Linear and binds the link to that browser with a cookie; Continue is a POST, and `/connect/linear/callback` refuses a browser that did not open the page). The broker registers itself once at Linear's MCP authorization server, registering again if Linear stops knowing that client (`invalid_client`), or uses a hand-made Linear OAuth app (`LINEAR_OAUTH_CLIENT_ID`/`LINEAR_OAUTH_CLIENT_SECRET`) with Linear's documented OAuth endpoints, overridable with `LINEAR_OAUTH_AUTHORIZE_URL`, `LINEAR_OAUTH_TOKEN_URL` and `LINEAR_OAUTH_REVOKE_URL`. Vendor tokens are stored encrypted and refreshed on demand. The bot can list (`GET /v1/users/{team}/{user}/connections`) and disconnect (`DELETE .../connections/{vendor}`) them. Vendor tokens are removed only on Disconnect, Sign out, or Linear refusing them, and never on an expired company sign-in. `access-broker inspect connections` lists connections without token values.
- `hack/broker.sh connect-link|connections|token <slack-user-id> [vendor]`
  calls the access broker's bot API by hand through its port-forward, with
  `BROKER_BOT_TOKEN` read from the cluster and sent on stdin; `token` prints
  the access token's claims, never the token. `hack/secrets.sh` copies an
  optional hand-made Linear OAuth app (`LINEAR_OAUTH_CLIENT_ID`,
  `LINEAR_OAUTH_CLIENT_SECRET` in `.env`, and `LINEAR_OAUTH_AUTHORIZE_URL`,
  `LINEAR_OAUTH_TOKEN_URL`, `LINEAR_OAUTH_REVOKE_URL` when set) into the
  broker's Secret, and `.env.example` documents them and `LINEAR_PER_USER`.
- `access-broker` MCP gateway at `/mcp/{vendor}` (step 3, behind `LAB_IDENTITY`). Agents call Linear's tools with the person's company JWT, which is checked for issuer, the `access-broker` audience and expiry. The broker then calls Linear with that person's own Linear token. Tools are listed from a catalog: a seed is embedded, and the catalog is refreshed from Linear at most hourly. People who have not connected still see the tools. Their calls return a clear "isn't connected" tool error, which is recorded so the bot can offer Connect (`POST /v1/users/{team}/{user}/missing/claim`). When Linear answers 401, the person's Linear tokens are removed. `access-broker catalog refresh linear --as <subject> [--print]` captures Linear's live tool list.
- Slack bot (identity mode, step 3): after an answer, the bot asks the access broker which vendors the person's tool calls needed but had not connected (`POST /v1/users/{team}/{user}/missing/claim`) and offers an only-you **Connect Linear** button. Once the broker reports `vendor_connected` (confirmed through `GET .../connections`), the person gets **Run again**, which asks the same question in the same thread and Session with a new message ID. Run again offers last an hour. After an approval or an answer resumes a run, the requester gets the same offer with Connect only.
- Slack bot (identity mode): `/agents connections` shows a person's sign-in and each vendor with Connect or Disconnect, plus Sign out (with a confirm dialog; it also disconnects every vendor); `/agents connect linear` connects Linear before asking; `/agents signout` signs out and forgets the person's held messages and thread Sessions. An unknown subcommand shows usage, and `/agents` alone still opens the agent menu. Without `LAB_IDENTITY`, `/agents` with any text opens the agent menu, as before.
- Linear as the person (`LINEAR_PER_USER=1` with `LAB_IDENTITY`): the Linear
  connector calls the access broker's MCP gateway with the asking person's
  token (component `agents/connectors/linear/identity`, rendered by
  `identity/agents/connectors/linear`), and the broker calls Linear with that
  person's own Linear token. `hack/secrets.sh` removes the shared
  `kagent/mcp-linear` Secret in that mode even if `LINEAR_API_KEY` is still
  in `.env`. `make demo-identity` gains a Linear section (Bob connected,
  Alice not). See `docs/identity.md` (walkthrough and offboarding) and
  `docs/security.md` (per-person vendor tokens); the later items are in
  `docs/roadmap.md`.

### Changed
- GitHub Actions are pinned to commit SHAs.
- CI discovers Go modules from `go.mod` files instead of a hard-coded list.
- `lint.yml` and `test.yml` renamed to `lint.yaml` and `test.yaml`.
- README: architecture diagram and troubleshooting moved to `docs/`.
- kagent 1.0.2 to 1.1.0 and Agent Substrate 1.0.0 to 1.1.0. The kagent chart's example agents stay off (`examples.enabled: false`), the ten `*-agent.enabled` values that neither chart reads are gone, and the OpenAI default model stays `gpt-5-mini`. `hack/kagent-install.sh` stops on a cluster that runs an older kagent minor unless `KAGENT_UPGRADE_IN_PLACE=1`. Action required: `make kagent-cli`, then `make nuke && make up`.
- Slack bot and trigger-bridge tested against kagent 1.1.0: the bot shows an
  MCP server's sign-in link (URL elicitation) on a paused run and on the
  approval card ("I signed in, continue"), Retry keeps sending a new message
  ID, and a repeated `?wait=true` webhook delivery whose first run is still
  going answers 202 `{"status":"running"}` instead of 502
  (`KAGENT_REPLAY_WAIT_EXPIRED`).
- `triggers/slack/deploy` manifests moved to `triggers/slack/deploy/base/` so the identity overlay can build on them; `kubectl kustomize triggers/slack/deploy` renders the same objects as before. The bot takes `--config-overlay` to lay a second file over `slack.yaml`.
- Slack app manifest: bot scopes `users:read` and `users:read.email`. Run `make slack-app` and reinstall the app once.
- Slack bot (identity mode): one kagent Session per thread and person. Answers are tagged with the person, each person recovers their own Session after a restart, `new` resets only the caller's, and someone joining another person's thread gets a Session of their own with the thread's agent (the newest Session of anyone in it), starting with the thread so far (30 messages, 6,000 characters) and a notice. Shared and perSlackUser modes are unchanged.
- With `LAB_IDENTITY` set, kagent turns on ServiceAccount authentication
  (`platform/kagent/values-identity.yaml`, authority `agent-lab`) and
  trigger-bridge uses its `identity` overlay, so webhook and Event runs are
  owned by the `trigger-bridge` ServiceAccount instead of `admin@kagent.dev`
  and no longer appear under the default user in the kagent UI.
  `hack/kagent-install.sh` now layers extra values files after `values.yaml`
  in order (OpenRouter, then identity). See `docs/security.md`.
- Slack bot (identity mode): new setting `identity.gatewayURL`, set in the identity overlay to `http://kagent-oauth2-proxy.kagent.svc.cluster.local:4180`. A person's calls (sends, streams and their reconnects, task reads, decisions) go through oauth2-proxy; the bot's own calls as its ServiceAccount, and as the shared user, still go to the controller (`gatewayURL`).
- With `LAB_IDENTITY` set, the concierge's hand-offs (`kagent-agents`,
  `invoke_agent`) go through oauth2-proxy with the asking person's token
  (`tokenPassthrough`, component `agents/company/identity`); with
  `LAB_IDENTITY=locked` the child Session belongs to that person.
  `make smoke-auth` checks a hand-off as Alice. See `docs/identity.md`.
- Slack bot (identity mode): new setting `identity.handoffAsRequester`, off by default and not set by the identity overlay. With it, a Session the concierge starts on another Agent with `invoke_agent` is read, approved and answered with the requester's own token, for a kagent that takes the child's owner from the token the concierge passes through the proxy. Without it (demo mode, kagent insecure) hand-offs stay with the shared user, as before.
- `LAB_IDENTITY=locked` switches kagent to `trusted-proxy` behind oauth2-proxy
  (`platform/kagent/values-locked.yaml`, `userIdClaim: email`): a header alone
  no longer selects a user. In that mode Tilt's `kagent-api` port-forward is
  oauth2-proxy too, `hack/invoke.sh` and the Tilt buttons send a person's
  token (`INVOKE_AS=alice`), `make sessions` points to the UI, and
  `make smoke-auth` adds the locked-mode cases. See `docs/security.md`
  (Front door) and `docs/troubleshooting.md`.
- Slack bot: new setting `identity.tokenOnly`, on only with `LAB_IDENTITY=locked` (`identity/triggers/slack-locked`, which adds the `triggers/slack/deploy/locked` component; `--config-overlay` may now be given more than once). With it a person's request carries their bearer token alone, no `X-User-Id`, as kagent's `trusted-proxy` mode requires, and hand-off Sessions are read and decided as the requester (replacing `identity.handoffAsRequester`). In demo mode the email still goes as `X-User-Id` beside the token, so kagent files each person's Sessions under them, and hand-offs stay with the shared user. ServiceAccount requests never send `X-User-Id`.
- Slack bot (identity mode): when kagent refuses to continue a person's Session (TASK_NOT_FOUND or UNAUTHORIZED, `a2a.IsNotOwner`), as it does for threads started before a switch of mode, the bot forgets it, tells the person in one line, and sends the message once more as a new Session with the thread so far and a new `messageId`. An approval or question card from such a Session is replaced with one line saying it belongs to an earlier conversation and to ask again.
- Slack app manifest: `/agents` gets the usage hint `[connections | connect linear | signout]`. Run `make slack-app` to push it.

[Unreleased]: https://github.com/kylecrawshaw/agent-lab/commits/main
