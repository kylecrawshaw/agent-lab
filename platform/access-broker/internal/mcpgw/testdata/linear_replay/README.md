# Linear replay bodies

JSON-RPC `result` objects that `replay_test.go` serves from a fake Linear MCP
endpoint, to check that the gateway passes Linear's result shapes through
unchanged.

These files are **shaped by hand** after Linear's published MCP server
(text content holding JSON, `isError` results for unknown entities, a
stateful session with `Mcp-Session-Id`). Spike S6 is meant to replace them
with bodies recorded once from `https://mcp.linear.app/mcp/readonly`, with
every token removed. Keep the file names: `initialize.json`,
`tools_list.json`, `tools_call_<tool>.json`.
