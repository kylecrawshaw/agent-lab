# Triggers: starting agent runs from inputs

kagent 1.0 exposes every Agent as an A2A endpoint on the controller:

```
POST http://kagent-controller.kagent.svc:8083/agents/<namespace>/<agent>     (JSON-RPC, method SendMessage)
GET  http://kagent-controller.kagent.svc:8083/agents/<namespace>/<agent>/.well-known/agent-card.json
```

A message without a `contextId` starts a new Session, and kagent deduplicates
on `messageId`. Anything that can make that HTTP call is a trigger. This
directory has one that covers the common cases.

## trigger-bridge

A small Go service (`triggers/bridge`) with four inputs and one output:

| Input | How it fires | Rule section |
|---|---|---|
| Kubernetes Events | watches `events.k8s.io/v1` cluster-wide, matches type, reason, kind, namespace and note text, with a per-object cooldown | `events:` |
| HTTP webhooks | `POST /webhooks/<rule>` renders the rule's prompt from the JSON body; `POST /invoke/<ns>/<agent>` sends the body as is | `webhooks:` |
| Timers | fires a prompt at an agent every `interval` (default 5m, minimum 30s), each time in a new Session. Ships off, with a commented `pr-checks` example that polls all checks on a repository's open pull requests | `polls:` |
| GitHub | `POST /github/webhook` takes a GitHub App's signed webhooks; `POST /github/actions/<rule>` takes calls from Actions jobs signed in with their OIDC token. Served on a separate port (8081) that a temporary cloudflared tunnel publishes; see [github/README.md](github/README.md) | `github:` |

All of them end in the same A2A `SendMessage` call. Everything is configured in
[`bridge/deploy/rules.yaml`](bridge/deploy/rules.yaml); Tilt turns it into a
ConfigMap whose name hashes its content, so saving the file rolls the bridge.

Behaviour worth knowing:

- **At most one Session per input.** The A2A `messageId` is derived from the
  rule plus the Event UID and resourceVersion, or from the webhook's
  `Idempotency-Key` / `X-Request-Id` header. kagent ignores a repeated id, so a
  restart or a retried delivery does not start a second run.
- **No history replay.** Events older than `--max-event-age` (5 minutes) are
  skipped when first seen, so starting the bridge does not send the cluster's
  backlog to your model provider.
- **Fire and forget by default.** Calls set A2A `returnImmediately`; the run
  continues in its Session and shows up in the kagent UI. Add `?wait=true` to a
  webhook to hold the request until the agent answers.
- **Identity.** Calls carry `X-User-Id: admin@kagent.dev`, the user kagent's
  default (unsecured) auth assigns, so the Sessions are listed in the UI and in
  `kagent agent session list`. Change `userID` in the rules if you turn on auth.

Try it once `make up` is running:

```bash
make demo-crash                       # crash-looping Pod -> crashloop-triage -> k8s-triage
make demo-alert                       # Alertmanager payload -> alert -> incident-report
curl -d 'What is Agent Substrate?' 'localhost:8090/webhooks/ask?wait=true'
curl -d '{"prompt":"list pods in demo"}' localhost:8090/invoke/kagent/k8s-triage
```

Run it outside the cluster against your kubeconfig:

```bash
cd triggers/bridge
go run ./cmd/trigger-bridge --config deploy/rules.yaml --kubeconfig ~/.kube/config --listen :8090
# with the kagent-api port-forward up, point gatewayURL at http://localhost:8083
```

## Why not khook (yet)

[khook](https://github.com/kagent-dev/khook) is kagent's own event trigger (a
`Hook` CRD with `pod-restart`, `oom-kill`, `probe-failed` and similar event
types). Its latest release, v0.0.4, calls kagent's 0.x A2A route
(`/api/a2a/<ns>/<agent>/`, A2A 0.x `message/send`). kagent 1.0 serves
`/agents/<ns>/<agent>` with A2A 1.0 `SendMessage`, so khook cannot reach a 1.0
install. When a khook release supports kagent 1.0, it can replace the `events:`
half of this bridge; the rule fields map closely onto its `Hook` spec.

## Other trigger ideas

- **Cron:** the bridge's `polls:` rules run an agent on an interval. For a real
  schedule, kagent 1.0 has scheduled runs in its gRPC API (no CRD or CLI
  command yet). A Kubernetes CronJob running `curl` against the A2A endpoint is
  the simplest stand-in.
- **Queues:** a consumer for NATS or Kafka is the same pattern as the webhook
  handler: decode, render a prompt, `SendMessage` with a stable `messageId`.
- **Callbacks:** A2A push notifications (`kagent agent invoke --push-url`) let a
  run call you back when it finishes instead of you waiting on it.
