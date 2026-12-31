package archtest

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"reflect"
	"testing"
)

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
			name:    "domain imports config subpackage",
			pkg:     module + "/internal/conversation",
			imports: []string{module + "/internal/config/sub"},
			rule:    RuleDomainConfig,
		},
		{
			name:    "domain imports composition root",
			pkg:     module + "/internal/retrieval",
			imports: []string{module + "/internal/app"},
			rule:    RuleDomainComposition,
		},
		{
			name:    "domain imports cmd package",
			pkg:     module + "/internal/retrieval",
			imports: []string{module + "/cmd/api"},
			rule:    RuleDomainComposition,
		},
		{
			name:    "domain imports provider adapter",
			pkg:     module + "/internal/ingestion",
			imports: []string{module + "/internal/platform/queue"},
			rule:    RuleDomainAdapter,
		},
		{
			name:    "domain imports provider adapter subpackage",
			pkg:     module + "/internal/conversation",
			imports: []string{module + "/internal/platform/search/es"},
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
			name:    "platform adapter imports cmd package",
			pkg:     module + "/internal/platform/search",
			imports: []string{module + "/cmd/worker"},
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
		{
			name:    "new contracts subpackage imports internal package",
			pkg:     module + "/contracts/events",
			imports: []string{module + "/internal/status"},
			rule:    RuleContractIsolation,
		},
		{
			name:    "transport mcpserver imports persistence models",
			pkg:     module + "/internal/transport/mcpserver",
			imports: []string{module + "/internal/platform/persistence/models"},
			rule:    RuleTransportModels,
		},
		{
			name:    "transport mcpserver imports internal/app",
			pkg:     module + "/internal/transport/mcpserver",
			imports: []string{module + "/internal/app"},
			rule:    RuleTransportApp,
		},
		{
			name:    "domain imports search adapter",
			pkg:     module + "/internal/conversation",
			imports: []string{module + "/internal/platform/search"},
			rule:    RuleDomainAdapter,
		},
		{
			name:    "domain imports rerank adapter",
			pkg:     module + "/internal/conversation",
			imports: []string{module + "/internal/platform/rerank"},
			rule:    RuleDomainAdapter,
		},
		{
			name:    "domain imports tablehouse adapter",
			pkg:     module + "/internal/tableqa",
			imports: []string{module + "/internal/platform/tablehouse"},
			rule:    RuleDomainAdapter,
		},
		{
			name:    "config imports domain package",
			pkg:     module + "/internal/config",
			imports: []string{module + "/internal/ingestion"},
			rule:    RuleConfigNoDomain,
		},
		{
			name:    "removed legacy edge contracts/tasks imports internal/contracts/evidence",
			pkg:     module + "/contracts/tasks",
			imports: []string{module + "/internal/contracts/evidence"},
			rule:    RuleContractIsolation,
		},
		{
			name:    "removed legacy edge retrieval imports search adapter",
			pkg:     module + "/internal/retrieval",
			imports: []string{module + "/internal/platform/search"},
			rule:    RuleDomainAdapter,
		},
		{
			name:    "removed legacy edge knowledgebase imports global config",
			pkg:     module + "/internal/knowledgebase",
			imports: []string{module + "/internal/config"},
			rule:    RuleDomainConfig,
		},
		{
			name:    "removed legacy edge config imports retrieval domain",
			pkg:     module + "/internal/config",
			imports: []string{module + "/internal/retrieval"},
			rule:    RuleConfigNoDomain,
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

func TestLegacyDependencyAllowlistLocked(t *testing.T) {
	want := []struct {
		pkg  string
		imp  string
		rule string
	}{
		{"internal/transport/views", "internal/platform/persistence/models", RuleTransportModels},
		{"internal/knowledgeprojection", "internal/platform/search", RuleDomainAdapter},
	}
	got := make([]struct {
		pkg  string
		imp  string
		rule string
	}, 0, len(LegacyDependencyAllowlist))
	for _, entry := range LegacyDependencyAllowlist {
		got = append(got, struct {
			pkg  string
			imp  string
			rule string
		}{entry.Package, entry.Import, entry.Rule})
		violations := CheckStrict(module, []Package{{
			ImportPath: module + "/" + entry.Package,
			Imports:    []string{module + "/" + entry.Import},
		}})
		if len(violations) != 1 || violations[0].Rule != entry.Rule {
			t.Fatalf("legacy allowlist entry %+v does not match strict rule: got %#v", entry, violations)
		}
		if len(Check(module, []Package{{
			ImportPath: module + "/" + entry.Package,
			Imports:    []string{module + "/" + entry.Import},
		}})) != 0 {
			t.Fatalf("Check must allow frozen legacy entry %+v", entry)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("LegacyDependencyAllowlist drifted:\ngot:  %#v\nwant: %#v", got, want)
	}
}

func TestFindStaleLegacyDependencies(t *testing.T) {
	var allPresent []Package
	for _, entry := range LegacyDependencyAllowlist {
		allPresent = append(allPresent, Package{
			ImportPath: module + "/" + entry.Package,
			Imports:    []string{module + "/" + entry.Import},
		})
	}
	if stale := FindStaleLegacyDependencies(module, allPresent); len(stale) != 0 {
		t.Fatalf("expected 0 stale entries when all present, got %#v", stale)
	}
	partial := allPresent[1:]
	stale := FindStaleLegacyDependencies(module, partial)
	if len(stale) != 1 || stale[0].Package != LegacyDependencyAllowlist[0].Package {
		t.Fatalf("expected first legacy entry to be stale, got %#v", stale)
	}
}

func TestCheckAllowsPortAndSharedEdges(t *testing.T) {
	packages := []Package{
		{ImportPath: module + "/internal/config", Imports: []string{module + "/internal/configschema"}},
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
		{ImportPath: module + "/internal/dlp", Imports: []string{module + "/internal/platform/redispubsub"}},
		{ImportPath: module + "/internal/compliance", Imports: []string{module + "/internal/platform/redispubsub"}},
		{ImportPath: module + "/internal/authz", Imports: []string{module + "/internal/platform/redispubsub"}},
		{ImportPath: module + "/internal/conversation", Imports: []string{module + "/internal/platform/redispubsub"}},
		{ImportPath: module + "/internal/platform/ratelimit", Imports: []string{module + "/internal/platform/redispubsub"}},
		{ImportPath: module + "/internal/platform/queue", Imports: []string{module + "/internal/platform/redispubsub"}},
		{ImportPath: module + "/contracts/httpapi", Imports: []string{"time", "encoding/json"}},
		{ImportPath: module + "/internal/httpapi", Imports: []string{
			module + "/contracts/httpapi",
			module + "/internal/transport/views",
			module + "/internal/knowledgebase",
		}},
		{ImportPath: module + "/cmd/api", Imports: []string{
			module + "/internal/app",
			module + "/internal/httpapi",
			module + "/internal/platform/persistence/models",
		}},
	}
	if violations := CheckStrict(module, packages); len(violations) != 0 {
		t.Fatalf("unexpected strict violations: %#v", violations)
	}
}

func TestRepositoryDependencies(t *testing.T) {
	modCmd := exec.Command("go", "list", "-m", "-json")
	modCmd.Dir = "../.."
	modOut, err := modCmd.Output()
	if err != nil {
		t.Fatalf("go list -m -json: %v", err)
	}
	var mod struct {
		Path string `json:"Path"`
		Dir  string `json:"Dir"`
	}
	if err := json.Unmarshal(modOut, &mod); err != nil {
		t.Fatalf("decode module json: %v", err)
	}
	listCmd := exec.Command("go", "list", "-json", "./...")
	listCmd.Dir = mod.Dir
	listOut, err := listCmd.Output()
	if err != nil {
		t.Fatalf("go list ./...: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(listOut))
	var packages []Package
	for dec.More() {
		var pkg Package
		if err := dec.Decode(&pkg); err != nil {
			t.Fatalf("decode package: %v", err)
		}
		packages = append(packages, pkg)
	}
	for _, v := range Check(mod.Path, packages) {
		t.Errorf("%s imports %s: %s", v.Package, v.Import, v.Rule)
	}
	for _, stale := range FindStaleLegacyDependencies(mod.Path, packages) {
		t.Errorf("stale legacy dependency allowlist entry %s -> %s (%s): remove it and tighten TestLegacyDependencyAllowlistLocked",
			stale.Package, stale.Import, stale.Rule)
	}
}
