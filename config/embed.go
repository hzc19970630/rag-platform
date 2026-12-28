// Package configassets embeds configuration templates shipped in config/ so
// standalone CLI binaries such as rag-mcp can load prompt templates without an
// external working directory while keeping prompt wording out of Go literals.
package configassets

import "embed"

//go:embed prompt_templates/*.yaml
var PromptTemplates embed.FS
