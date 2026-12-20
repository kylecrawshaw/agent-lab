# Reviewing a skill

A skill is a folder with a `SKILL.md`; the model picks it up by its
description. Reviewers check the points below. The first group is enforced by
`tools/skillpack` and CI; the rest is judgement.

## Enforced

- The folder name is lowercase letters, digits and hyphens.
- `SKILL.md` starts with `---` front matter, its `name` equals the folder name,
  and `description` is not empty.
- `make skills` was run and `agents/skills-library/skills-digest.yaml` is
  committed (CI runs `make skills-check`).

## Judgement

1. **The description says when to use it.** It names the tasks and the words
   people use ("PTO", "vacation"), as in
   [`policy-answer`](../skills/acme/policy-answer/SKILL.md). A vague description
   means the skill is never chosen, or chosen for the wrong task.
2. **One job.** If it covers two unrelated tasks, split it.
3. **Steps an agent can follow**, in order, using tools the agents that get the
   skill actually have. Check the tool names against the agents' `tools`.
4. **Grounded.** Policy and facts come from the handbook or a tool, with a
   citation, not from the model's general knowledge.
5. **Output shape is specified** where readers depend on it.
6. **Short.** Every line is read on every use; cut what the model does anyway.
7. **Safe.** No real company data, customer names, keys or personal
   information. The Acme material is fictional; keep it that way. A skill must
   not tell an agent to skip an approval or to ignore other instructions.
8. **Tried.** The author says in the pull request what they asked an agent and
   what it did, or that they could not run it.
9. **Listed.** The skill appears in `skills/README.md`, and the agents that use
   it have it in `spec.skills`.
