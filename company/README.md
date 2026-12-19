# Acme Co., a fictional company to run agents for

The company agents need something company-shaped to work on. This folder is
that something: a small handbook and an MCP server that serves it.

- [`handbook/`](handbook): ten Markdown pages (PTO, parental leave, benefits,
  expenses, travel, IT help, security, brand guidelines, product overview,
  onboarding). All of it is made up; replace it with your own pages to try the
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

This is the pattern for any internal system: a small MCP server in the
cluster in front of the wiki, the HR system or the ticket queue, and a
`RemoteMCPServer` that lets chosen agents use it. The server here is stateless
and read-only on purpose; a write tool would get `requireApproval: true` in
the agents that bind it.
