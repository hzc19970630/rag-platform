package config

import (
	"strings"

	"github.com/hzc19970630/rag-platform/internal/configschema"
)

// RetrievalValues exposes the deployment retrieval tier as schema-keyed values.
// It delegates to configschema.RetrievalParams.ToValues() so the 17-key mapping
// has a single declaration.
func RetrievalValues(cfg RetrievalConfig) map[string]any {
	return configschema.RetrievalParams(cfg).ToValues()
}

// ChunkingValues exposes the deployment chunking tier as schema-keyed values.
func ChunkingValues(cfg ChunkConfig) map[string]any {
	strategy := strings.TrimSpace(cfg.Strategy)
	if strategy == "" {
		strategy = configschema.StringDefault("strategy")
	}
	return map[string]any{
		"strategy":      strategy,
		"size":          cfg.Size,
		"overlap":       cfg.Overlap,
		"min_size":      cfg.MinSize,
		"split_markers": cfg.Markers,
	}
}

// RetrievalTier is the deployment layer of the retrieval override chain.
func (c Config) RetrievalTier() configschema.Tier {
	explicit := c.RetrievalFileKeys
	if explicit == nil {
		explicit = map[string]bool{}
	}
	return configschema.NewTier(RetrievalValues(c.Retrieval), explicit)
}

// ChunkingTier is the deployment layer of the chunking override chain.
func (c Config) ChunkingTier() configschema.Tier {
	explicit := c.ChunkEnvKeys
	if explicit == nil {
		explicit = map[string]bool{}
	}
	return configschema.NewTier(ChunkingValues(c.Chunk), explicit)
}
