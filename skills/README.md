# Skills libraries

A skill is a folder with a `SKILL.md`: front matter with a `name` and a
`description`, then instructions the agent follows when the description
matches the task. kagent loads skills into an agent's sandbox and lets the
model pick them up by their description, so one library can teach many agents
how your company does things: how to answer a policy question, how to write in
the brand voice, how to review an expense.

```
skills/acme/
  policy-answer/SKILL.md     answer from the handbook, with a citation
  expense-review/SKILL.md    check an expense against the policy
  brand-voice/SKILL.md       write in Acme's voice
  brand-visuals/SKILL.md     make images in Acme's visual identity
  customer-email/SKILL.md    customer emails: short, specific, one ask
  meeting-notes/SKILL.md     decisions, owners, dates
  weekly-update/SKILL.md     a status update people outside the team can read
```

Which agent uses which skill is in each AgentTemplate's `spec.skills`
([`agents/company/`](../agents/company), [`agents/connectors/`](../agents/connectors)).
The same `policy-answer` skill serves People Ops, Finance and IT.

## How a library reaches an agent

kagent 1.0 reads skills from OCI images, git or object storage; this repo uses
OCI because kagent's docs note that git and bucket sources still fail at
runtime in 1.0.

1. [`tools/skillpack`](../tools/skillpack) checks every skill (the folder name
   matches `name`, the description is not empty) and packs the library into
   one OCI image. The build is reproducible: same files, same digest.
2. The `skills` resource in Tilt (`hack/skills-publish.sh`) pushes it to the
   minikube registry addon as `localhost:5000/skills/acme` and writes the
   digest to [`agents/skills-library/skills-digest.yaml`](../agents/skills-library/skills-digest.yaml).
3. The kustomize component in [`agents/skills-library/`](../agents/skills-library)
   swaps that digest into every AgentTemplate labelled
   `skills.acme.example/library: acme`.
4. Agent Substrate's node agent (atelet) pulls the image by digest. It rewrites
   `localhost:5000` to the in-cluster registry
   ([`platform/kagent/atelet-values.yaml`](../platform/kagent/atelet-values.yaml)).

So editing a `SKILL.md` and saving is the whole loop: a new digest, new agent
revisions, and the next Session uses the new instructions. Run `make skills`
before you commit so the committed digest matches the files; `make test`
fails when it doesn't.

Pinning by digest matters: an agent revision always points at exactly the
skills it was compiled with, and a changed skill is a visible change to the
AgentTemplate, not a silent one under a moving tag.

## Add a skill

```bash
mkdir skills/acme/vendor-onboarding
$EDITOR skills/acme/vendor-onboarding/SKILL.md   # name: vendor-onboarding
```

Then add `{name: vendor-onboarding, source: {oci: <anything>, path: vendor-onboarding}}`
to an AgentTemplate's `skills` (the component fills in the reference).

## Use a public skills library

Skills follow the open `SKILL.md` format, so published collections such as
[anthropics/skills](https://github.com/anthropics/skills) work the same way.
Copy the skill folders you want into `skills/acme/` (or a library of their
own), check each one's license, and read the instructions before an agent
does: a skill is a prompt, and a script it ships runs in the sandbox.

For a second library, add a line to `hack/skills-publish.sh` with its own
`--ref` and `--write` file, and a component like `agents/skills-library/` with
its own label.

## What a skill can't do here

Skills add instructions (and files) to the sandbox. They don't add network
access or tools: a skill that calls an API needs the agent to have that MCP
server, and a script that downloads something needs an `EgressPolicy`.
