// Package contract embeds the public MCP tool descriptions and input schemas.
package contract

import _ "embed"

//go:embed tool-schemas.snapshot.json
var ToolSchemas []byte
