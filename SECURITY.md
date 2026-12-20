# Security policy

agent-lab is a **lab**: a local playground for running AI agents on minikube.
It is not production-hardened and has no supported releases. Several parts
are deliberately open for convenience (for example, the trigger bridge's
webhook endpoints have no authentication; see the
[README](README.md#what-does-not-run-on-minikube)). Do not expose it to an
untrusted network or point it at production credentials.

## Reporting a vulnerability

Please report suspected vulnerabilities **privately**, not in a public issue
or pull request.

- Preferred: use GitHub's private vulnerability reporting on this repository
  (**Security** tab → **Report a vulnerability**). This needs the feature to
  be enabled in the repository settings; if you do not see the button, use
  email.
- Otherwise email kyle.crawshaw@gmail.com with a description, the affected
  files or commit, and steps to reproduce.

This is a volunteer-run project: expect an acknowledgement in a few days, not
hours, and no guaranteed fix timeline. Reports are credited unless you ask
otherwise.

## Scope

In scope: code and manifests in this repository (the Go services, scripts,
CI workflows, and Kubernetes manifests), and anything that could leak a
secret from a default setup.

Out of scope: vulnerabilities in kagent, Agent Substrate, minikube, or the
hosted MCP servers (report those upstream), and issues that need an attacker
who already controls your cluster or `.env`.

## If you find a secret

If you see a real token, key or password committed anywhere in this
repository's history, report it privately as above and revoke it with its
issuer first.
