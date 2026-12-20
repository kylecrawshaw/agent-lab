# Acme Co., a fictional company to run agents for

The company agents need something company-shaped to work on. This folder is
that something: a small handbook and an MCP server that serves it.

- [`handbook/`](handbook): twelve Markdown pages (PTO, parental leave,
  benefits, expenses, travel, IT help, security, brand guidelines, product
  overview, onboarding, and two restricted to a group: compensation bands and
  the FY27 budget). All of it is made up; replace it with your own pages to try the
  agents on real policy text. Tilt turns the folder into a ConfigMap, so saving
  a page rolls the server.
- [`mcp-kb/`](mcp-kb): `company-kb`, a Go MCP server (streamable HTTP,
  [MCP Go SDK](https://github.com/modelcontextprotocol/go-sdk)) with three
  tools: `list_handbook`, `search_handbook` and `read_handbook_page`. Search
  returns the best line with its line number, so agents can cite where a rule
  comes from.

- [`mcp-studio/`](mcp-studio): `design-studio`, a Go MCP server with one
  tool, `generate_image`. It sends the prompt to an OpenRouter image model
  (`--model` in [`deploy/design-studio.yaml`](mcp-studio/deploy/design-studio.yaml)),
  saves the result, and returns a link under <http://localhost:8092/images/>.
  The key comes from `OPENROUTER_API_KEY` in `.env` through the
  `company/design-studio` Secret (`make secrets`); without it the tool says
  how to turn it on. Images live in the pod and go when it restarts.
  The rules for those images are the "Visual identity" section of
  [`handbook/brand-guidelines.md`](handbook/brand-guidelines.md).

Agents reach `company-kb` through the `company-kb` RemoteMCPServer in
[`agents/company/`](../agents/company). To poke at it yourself, Tilt forwards
it to <http://localhost:8091/mcp>, so an MCP client such as the MCP Inspector
can connect:

```bash
npx @modelcontextprotocol/inspector   # then connect to http://localhost:8091/mcp (Streamable HTTP)
```

## Pages for some people only

A handbook page can be restricted to groups with a front matter block at the
very top of the file:

```markdown
---
groups: [people-ops]
---
# Compensation bands
...
```

`groups` takes a list (`[people-ops, finance]`, or one `- name` per line) or
a single name, and a caller needs one of them. The block is removed before the
page is served, so titles, summaries, search lines and line numbers are those
of the page below it. A page without `groups` is open to everyone. A page the
caller may not see is left out of `list_handbook` and `search_handbook`, and
`read_handbook_page` answers it exactly like a page that does not exist.

Who the caller is comes from a bearer token, checked only when `company-kb` is
started with these flags (in the `args` of
[`mcp-kb/deploy/company-kb.yaml`](mcp-kb/deploy/company-kb.yaml), or an overlay
that patches them):

| Flag | Default | Meaning |
|---|---|---|
| `--oidc-issuer` | empty (checks off) | The `iss` a token must carry, e.g. `http://localhost:8094/realms/acme` |
| `--oidc-jwks-url` | empty | Where to fetch the issuer's signing keys, e.g. `http://keycloak.keycloak.svc.cluster.local:8080/realms/acme/protocol/openid-connect/certs`. Required with `--oidc-issuer`; nothing is discovered from the issuer URL, so the two may use different host names |
| `--oidc-audience` | `company-kb` | A value the token's `aud` must contain |

With the flags set, every `/mcp` request needs `Authorization: Bearer <token>`:
an RS256 JWT signed by a key from the JWKS (a new key ID triggers one
re-fetch, at most every 30 seconds), with the right `iss` and `aud` and an
unexpired `exp`. Anything else gets HTTP 401 and never reaches a tool. The
token's `groups` claim decides which pages the caller sees, and each tool call
is logged with the token's `sub` and the tool name, never the token itself.
`/healthz` stays open. kagent sends the token when the `company-kb`
RemoteMCPServer has `tokenPassthrough: true`; see
[`docs/identity.md`](../docs/identity.md) for the lab's identity mode, which
turns all of this on.

Without the flags (the default) the server runs as before, as an anonymous
caller, who sees only the pages without `groups`.

This is the pattern for any internal system: a small MCP server in the
cluster in front of the wiki, the HR system or the ticket queue, and a
`RemoteMCPServer` that lets chosen agents use it. The server here is stateless
and read-only on purpose; a write tool would get `requireApproval: true` in
the agents that bind it.
