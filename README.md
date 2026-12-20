# agent-lab

[![test](https://github.com/kylecrawshaw/agent-lab/actions/workflows/test.yaml/badge.svg)](https://github.com/kylecrawshaw/agent-lab/actions/workflows/test.yaml)
[![lint](https://github.com/kylecrawshaw/agent-lab/actions/workflows/lint.yaml/badge.svg)](https://github.com/kylecrawshaw/agent-lab/actions/workflows/lint.yaml)
[![security](https://github.com/kylecrawshaw/agent-lab/actions/workflows/security.yaml/badge.svg)](https://github.com/kylecrawshaw/agent-lab/actions/workflows/security.yaml)
[![License: Apache-2.0](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

A local lab for running AI agents on Kubernetes with
[kagent](https://kagent.dev) and [Agent Substrate](https://github.com/kagent-dev/substrate),
on minikube, driven by [Tilt](https://tilt.dev). It is meant as a base to
experiment on: change an agent, a trigger or the platform values, save, and
Tilt applies it.

It has two sets of examples:

- **Platform and engineering:** a hello agent, a Kubernetes triage agent that
  starts from cluster Events, and an incident report from an alert webhook.
- **A whole company:** agents for People Ops, Finance, IT and Marketing that
  answer from a company handbook over MCP, share a skills library, reach
  Stripe, Linear and GitHub through their hosted MCP servers, and talk to
  people in Slack. See [Company agents](#company-agents-slack-connectors-and-skills).

> **Contributing?** Most changes need no cluster: `make test` mirrors what CI runs.
> Start with [CONTRIBUTING.md](CONTRIBUTING.md). The [docs index](docs/README.md) has recipes for
> adding an agent, skill, connector or trigger; ideas for a first change are in
> [docs/good-first-issues.md](docs/good-first-issues.md).

**How the pieces fit.** kagent decides *what* an agent does: Agents, their
templates, models and MCP tools are CRDs (`api.kagent.dev/v1alpha3`). Agent
Substrate decides *where* it runs: each conversation (Session) is an actor in
a gVisor sandbox on a worker pod, suspended to a snapshot when idle and resumed
on the next message. kagent 1.0 installs and drives Substrate itself. The
diagram is in [docs/architecture.md](docs/architecture.md).

## Prerequisites

| Tool | Version | Notes |
|---|---|---|
| Docker | any recent | minikube's `docker` driver. Give Docker Desktop at least 12 GB of memory. |
| [minikube](https://minikube.sigs.k8s.io/docs/start/) | 1.39+ | first release with Kubernetes 1.37 |
| kubectl | 1.37+ | |
| [Helm](https://helm.sh/docs/intro/install/) | 3.x | the kagent CLI shells out to it |
| [Tilt](https://docs.tilt.dev/install.html) | 0.33+ | written against 0.38 |
| kagent CLI | **1.1.0** | `make kagent-cli` downloads the release binary into `./bin` and checks its SHA-256; the scripts use it first |
| jq, curl | | used by the scripts |
| Go | 1.27 | packs the skills library (Tilt runs it) and runs the tests; the images build in Docker |

`make preflight` checks them. Why Kubernetes 1.37: Substrate issues workload
identities with the `PodCertificateRequest` and `ClusterTrustBundle` APIs, which
are served at `certificates.k8s.io/v1` from 1.37 on. `hack/cluster-up.sh`
refuses to continue if they are missing.

On Linux hosts, raise the inotify limits if you have not already
(`cluster-up.sh` warns when they are low):

```bash
sudo sysctl -w fs.inotify.max_user_instances=8192 fs.inotify.max_user_watches=1048576
```

## Model API keys

Keys live only in `.env`, which is gitignored, and in Kubernetes Secrets in
the cluster. Nothing in the repo holds a key.

```bash
make env          # copies .env.example to .env
$EDITOR .env      # set MODEL_PROVIDER and its key, e.g. OPENAI_API_KEY=...
```

- `MODEL_PROVIDER` (OpenAI, Anthropic, AzureOpenAI, Gemini, Ollama or
  [OpenRouter](#openrouter)) picks the
  provider of the `default-model-config` ModelConfig that every example agent
  uses. `kagent install` reads the matching key from the environment and stores
  it in a Secret (for example `kagent-openai`).
- Any other key you set (`OPENAI_API_KEY`, `ANTHROPIC_API_KEY`) is written to its
  own Secret too, read from stdin rather than the command line, so you can add
  a second ModelConfig. See [`agents/models/anthropic.yaml`](agents/models/anthropic.yaml).
- Ollama needs no key.

### OpenRouter

[OpenRouter](https://openrouter.ai) serves many models behind one key and one
OpenAI-compatible API. Create a key at <https://openrouter.ai/keys> and set
`OPENROUTER_API_KEY` in `.env` (or export it in your shell).

```bash
make openrouter PROMPT="Say hello in five words."
OPENROUTER_MODEL=anthropic/claude-opus-5.5 hack/openrouter.sh "Say hello."
```

[`hack/openrouter.sh`](hack/openrouter.sh) sends one request to OpenRouter's
Responses API, with no cluster involved, and reports a bad key, an unknown
model slug, spent credits, rate limits and incomplete responses in plain
words. Models are picked by slug from <https://openrouter.ai/models>; the
default is `anthropic/claude-sonnet-5.5`.

To run every example agent on OpenRouter, set `MODEL_PROVIDER=OpenRouter` in
`.env`, and `OPENROUTER_MODEL` to choose the slug. kagent has no OpenRouter
provider, so `hack/kagent-install.sh` installs with the OpenAI provider and
points `default-model-config` at `https://openrouter.ai/api/v1`, with the key
in the `kagent-openrouter` Secret. No `OPENAI_API_KEY` is needed.
It uses Chat Completions, kagent's default format, since kagent's docs say
native tool use isn't supported yet on the Responses API.

The concierge and the four handbook agents (People Ops, Finance, IT,
Marketing) run on `anthropic/claude-haiku-5.5` through OpenRouter whatever
the default provider is; see
[`agents/company/model-haiku.yaml`](agents/company/model-haiku.yaml). The
connector, engineering and brand agents use `default-model-config`.

To use it next to another default provider instead, apply
[`agents/models/openrouter.yaml`](agents/models/openrouter.yaml) and set a
template's `modelConfig.name` to `openrouter`.

## Bring it up

```bash
make up
```

That starts minikube (profile `agent-lab`, Kubernetes 1.37, 6 CPUs, 12 GB, all
overridable in `.env`) and runs `tilt up`. Open the Tilt UI at
<http://localhost:10350> and watch the resources come up in order:

| Resource | What it does | Local URL |
|---|---|---|
| `cluster` | checks the node: proxy ARP for gVisor networking, the 1.37 certificate APIs | |
| `kagent` | `kagent install`: kagent, Agent Substrate, PostgreSQL, CA/JWT pools, the `kagent-default` WorkerPool and Harnesses | |
| `kagent-ui` | port-forward to the kagent UI | <http://localhost:8082> |
| `kagent-api` | port-forward to the controller: A2A gateway and gRPC API | <http://localhost:8083> |
| `lgtm` | Grafana with Loki (logs), Tempo (traces) and Prometheus (metrics) | <http://localhost:3000> |
| `alloy` | collects pod logs, Events, metrics and OTLP traces into `lgtm` | |
| `kube-state-metrics`, `mcp-grafana` | object-state metrics; Grafana's MCP server, which agents query | |
| `agents`, `agents-ready` | applies `agents/` and waits until every Agent is Ready | |
| `trigger-bridge` | Events and webhooks in, agent runs out | <http://localhost:8090/webhooks> |
| `registry`, `skills` | the minikube registry addon, and the skills library packed and pushed to it | <http://localhost:5000/v2/> |
| `company-kb` | the handbook MCP server | <http://localhost:8091/mcp> |
| `design-studio` | image generation MCP server; serves the images it makes | <http://localhost:8092/images/> |
| `company-agents` | People Ops, Finance, IT, Marketing, the brand designer and the concierge | |
| `secrets` | Slack and connector keys from `.env` as Secrets | |
| `connector-stripe`, `-linear`, `-github` | appear only when their key is in `.env` | |
| `slack-bot` | appears only when both Slack tokens are in `.env` | |
| `flaky-api` | crash-looping demo app (starts only when you trigger it) | |
| `try-hello`, `try-webhook`, `try-alert`, `try-company` | one-click examples | |
| `keycloak`, `keycloak-seed` | appear only with `LAB_IDENTITY` in `.env`: Keycloak with the people `alice` and `bob` ([per-person identity](#per-person-identity)) | <http://localhost:8094> |
| `access-broker` | appears only with `LAB_IDENTITY`: sign-in pages for Slack and the token API the bot calls | <http://localhost:8093/healthz> |
| `try-identity` | appears only with `LAB_IDENTITY`: Alice and Bob ask the same question | |

The first `kagent` step pulls the Substrate, kagent, PostgreSQL and object
store images and installs six Helm releases, so give it several minutes. Saving any file under `platform/kagent/`
re-runs it as a `helm upgrade`.

## Try it

```bash
make invoke                                     # hello agent, default prompt
make invoke AGENT=k8s-triage PROMPT="What is running in kube-system?"
make demo-crash                                 # deploy a crash-looping Pod ...
                                                # ... the bridge sends it to k8s-triage
make demo-alert                                 # Alertmanager payload -> incident-report (JSON answer)
curl -d 'What is Agent Substrate?' 'localhost:8090/webhooks/ask?wait=true'
```

`make invoke` is `hack/invoke.sh`, a plain `curl` to kagent's A2A endpoint, so
it doubles as the reference for calling an agent from anything else:

```bash
curl -s localhost:8083/agents/kagent/hello \
  -H 'Content-Type: application/json' -H 'X-User-Id: admin@kagent.dev' \
  -d '{"jsonrpc":"2.0","id":"1","method":"SendMessage",
       "params":{"message":{"messageId":"1","role":"ROLE_USER","parts":[{"text":"hi"}]}}}'
```

### The example agents

| Agent | Shows | Triggered by |
|---|---|---|
| [`hello`](agents/hello/agent.yaml) | the minimum: an AgentTemplate, an Agent and a Harness reference | `make invoke`, the `ask` webhook |
| [`k8s-triage`](agents/k8s-triage/agent.yaml) | MCP tools from the bundled tool server; read-only tools run freely, `k8s_rollout` and `k8s_scale` wait for your approval in the UI | crash-looping or unhealthy Pods in `demo` |
| [`incident-report`](agents/incident-report/agent.yaml) | a sub-agent (it calls `k8s-triage` as a tool) and `outputSchema`, so its answer is JSON you can parse | the `alert` webhook |

The approval step is the interesting part of `make demo-crash`: the triage run
starts unattended from a Kubernetes Event, investigates with read-only tools,
and if it decides a rollout restart is the fix, it pauses in the kagent UI until
you approve it.

### Triggers

See [triggers/README.md](triggers/README.md). In short: the bridge watches
Events and serves webhooks, both configured in
[`triggers/bridge/deploy/rules.yaml`](triggers/bridge/deploy/rules.yaml), and
calls the A2A endpoint with a `messageId` derived from the input so a retry
never starts a second run.

## Company agents, Slack, connectors and skills

The same platform, used for a company's internal agents rather than for
operations. Everything here belongs to Acme Co., a made-up company whose
handbook lives in [`company/`](company/README.md).

```bash
make ask PROMPT="I just joined. How many PTO days do I get, and what is the hotel cap in New York?"
make invoke AGENT=finance-ops PROMPT="Is a 420 dollar team dinner for 7 people within policy?"
make invoke AGENT=marketing-writer PROMPT="Write a two-line customer email about tomorrow's 30-minute maintenance window."
make invoke AGENT=brand-designer PROMPT="Make a LinkedIn graphic for our instant payouts feature."
```

| Agent | For | Tools | Skills |
|---|---|---|---|
| [`concierge`](agents/company/concierge.yaml) | anyone; the default in Slack | the five agents below as sub-agents | meeting-notes, weekly-update |
| [`people-ops`](agents/company/people-ops.yaml) | PTO, leave, benefits, onboarding | company handbook | policy-answer, meeting-notes |
| [`finance-ops`](agents/company/finance-ops.yaml) | expense and travel questions, expense checks | company handbook | policy-answer, expense-review |
| [`it-helpdesk`](agents/company/it-helpdesk.yaml) | access, devices, security how-tos | company handbook | policy-answer |
| [`marketing-writer`](agents/company/marketing-writer.yaml) | copy in the brand voice | handbook search and read | brand-voice, customer-email, weekly-update |
| [`brand-designer`](agents/company/brand-designer.yaml) | images in the brand's visual identity | handbook search and read, `generate_image` | brand-visuals, brand-voice |
| [`revenue-analyst`](agents/connectors/stripe/stripe.yaml) | Finance, from live Stripe data | Stripe MCP (writes need approval) | weekly-update |
| [`project-coordinator`](agents/connectors/linear/linear.yaml) | status updates from Linear | Linear MCP, read-only | weekly-update, meeting-notes |
| [`release-notes-writer`](agents/connectors/github/github.yaml) | release notes from merged PRs | GitHub MCP, read-only | brand-voice |
| [`coder`](agents/connectors/github/coder.yaml) | code changes as pull requests, on the Claude harness | GitHub MCP (writes need approval), shell and git in the sandbox | |

What each piece shows:

- **Slack as the front door.** [`triggers/slack/`](triggers/slack/README.md):
  a Socket Mode bot (no public URL) that routes `@acme-agents` mentions, DMs
  and `finance:`-style prefixes to agents, keeps one kagent Session per Slack
  thread, and links the kagent UI when a run waits for approval.
- **An internal system over MCP.** `company-kb` is a small MCP server in the
  cluster in front of the handbook, the pattern for a wiki, an HR system or a
  ticket queue.
- **Shared brand rules, and a tool that holds its own key.** The
  [`brand-designer`](agents/company/brand-designer.yaml) makes images. The
  visual identity is a handbook page
  ([`brand-guidelines.md`](company/handbook/brand-guidelines.md)) and the
  [`brand-visuals`](skills/acme/brand-visuals/SKILL.md) skill says how to turn
  it into an image prompt, so any agent given both draws to the same brand.
  [`design-studio`](company/mcp-studio) calls an OpenRouter image model with
  `OPENROUTER_API_KEY` from a Secret and returns a link; the key never enters
  a sandbox. Each image costs a few cents.
- **Hosted MCP connectors.** [`agents/connectors/`](agents/connectors/README.md):
  Stripe, Linear and GitHub through the vendors' own MCP servers, each
  switched on by putting its key in `.env`.
- **A shared skills library.** [`skills/`](skills/README.md): seven `SKILL.md`
  skills packed into an OCI image, pinned by digest, and shared by agents in
  different departments. Edit a skill, save, and the agents pick it up.
- **Delegation.** The concierge doesn't know any policy itself; it hands the
  question to the right department agent, and each of those runs in its own
  Substrate sandbox.

### Per-person identity

Optional, and off unless `LAB_IDENTITY=demo` is in `.env`. Two lab people,
Alice (People Ops) and Bob (Finance), sign in to Keycloak, and company-kb
answers each as themselves: the same question about salary bands gets Alice
the restricted `compensation-bands.md` page and Bob nothing.

```bash
make demo-identity                     # Alice, Bob and no token, side by side
INVOKE_AS=alice make ask PROMPT="What is the salary band for a Senior Engineer?"
make token USER=bob                    # a lab access token
```

In Slack each person signs in once from an only-you button. Setup, what is
checked and what is not yet: [docs/identity.md](docs/identity.md).

## Look inside a run

| Where | What you see |
|---|---|
| kagent UI, <http://localhost:8082> | agents, every Session (including the ones triggers start), messages, tool calls, pending approvals |
| `kagent agent session list` / `kagent agent session get <id>` | the same from the CLI (`make sessions`) |
| Grafana, <http://localhost:3000> (no login) | Explore has three datasources. **Loki**: every container's logs, labelled `namespace`, `pod`, `container` and `app`, and Kubernetes Events under `{job="kubernetes-events"}`. **Prometheus**: container CPU and memory from cAdvisor and object state from kube-state-metrics (`kube_pod_container_status_restarts_total` and friends). **Tempo**: traces from the kagent controller (A2A gateway, sessions) and from each agent runtime: `chat` and `execute_tool` spans with GenAI attributes. `captureContent` is on, so prompts and model output are recorded on the spans. |
| `kubectl -n kagent get agents,agenttemplates,harnesses,modelconfigs,remotemcpservers` | agent readiness, revisions and warnings in `.status` |
| `kubectl -n kagent get workerpools` and `kubectl -n ate-system get pods` | Substrate's worker pool and control plane |
| `hack/ate.sh get actors -a kagent` | Substrate's view: one actor per Session, its state (running or suspended) and snapshot. Needs the [`kubectl-ate`](https://github.com/kagent-dev/substrate) plugin v1.1.0. |
| `kubectl -n kagent-triggers logs deploy/trigger-bridge` | which rule matched, which agent it called, the Session's contextId |
| `kubectl -n kagent-triggers logs deploy/slack-bot` | each Slack message, the agent it went to and the Session's contextId |
| `kubectl -n kagent get remotemcpservers -o wide` | each MCP server's status and the tools kagent discovered (`.status.discoveredTools`) |

The stack is in [`platform/observability/`](platform/observability):
[Alloy](platform/observability/config.alloy) tails logs through the Kubernetes
API, scrapes metrics, receives OTLP, and sends it all to one `lgtm` pod
(Grafana's `otel-lgtm` development image). Data
lives in that pod and goes when it restarts.

**Ask an agent instead.** `k8s-triage` has Grafana's MCP server
([`mcp-grafana`](platform/observability/mcp-grafana.yaml), read-only), so it
can query all three stores, and its system prompt says what is in each:

```bash
make invoke AGENT=k8s-triage PROMPT="flaky-api in demo keeps restarting. How many restarts in the last 30 minutes, and what do its logs say before it dies?"
```

Tracing is configured in [`platform/kagent/values.yaml`](platform/kagent/values.yaml)
under `config.telemetry` (controller) and `config.runtimeDefaults.telemetry`
(agent runtimes), which point at Alloy. Point both at another OTLP endpoint (an
OpenTelemetry Collector, Honeycomb) to send traces elsewhere; kagent adds the sandbox
egress grant for the endpoint itself. Use full DNS names: Substrate's egress
policy refuses short ones from inside a sandbox.

## Tear down

```bash
make down        # tilt down: removes agents, bridge, Slack bot, company-kb, Grafana, demo (kagent stays)
make uninstall   # kagent uninstall --delete-worker-pools
make stop        # stop minikube, keep its state
make nuke        # delete the minikube profile
```

Moving a lab to `LAB_IDENTITY=locked` needs a cluster whose CNI enforces
NetworkPolicy, so it is the one identity step that recreates the cluster:
`make nuke && make up` starts minikube with `--cni cilium` (`LAB_CNI=calico`
for Calico). See [docs/identity.md](docs/identity.md#moving-from-demo-to-locked).

### Upgrading from kagent 1.0.2

The lab now pins kagent 1.1.0 and Agent Substrate 1.1.0, and crosses a kagent
minor version on a fresh cluster:

```bash
git pull
make kagent-cli  # the pinned 1.1.0 CLI into ./bin
make nuke && make up
```

This loses what `make nuke` always loses (Sessions, Grafana data, generated
Secrets). On a cluster that still runs 1.0.2, `hack/kagent-install.sh` stops
and says so; `KAGENT_UPGRADE_IN_PLACE=1` lets it try a Helm upgrade in place
instead, which is untested here (see
[docs/troubleshooting.md](docs/troubleshooting.md)).

The repo used to be called `inference`, and so was its minikube profile. If
you made a cluster before the rename, remove it with `minikube delete -p inference`.

## What does not run on minikube

- **micro-VM sandboxes.** Substrate's `microvm` sandbox class needs `/dev/kvm`
  on the node. minikube's docker driver does not pass it through, so only the
  gVisor class is used (it is kagent's default, `gvisor-default`).
- **khook.** kagent's own event trigger still targets the kagent 0.x API; see
  [triggers/README.md](triggers/README.md#why-not-khook-yet). The trigger
  bridge does the same job in the meantime.
- **A Substrate trace UI.** Substrate has none of its own; its traces go to
  whatever OTLP backend you configure, which here is Tempo (in Grafana).
- **Slack and the hosted MCP servers need the internet and your accounts.**
  The bot connects out to Slack, so no tunnel is needed, but it needs a Slack
  app you create (five minutes, see [triggers/slack/README.md](triggers/slack/README.md)).
  The connectors need real Stripe, Linear or GitHub keys; nothing here mocks
  them.
- **Durable state.** PostgreSQL is the CLI's bundled development instance
  (no pgvector, no backups), and Grafana's stores keep their data in the pod. `make nuke`
  loses everything.

## Where to experiment next

Step-by-step versions of the first few are in [docs/recipes.md](docs/recipes.md).

- **Your own agent:** copy `agents/hello/`, change the system prompt, add it to
  `agents/kustomization.yaml` and to the `objects` list of the `agents`
  resource in the `Tiltfile`.
- **Your own tools:** run an MCP server in the cluster, register it with a
  `RemoteMCPServer`, and bind it in an AgentTemplate's `tools`. A Tilt
  `docker_build` with live update makes the inner loop fast.
- **Other harnesses:** the install also creates `codex-default` and
  `claude-default` Harnesses. Point an Agent's `harnessRef` at one to run the
  same template on a different runtime (each needs a model its runtime
  supports). The [`coder`](agents/connectors/README.md#the-coding-agent) agent
  runs on `claude-default`.
- **Model comparison:** apply `agents/models/anthropic.yaml` and switch a
  template's `modelConfig`.
- **Egress control:** `EgressPolicy` objects grant a runtime extra network
  access; the default only allows the model and tool hosts kagent infers. An
  Agent gets a policy by naming it in `egressPolicyRefs`.
- **Observability for another agent:** bind the `grafana` RemoteMCPServer in
  its template, as `k8s-triage` does, and tell it which datasource holds what.
- **Suspend and resume:** leave a Session idle, watch its actor suspend with
  `hack/ate.sh get actors -a kagent`, then send it another message.
- **Alerting loop:** install kube-prometheus-stack and add an Alertmanager
  `webhook_config` pointing at `http://trigger-bridge.kagent-triggers.svc:8080/webhooks/alert`.
- **GitOps:** everything except the install is plain manifests or kustomize.
  `kagent install --dry-run` writes the exact Helm commands and values, a
  starting point for managing the install from Argo CD or Flux instead.

## Repo layout

```
Tiltfile                     dev loop: cluster check, install, agents, bridge, demo
Makefile                     shortcuts; `make help`
.env.example                 model keys and overrides (copy to .env, gitignored)
docs/                        index, architecture, recipes, troubleshooting, security, releasing
hack/                        cluster-up/down, kagent install/uninstall, invoke, port-forward, ate
platform/kagent/             kagent CLI config (pinned versions) and chart values
platform/observability/      Grafana stack (Loki, Tempo, Prometheus), Alloy, mcp-grafana
platform/keycloak/           Keycloak and realm acme, for per-person identity (LAB_IDENTITY)
platform/access-broker/      Go service: Slack sign-in pages and per-person tokens (LAB_IDENTITY)
identity/                    kustomize roots that add the identity components to company/ and agents/company
agents/                      example AgentTemplates and Agents (kustomize)
agents/company/              People Ops, Finance, IT, Marketing, brand designer, concierge
agents/connectors/           Stripe, Linear, GitHub hosted MCP servers and their agents
agents/skills-library/       pins the skills image digest into AgentTemplates
skills/acme/                 the skills library (one folder per SKILL.md)
company/                     fictional handbook, the company-kb MCP server and design-studio (images)
tools/skillpack/             packs a skills library into a reproducible OCI image
triggers/bridge/             Go service: Kubernetes Events and webhooks -> A2A (and the slack-bot binary)
triggers/slack/              Slack app manifest and slack-bot config
demo/                        crash-looping app and a sample Alertmanager payload
test/hack/                   bats tests for the hack/ scripts
```

## Troubleshooting

See [docs/troubleshooting.md](docs/troubleshooting.md).

## Contributing and license

See [CONTRIBUTING.md](CONTRIBUTING.md) and the [Code of Conduct](CODE_OF_CONDUCT.md).
Report security issues as described in [SECURITY.md](SECURITY.md).

agent-lab is licensed under the [Apache License 2.0](LICENSE).
