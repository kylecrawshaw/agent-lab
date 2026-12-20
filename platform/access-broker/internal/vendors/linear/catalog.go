package linear

import _ "embed"

// Catalog is the seed tool list for the MCP gateway: Linear's read-only
// tools with their descriptions and input schemas. The gateway serves it to
// people who have not connected Linear yet, until it has listed Linear's
// tools itself for someone who has (see mcpgw.Catalogs). Regenerate it with
// `access-broker catalog refresh linear --as <subject> --print`.
//
//go:embed catalog.json
var Catalog []byte
