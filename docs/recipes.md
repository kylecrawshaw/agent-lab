# Recipes

Short checklists for the four things people add most. They describe how the
repository is wired today (read from the `Tiltfile`, the kustomizations and the
existing agents); none of them need a cluster to write, but you need a running
lab (`make up`) to see the result. Run `make test` before opening a pull
request.

## Add an agent

Engineering-style agents live in `agents/`; company agents in `agents/company/`.

1. Copy [`agents/hello/agent.yaml`](../agents/hello/agent.yaml) to
   `agents/<name>/agent.yaml`. It holds an `AgentTemplate` (what the agent
   does: system prompt, model, tools, skills) and an `Agent` (the template bound
   to a harness: `harnessRef: kagent-default`). Rename both to `<name>`.
2. Add the file to `resources:` in
   [`agents/kustomization.yaml`](../agents/kustomization.yaml). For a company
   agent, put the file in `agents/company/` and add it to that folder's
   `kustomization.yaml` instead.
3. For an engineering agent, also add `'<name>:agenttemplate'` and
   `'<name>:agent'` to the `objects` list of the `agents` resource in the
   [`Tiltfile`](../Tiltfile) (company agents are picked up automatically).
4. Give it tools with `spec.tools` (see `k8s-triage` for the bundled tool
   server and [`people-ops`](../agents/company/people-ops.yaml) for the handbook
   MCP server). Mark anything that changes state `requireApproval: true`; see
   [security.md](security.md).
5. Try it: `make invoke AGENT=<name> PROMPT="..."`.
6. Optional: route to it from Slack with an alias in
   [`triggers/slack/deploy/base/slack.yaml`](../triggers/slack/deploy/base/slack.yaml), and
   mention it in the README's agent table.

## Add a skill

1. Create `skills/acme/<skill-name>/SKILL.md`. The folder name, lowercase
   letters, digits and hyphens only, must equal the `name` in the front matter,
   and the `description` must not be empty (`tools/skillpack` checks this).
   See [skills-review.md](skills-review.md) for what a good one looks like.
2. Attach it to an agent: add to the AgentTemplate's `spec.skills` an entry
   shaped like the ones in `agents/company/people-ops.yaml` (`name`,
   `source.oci` with the placeholder digest, `path: <skill-name>`), and make
   sure the template has the label `skills.acme.example/library: acme`. The
   kustomize component replaces the placeholder digest.
3. Run `make skills` and commit the changed
   `agents/skills-library/skills-digest.yaml`. CI fails if you forget.
4. Update the skill list in [`skills/README.md`](../skills/README.md).

## Add a connector

A connector is a hosted MCP server plus the agent that uses it, switched on by a
key in `.env`. [`agents/connectors/README.md`](../agents/connectors/README.md#add-another-connector)
has the longer version. The steps:

1. Copy a folder such as `agents/connectors/linear/`; change the
   `RemoteMCPServer` URL, the Secret name and the agent's instructions. Prefer
   the vendor's read-only endpoint, and `requireApproval` on write tools.
2. Add `(name, ENV_VAR)` to the `CONNECTORS` list in the `Tiltfile`, and the
   key to the Secret loop in `hack/secrets.sh`.
3. Optional: a `concierge.yaml` in the folder lets the concierge route to it.
4. Add the variable to `.env.example` (empty) and document what scopes the key
   needs. Never commit a real key.
5. Check which tools kagent discovered: `kubectl -n kagent get remotemcpserver
   <name> -o yaml` (`.status`). Tool names in the manifests come from vendor
   docs and may need correcting on first run.

## Add a trigger

Triggers are rules in [`triggers/bridge/deploy/rules.yaml`](../triggers/bridge/deploy/rules.yaml),
read by the trigger bridge; [triggers/README.md](../triggers/README.md)
explains the three kinds.

- **Kubernetes Event:** add an entry to `events:` with `agent`, `cooldown`,
  `match` (types, reasons, kinds, namespaces) and a `prompt` template.
- **Webhook:** add an entry to `webhooks:` with `name`, `agent` and a `prompt`
  template (`{{ .Body }}`, `{{ .Raw }}`, `{{ .Query }}`). It is served at
  `POST /webhooks/<name>`. These endpoints have no authentication; read
  [security.md](security.md) first.
- **Timer:** add an entry to `polls:` (see the commented `pr-checks` example).

Tilt rolls the bridge when the file changes. Use a stable `Idempotency-Key` on
webhook callers so retries do not start a second run. A new input type (not
just a new rule) is Go code in `triggers/bridge/internal/`; add tests next to
it and run `make test`.
