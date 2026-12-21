# GitOps cluster: Argo CD on your Mac, shared over Tailscale

`make up` is the dev loop: Tilt builds and applies what you save. This directory
is the other way to run the lab, for when teammates should use it too:

- a **second minikube profile**, `agent-lab-gitops`, so it never fights Tilt
  over the dev cluster;
- **Argo CD** deploys everything from this repo (an app-of-apps in
  [`apps/`](apps)), using the images CI publishes to GHCR;
- every UI is reachable **only over your tailnet**, through the Tailscale
  Kubernetes operator, each on its own HTTPS name;
- teammates use **kubectl as their tailnet identity** through the operator's
  API server proxy, so nobody gets a kubeconfig with certificates in it.

Nothing is exposed to the internet. The Slack bot uses Socket Mode (it dials
out to Slack), so it needs no tunnel or public URL either.

## What you get

| App | Tailnet name | Who | What |
|---|---|---|---|
| Grafana | `agent-lab-grafana` | admins, teammates | logs, metrics, traces; visitors are Editor, `admin` for you |
| design-studio | `agent-lab-studio` | admins, teammates | images the brand-designer agent links to |
| kagent UI | `agent-lab-kagent` | admins | agents, Sessions, tool approvals |
| Argo CD | `agent-lab-argocd` | admins | sync state; user `admin` |
| A2A API | `agent-lab-api` | admins | kagent's A2A gateway, for scripts |
| webhooks | `agent-lab-webhooks` | admins | the trigger bridge's webhook rules |
| Kubernetes API | `agent-lab-k8s` | admins (cluster-admin), teammates (read-only in the lab's namespaces) | `tailscale configure kubeconfig agent-lab-k8s` |

Teammates use the agents themselves from Slack. `make gitops-password` prints
the Argo CD and Grafana admin passwords.

Each name is `https://<name>.<your tailnet>.ts.net`. Who reaches what is set by
the tag on each ingress ([`tailnet/ingress.yaml`](tailnet/ingress.yaml)) and
the grants in [`tailscale/policy.hujson`](tailscale/policy.hujson).

Why the split:

- **kagent UI is admin-only.** It has no login: everyone who reaches it acts as
  `admin@kagent.dev` and can approve tool calls that run with your Stripe and
  GitHub keys. To give a teammate the UI, move them to the admins group, or
  change its ingress tag to `tag:agent-lab-apps`, knowing that.
- **Grafana visitors are Editors, not Admins.** An Admin can add a data source
  pointing at any service in the cluster, which would reach the admin-only
  A2A API and webhooks. The built-in `admin` user gets a random password from
  `make gitops-up` instead of Grafana's default.
- **No prompts on traces.** `platform/kagent/gitops-values.yaml` turns off
  `captureContent` on this cluster, so teammates in Grafana can't read
  everyone's conversations, and drops the chart's `k8s-agent`, whose tools can
  change the cluster. The dev cluster keeps both.

## How it fits together

```
make gitops-up (hack/gitops-up.sh)
  ├─ minikube profile agent-lab-gitops        hack/cluster-up.sh, Kubernetes 1.37
  ├─ kagent + Agent Substrate                 hack/kagent-install.sh (the kagent CLI)
  ├─ skills library -> that cluster's registry hack/skills-publish.sh
  ├─ Secrets/ConfigMaps from .env             model keys, Slack, connectors,
  │                                           tailscale/operator-oauth, agent-lab-tailnet
  ├─ Argo CD                                  Helm, argocd-values.yaml
  └─ root Application "agent-lab"             root-app.yaml -> apps/
       wave  0  observability, agents, company, trigger-bridge
       wave  1  company-agents, slack-bot,
                tailscale-operator            Helm chart, API server proxy on
       wave  2  tailnet-access                ingresses + RBAC (tailnet/)
```

Why some steps stay outside Argo CD:

- **kagent and Substrate:** `kagent install` installs six Helm releases and
  also creates Substrate's CA and JWT pools, which no chart does. It stays the
  CLI, exactly as in the dev loop; re-running `make gitops-up` upgrades it.
- **The skills library:** it is an OCI image pushed into the cluster's own
  registry addon. Its digest depends only on `skills/`, so the image pushed
  from a checkout of the deployed revision is the one the committed
  `agents/skills-library/skills-digest.yaml` names.
- **Secrets and your tailnet's domain:** they come from `.env` and never go
  into git. The domain sits in an `agent-lab-tailnet` ConfigMap in each
  namespace that needs it; the overlays in [`overlays/`](overlays) read it so
  Grafana, design-studio and the Slack bot hand out tailnet links.
- **Argo CD itself:** installed and upgraded by the script, not by itself.

## Size

The GitOps profile defaults to **6 CPUs and 14 GB** (`GITOPS_CPUS`,
`GITOPS_MEMORY`): the dev lab's 12 GB plus about 2 GB for Argo CD, the
Tailscale operator and its six proxy pods. Docker Desktop needs at least
16 GB for it. Running it next to the dev cluster (`make up`) takes about
28 GB of Docker memory, so on a 32 GB MacBook run one at a time
(`make stop` / `make gitops-stop`).

## Setup, in order

### 1. Tools

Everything in the main README's [Prerequisites](../../README.md#prerequisites),
including `make kagent-cli`. No Argo CD CLI or Tailscale CLI is needed on the
Mac for the cluster; the Tailscale app is only for you to reach the apps.

### 2. In the Tailscale admin console

1. **DNS:** turn on **MagicDNS** and **HTTPS Certificates**. Note your tailnet
   DNS name (looks like `tail1234.ts.net`).
2. **Access controls:** merge [`tailscale/policy.hujson`](tailscale/policy.hujson)
   into your policy. Put real logins in `group:agent-lab-admins` and
   `group:agent-lab-teammates`, and the same logins in its `tests` (the
   console runs them on every save and refuses a policy that fails, which
   catches a leftover allow-all rule). The `tagOwners` must be in place
   before the next step, because the OAuth client is tagged
   `tag:k8s-operator`.
3. **Settings → OAuth clients → Generate OAuth client:** write scope on
   **Devices → Core**, **Keys → Auth Keys** and **General → Services**, each
   with tag `tag:k8s-operator`. Copy the client ID and secret; the secret is
   shown once.

### 3. `.env`

```bash
make env   # if you have no .env yet
```

Add to `.env` (it is gitignored):

```bash
TS_OAUTH_CLIENT_ID=...
TS_OAUTH_CLIENT_SECRET=...
TS_TAILNET_DOMAIN=tail1234.ts.net
```

The model key, `OPENROUTER_API_KEY` (the company agents run on Haiku through
OpenRouter) and the Slack tokens are the same ones the dev loop uses. Without
both Slack tokens the `slack-bot` app stays Degraded; everything else works.

To deploy a fork or a branch instead of `main` (for example, to try this
directory before it is merged), set `GITOPS_REPO` and `GITOPS_REVISION`, and
run from a checkout of that same revision.

The script pushes skills through `localhost:5002` so it never meets Tilt's
forward or macOS AirPlay Receiver on 5000; set `GITOPS_REGISTRY_PORT` if 5002
is taken.

### 4. Bring it up

```bash
make gitops-up
make gitops-status   # every app Synced and Healthy, six ingresses with an address
```

Before it creates anything, the script checks `.env`, that Tailscale accepts
the OAuth client, that `GITOPS_REVISION` exists and matches your `skills/`,
that Docker has enough memory, that the registry port is free, and that no
`agent-lab-*` devices are left on the tailnet from an earlier cluster. Each
failure says what to fix.

The first run pulls the kagent, Substrate and Argo CD images and takes a while.
Your kubectl context is left as it was; the new cluster is context
`agent-lab-gitops`.

On the Machines page you should now see `agent-lab-k8s` (the operator) and six
`agent-lab-*` proxies. Open `https://agent-lab-argocd.<tailnet>.ts.net`, sign
in as `admin` with the password from `make gitops-password`, then change it
under User Info and delete the initial one:
`kubectl --context agent-lab-gitops -n argocd delete secret argocd-initial-admin-secret`.
For the `argocd` CLI, use `argocd login agent-lab-argocd.<tailnet>.ts.net --grpc-web`.

Argo CD syncs whatever lands on `GITOPS_REVISION`, with cluster-admin. The
repo is public, so turn on branch protection with required reviews for that
branch in GitHub.

### 5. Keep the Mac awake

The apps are only up while the Mac is. On power: System Settings → Battery →
Options → **Prevent automatic sleeping on power adapter when the display is
off**, or run `caffeinate -dims` in a terminal while you share it. Docker
Desktop should start at login. After a restart, run `make gitops-up` again: it
re-applies the node's proxy ARP setting, which resets when the node restarts.

### 6. Teammates

Invite them to your tailnet as members (sharing a device doesn't put them in
your groups, so they'd get no access) and add their logins to
`group:agent-lab-teammates`. Then they:

```bash
# Install Tailscale and sign in, then open the apps by name, e.g.
open https://agent-lab-grafana.tail1234.ts.net

# Read-only kubectl in the lab's namespaces, as their tailnet identity:
tailscale configure kubeconfig agent-lab-k8s
kubectl get agents -n kagent
```

For the agents themselves, add them to the Slack workspace where the bot
lives.

## Day 2

- **Change an agent, a rule or a dashboard:** merge to the branch Argo CD
  follows; it syncs within about three minutes (or press Refresh in the UI).
- **Roll out new images:** CI publishes `sha-<short sha>` for every push to
  `main`. Bump `newTag` in [`overlays/images/kustomization.yaml`](overlays/images/kustomization.yaml).
  Do this once right after this directory merges: the pinned `sha-7a015f8`
  predates the Slack bot's `KAGENT_UI_URL`, so until then its approval links
  say localhost.
- **Change a skill:** `make skills`, commit the new digest, merge, then
  `make gitops-up` to push the new image into the cluster's registry.
- **Change kagent's values** (`platform/kagent/`): `make gitops-up`.
- **Give someone admin:** move them to `group:agent-lab-admins` in the tailnet
  policy. Rights follow within a minute; nothing in the cluster changes.

## Not in the GitOps cluster (yet)

- **Connectors (Stripe, Linear, GitHub):** the Tiltfile adds them to the
  concierge's sub-agents only when their key is in `.env`, which a static
  manifest can't do. The keys still become Secrets; deploying a connector pack
  needs an overlay of `agents/company` with that sub-agent added.
- **The crash-looping demo** (`demo/`) and the `try-*` buttons.
- **Webhooks from outside the tailnet:** if Alertmanager in another cluster or a
  SaaS service has to call the trigger bridge, that one path needs public
  ingress (a Cloudflare Tunnel with Cloudflare Access is the usual choice).
  Nothing here sets that up.

## Tear down

```bash
make gitops-stop   # stop the profile, keep everything
make gitops-nuke   # remove the tailnet ingresses (their devices go too), then delete the profile
```

After `gitops-nuke`, remove the operator's own device, `agent-lab-k8s`, on the
Machines page. If the cluster was stopped when you ran it, the proxies can't
log out, so remove every `agent-lab-*` machine there; the next `gitops-up`
refuses to start while any are left. Revoke the OAuth client if you are done
with it.

## Troubleshooting

| Symptom | Likely cause |
|---|---|
| Grafana's data source tools fail for `k8s-triage` | mcp-grafana now signs in as `admin` with the `grafana-admin` Secret; check that it exists in `observability` and restart `mcp-grafana` |
| `tailscale-operator` pod in CrashLoopBackOff, OAuth or "requested tags" error | the OAuth client lacks a scope, isn't tagged `tag:k8s-operator`, or `tagOwners` is missing a tag |
| ingress has no address, proxy pod logs "requested tags ... are invalid or not permitted" | `tag:agent-lab-apps` / `tag:agent-lab-admin` not owned by `tag:k8s-operator` in the policy |
| name resolves but the browser can't connect | your login isn't in a group the grant allows, or HTTPS certificates are off |
| first HTTPS load is slow | Tailscale fetches the certificate on the first request |
| `kubectl` through `agent-lab-k8s` says Forbidden | no `tailscale.com/cap/kubernetes` grant for you, so you have no Kubernetes groups |
| `company-agents` not Ready, skill pull errors | the skills image isn't in this cluster's registry: `make gitops-up` |
| `slack-bot` Degraded | no `SLACK_BOT_TOKEN`/`SLACK_APP_TOKEN` in `.env`; add them and `make gitops-up` |
| `lgtm`, `design-studio` or `slack-bot` in CreateContainerConfigError | the `agent-lab-tailnet` ConfigMap is missing in its namespace: `make gitops-up` |
| Slack approval links still say localhost | the published `trigger-bridge` image predates `KAGENT_UI_URL`; bump `overlays/images` |
