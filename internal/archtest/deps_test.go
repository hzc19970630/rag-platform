package archtest

import "testing"

const module = "example.com/mod"

func TestCheckRejectsIllegalEdges(t *testing.T) {
	cases := []struct {
		name    string
		pkg     string
		imports []string
		rule    string
	}{
		{
			name:    "domain imports global config",
			pkg:     module + "/internal/conversation",
			imports: []string{module + "/internal/config"},
			rule:    RuleDomainConfig,
		},
		{
			name:    "domain imports composition root",
			pkg:     module + "/internal/retrieval",
			imports: []string{module + "/internal/app"},
			rule:    RuleDomainComposition,
		},
		{
			name:    "domain imports provider adapter",
			pkg:     module + "/internal/ingestion",
			imports: []string{module + "/internal/platform/queue"},
			rule:    RuleDomainAdapter,
		},
		{
			name:    "domain imports transport views",
			pkg:     module + "/internal/knowledgebase",
			imports: []string{module + "/internal/transport/views"},
			rule:    RuleDomainComposition,
		},
		{
			name:    "transport imports application",
			pkg:     module + "/internal/httpapi",
			imports: []string{module + "/internal/app"},
			rule:    RuleTransportApp,
		},
		{
			name:    "transport imports persistence models",
			pkg:     module + "/internal/httpapi",
			imports: []string{module + "/internal/platform/persistence/models"},
			rule:    RuleTransportModels,
		},
		{
			name:    "contract imports internal package",
			pkg:     module + "/contracts/httpapi",
			imports: []string{module + "/internal/status"},
			rule:    RuleContractIsolation,
		},
		{
			name:    "platform adapter imports transport",
			pkg:     module + "/internal/platform/search",
			imports: []string{module + "/internal/httpapi"},
			rule:    RuleAdapterComposition,
		},
		{
			name:    "platform adapter imports domain implementation",
			pkg:     module + "/internal/platform/storage",
			imports: []string{module + "/internal/knowledgeprojection"},
			rule:    RuleAdapterDomain,
		},
		{
			name:    "platform adapter imports model registry",
			pkg:     module + "/internal/platform/queue",
			imports: []string{module + "/internal/modelregistry"},
			rule:    RuleAdapterDomain,
		},
		{
			name:    "vector adapter imports retrieval implementation",
			pkg:     module + "/internal/platform/vector",
			imports: []string{module + "/internal/retrieval"},
			rule:    RuleAdapterDomain,
		},
		{
			name:    "search adapter imports retrieval implementation",
			pkg:     module + "/internal/platform/search",
			imports: []string{module + "/internal/retrieval"},
			rule:    RuleAdapterDomain,
		},
		{
			name:    "rerank adapter imports retrieval implementation",
			pkg:     module + "/internal/platform/rerank",
			imports: []string{module + "/internal/retrieval"},
			rule:    RuleAdapterDomain,
		},
		{
			name:    "docreader adapter imports ingestion implementation",
			pkg:     module + "/internal/platform/docreader",
			imports: []string{module + "/internal/ingestion"},
			rule:    RuleAdapterDomain,
		},
		{
			name:    "evidence index adapter imports ingestion implementation",
			pkg:     module + "/internal/platform/evidenceindex",
			imports: []string{module + "/internal/ingestion"},
			rule:    RuleAdapterDomain,
		},
		{
			name:    "contracts/ports imports ingestion domain",
			pkg:     module + "/internal/contracts/ports",
			imports: []string{module + "/internal/ingestion"},
			rule:    RuleContractsNoDomain,
		},
		{
			name:    "contracts/ports imports retrieval domain",
			pkg:     module + "/internal/contracts/ports",
			imports: []string{module + "/internal/retrieval"},
			rule:    RuleContractsNoDomain,
		},
		{
			name:    "contracts/ports imports platform adapter",
			pkg:     module + "/internal/contracts/ports",
			imports: []string{module + "/internal/platform/vector"},
			rule:    RuleContractsNoDomain,
		},
		{
			name:    "contracts/ports imports composition root",
			pkg:     module + "/internal/contracts/ports",
			imports: []string{module + "/internal/app"},
			rule:    RuleContractsNoDomain,
		},
		{
			name:    "contracts/ports imports authz domain",
			pkg:     module + "/internal/contracts/ports",
			imports: []string{module + "/internal/authz"},
			rule:    RuleContractsNoDomain,
		},
		{
			name:    "contracts/mcptools imports authz domain",
			pkg:     module + "/internal/contracts/mcptools",
			imports: []string{module + "/internal/authz"},
			rule:    RuleContractsNoDomain,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			violations := Check(module, []Package{{ImportPath: testCase.pkg, Imports: testCase.imports}})
			if len(violations) != 1 {
				t.Fatalf("expected one violation, got %#v", violations)
			}
			if violations[0].Rule != testCase.rule {
				t.Fatalf("rule = %q, want %q", violations[0].Rule, testCase.rule)
			}
		})
	}
}

func TestCheckAllowsPortAndSharedEdges(t *testing.T) {
	packages := []Package{
		{ImportPath: module + "/internal/knowledgebase", Imports: []string{module + "/internal/config"}},
		{ImportPath: module + "/internal/retrieval", Imports: []string{module + "/internal/contracts/metrics", module + "/internal/platform/persistence/models"}},
		{ImportPath: module + "/internal/platform/llm", Imports: []string{module + "/internal/contracts/model"}},
		{ImportPath: module + "/internal/platform/evidenceindex", Imports: []string{module + "/internal/contracts/ports"}},
		{ImportPath: module + "/internal/platform/rerank", Imports: []string{module + "/internal/contracts/ports"}},
		{ImportPath: module + "/internal/platform/vector", Imports: []string{module + "/internal/contracts/ports"}},
		{ImportPath: module + "/internal/platform/search", Imports: []string{module + "/internal/contracts/ports"}},
		{ImportPath: module + "/internal/platform/docreader", Imports: []string{module + "/internal/contracts/ports"}},
		{ImportPath: module + "/internal/contracts/ports", Imports: []string{
			module + "/internal/contracts/authzscope",
			module + "/internal/contracts/evidence",
			module + "/internal/status",
		}},
		{ImportPath: module + "/internal/contracts/projectioncache", Imports: []string{module + "/internal/contracts/evidence"}},
		{ImportPath: module + "/internal/platform/relationstore", Imports: []string{module + "/internal/relationstore"}},
		{ImportPath: module + "/internal/platform/evidencestore", Imports: []string{module + "/internal/status", module + "/internal/apperror", module + "/internal/contracts/evidence"}},
		{ImportPath: module + "/contracts/httpapi", Imports: []string{"time", "encoding/json"}},
		{ImportPath: module + "/internal/httpapi", Imports: []string{
			module + "/contracts/httpapi",
			module + "/internal/transport/views",
			module + "/internal/knowledgebase",
		}},
		{ImportPath: module + "/internal/transport/views", Imports: []string{
			module + "/contracts/httpapi",
			module + "/internal/knowledgebase",
			module + "/internal/platform/persistence/models",
		}},
		{ImportPath: module + "/cmd/api", Imports: []string{
			module + "/internal/app",
			module + "/internal/httpapi",
			module + "/internal/platform/persistence/models",
		}},
	}
	if violations := Check(module, packages); len(violations) != 0 {
		t.Fatalf("unexpected violations: %#v", violations)
	}
}
