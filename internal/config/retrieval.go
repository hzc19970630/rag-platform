package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/configschema"
	"github.com/hzc19970630/rag-platform/internal/retrieval"
	"gopkg.in/yaml.v3"
)

// RetrievalConfig is the global tier of retrieval parameters. The values are
// overridable per knowledge base (database, audited) and per session (request),
// so they are policy rather than constants.
type RetrievalConfig struct {
	TopK             int     `yaml:"top_k"`
	EmbeddingTopK    int     `yaml:"embedding_top_k"`
	KeywordTopK      int     `yaml:"keyword_top_k"`
	VectorThreshold  float64 `yaml:"vector_threshold"`
	KeywordThreshold float64 `yaml:"keyword_threshold"`
	RerankEnabled    bool    `yaml:"rerank_enabled"`
	RerankTopK       int     `yaml:"rerank_top_k"`
	RerankThreshold  float64 `yaml:"rerank_threshold"`
	// VectorEFSearch is the pgvector HNSW candidate-list size. Zero leaves the
	// server default (40 on pgvector 0.8) in place.
	VectorEFSearch int `yaml:"vector_ef_search"`
	// VectorOversample multiplies the SQL LIMIT so a selective tenant filter
	// can still fill embedding_top_k after filtering.
	VectorOversample int `yaml:"vector_oversample"`
	// VectorIterativeScan enables pgvector's relaxed-order iterative scan. It
	// only affects filtered HNSW scans; exact scans ignore it.
	VectorIterativeScan bool `yaml:"vector_iterative_scan"`
	ContextTokenLimit   int  `yaml:"context_token_limit"`
	AdjacentExpansion   int  `yaml:"adjacent_expansion"`
	MaxAdjacentChunks   int  `yaml:"max_adjacent_chunks"`
	// MaxPerDocument caps one document's contribution to the evidence set.
	// Zero disables the quota.
	MaxPerDocument int `yaml:"max_per_document"`
	// RRFK is the reciprocal rank fusion constant. It damps the influence of the
	// top ranks so neither recall channel dominates purely because its score
	// scale differs, which also fixes the band the fused score can land in.
	RRFK int `yaml:"rrf_k"`
	// ExpansionScoreFactor keeps expanded context ranked below the chunk that
	// pulled it in, so a parent paragraph never outranks a precise match.
	ExpansionScoreFactor float64 `yaml:"expansion_score_factor"`
}

type retrievalFile struct {
	Retrieval RetrievalConfig `yaml:"retrieval"`
}

// retrievalFileKeys records the keys the YAML file actually states. It is
// decoded separately because the typed struct cannot distinguish an omitted key
// from one explicitly set to the default.
type retrievalFileKeys struct {
	Retrieval map[string]any `yaml:"retrieval"`
}

// Params converts the typed YAML configuration into the retrieval domain's
// canonical parameter struct without duplicating field-by-field mappings.
func (r RetrievalConfig) Params() retrieval.Params {
	return retrieval.Params(r)
}

// Validate enforces the documented ranges. Every tier goes through this check,
// so a session override cannot escape the same bounds as a knowledge-base one.
func (r RetrievalConfig) Validate() error {
	return configschema.ValidateNative(configschema.DomainRetrieval, RetrievalValues(r))
}

// defaultRetrievalConfig mirrors config/config.yaml. The file is the operator
// facing tier; these values are only the fallback used when the file is absent
// so a development stack still starts. The values delegate to
// retrieval.DefaultParams() (backed by configschema) so the safe defaults have
// one declaration.
func defaultRetrievalConfig() RetrievalConfig {
	return RetrievalConfig(retrieval.DefaultParams())
}

// applyRetrievalDefaults reads the global retrieval parameter file. When
// RETRIEVAL_CONFIG_FILE is unset, a missing default file keeps the code
// defaults; an explicitly configured file that does not exist fails closed,
// and a malformed file is always reported rather than silently ignored.
func applyRetrievalDefaults(cfg *Config) error {
	path := strings.TrimSpace(cfg.RetrievalConfigFile)
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) && !cfg.retrievalConfigFileExplicit {
			return nil
		}
		return fmt.Errorf("read retrieval config %s: %w", path, err)
	}
	sum := sha256.Sum256(raw)
	cfg.RetrievalFileHash = hex.EncodeToString(sum[:])
	var parsed retrievalFile
	// Seed with the code defaults so a partial file only overrides the keys it
	// actually states, instead of zeroing the rest.
	parsed.Retrieval = defaultRetrievalConfig()
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		return fmt.Errorf("parse retrieval config %s: %w", path, err)
	}
	var stated retrievalFileKeys
	if err := yaml.Unmarshal(raw, &stated); err != nil {
		return fmt.Errorf("parse retrieval config %s: %w", path, err)
	}
	if stated.Retrieval != nil {
		if err := configschema.ValidateNative(configschema.DomainRetrieval, stated.Retrieval); err != nil {
			return fmt.Errorf("validate retrieval config %s: %w", path, err)
		}
		cfg.RetrievalFileKeys = map[string]bool{}
		for key := range stated.Retrieval {
			cfg.RetrievalFileKeys[key] = true
		}
	}
	cfg.Retrieval = parsed.Retrieval
	return cfg.Retrieval.Validate()
}
