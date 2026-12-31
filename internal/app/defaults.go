package app

import (
	"github.com/hzc19970630/rag-platform/internal/config"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
)

// retrievalDefaults converts the YAML tier into the retrieval domain's own
// parameter type at the composition boundary.
func retrievalDefaults(cfg config.RetrievalConfig) retrieval.Params {
	return retrieval.Params(cfg)
}
