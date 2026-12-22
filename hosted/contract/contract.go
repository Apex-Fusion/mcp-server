// Package contract embeds the public MCP tool descriptions and input schemas.
// Edit tool-schemas.snapshot.json by hand. It is their only source.
package contract

import _ "embed"

//go:embed tool-schemas.snapshot.json
var ToolSchemas []byte
