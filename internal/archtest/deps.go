// Package archtest validates the allowed package dependency edges. It is used
// by cmd/checkdeps in CI and by unit tests that prove an illegal edge fails.
package archtest

import "strings"

// Package is the subset of `go list -json` this check needs.
type Package struct {
	ImportPath string
	Imports    []string
}

// Violation is one illegal dependency edge.
type Violation struct {
	Package string
	Import  string
	Rule    string
}

const (
	RuleDomainConfig       = "domain must not import internal/config"
	RuleDomainComposition  = "domain must not import composition or transport"
	RuleDomainAdapter      = "domain must not import a provider adapter"
	RuleTransportApp       = "transport must not import internal/app"
	RuleTransportModels    = "transport must not import persistence models"
	RuleAdapterComposition = "platform adapters must not import composition or transport"
	RuleAdapterDomain      = "platform adapters may only import port-owner domains"
	RuleContractIsolation  = "contracts must not import internal packages"
	RuleContractsNoDomain  = "internal/contracts must not import domain business packages, composition, transport, or platform adapters"
	RuleConfigNoDomain     = "internal/config must not import domain business packages"
)

// LegacyDependencyEntry is one pre-existing dependency-direction exception
// frozen under the architecture ratchet. No new entries may be added without
// explicit review in deps_test.go, and entries must be deleted as soon as the
// edge is removed.
type LegacyDependencyEntry struct {
	Package string
	Import  string
	Rule    string
	Reason  string
}

// LegacyDependencyAllowlist records the finite set of legacy dependency edges
// uncovered when closing archtest blind spots. Locked by deps_test.go.
var LegacyDependencyAllowlist = []LegacyDependencyEntry{
	{
		Package: "contracts/tasks",
		Import:  "internal/contracts/evidence",
		Rule:    RuleContractIsolation,
		Reason:  "legacy Envelope embedding in contracts/tasks; scheduled for decoupling in Stage A",
	},
	{
		Package: "internal/transport/views",
		Import:  "internal/platform/persistence/models",
		Rule:    RuleTransportModels,
		Reason:  "legacy view mappers reading ORM structs directly (capped at 8 files by ratchet)",
	},
	{
		Package: "internal/retrieval",
		Import:  "internal/platform/search",
		Rule:    RuleDomainAdapter,
		Reason:  "legacy FolderSQLFilter re-export in internal/retrieval/ports.go; scheduled for move to contracts",
	},
	{
		Package: "internal/knowledgeprojection",
		Import:  "internal/platform/search",
		Rule:    RuleDomainAdapter,
		Reason:  "frozen projection package reads search helpers directly; scheduled for Stage A isolation",
	},
	{
		Package: "internal/knowledgebase",
		Import:  "internal/config",
		Rule:    RuleDomainConfig,
		Reason:  "legacy default config dependency; scheduled for parameter injection cleanup",
	},
	{
		Package: "internal/config",
		Import:  "internal/retrieval",
		Rule:    RuleConfigNoDomain,
		Reason:  "legacy retrieval defaults loader in internal/config/retrieval.go; scheduled for decoupling",
	},
}

// providerAdapters are integration packages that own a provider SDK, search
// engine, index backend, or wire protocol. Domains reach them through ports,
// never by direct import.
var providerAdapters = []string{
	"internal/platform/llm",
	"internal/platform/vector",
	"internal/platform/docreader",
	"internal/platform/storage",
	"internal/platform/queue",
	"internal/platform/search",
	"internal/platform/rerank",
	"internal/platform/evidenceindex",
	"internal/platform/tablehouse",
	"internal/platform/relationstore",
	"internal/platform/projectioncache",
}

// portPackages are the only port-definition packages platform adapters may
// import. contracts/ports owns the shared ingestion/retrieval port types
// directly (domain packages alias inward from contracts/ports); relationstore
// is itself the port definition. Subpackages are not allowed, so an adapter
// cannot reach into an implementation file.
var portPackages = []string{
	"internal/contracts/ports",
	"internal/relationstore",
}

// Check returns every illegal edge in the graph that is not frozen in
// LegacyDependencyAllowlist. The module argument is the Go module path so the
// rules are independent of the checkout location.
func Check(module string, packages []Package) []Violation {
	return checkWithOptions(module, packages, true)
}

// CheckStrict returns every illegal edge in the graph, ignoring
// LegacyDependencyAllowlist.
func CheckStrict(module string, packages []Package) []Violation {
	return checkWithOptions(module, packages, false)
}

// FindStaleLegacyDependencies returns LegacyDependencyAllowlist entries whose
// strict violation no longer exists in packages, so the allowlist shrinks
// monotonically as legacy edges are cleaned up.
func FindStaleLegacyDependencies(module string, packages []Package) []LegacyDependencyEntry {
	root := strings.TrimSuffix(module, "/") + "/"
	strict := CheckStrict(module, packages)
	present := map[string]bool{}
	for _, v := range strict {
		pkg := strings.TrimPrefix(v.Package, root)
		dep := strings.TrimPrefix(v.Import, root)
		present[pkg+"|"+dep+"|"+v.Rule] = true
	}
	var stale []LegacyDependencyEntry
	for _, entry := range LegacyDependencyAllowlist {
		if !present[entry.Package+"|"+entry.Import+"|"+entry.Rule] {
			stale = append(stale, entry)
		}
	}
	return stale
}

func checkWithOptions(module string, packages []Package, allowLegacy bool) []Violation {
	root := strings.TrimSuffix(module, "/")
	var violations []Violation
	for _, pkg := range packages {
		rel, ok := trimPrefix(pkg.ImportPath, root+"/")
		if !ok {
			continue
		}
		for _, imported := range pkg.Imports {
			dep, ok := trimPrefix(imported, root+"/")
			if !ok {
				continue
			}
			if rule := classify(rel, dep); rule != "" {
				if allowLegacy && isLegacyAllowed(rel, dep, rule) {
					continue
				}
				violations = append(violations, Violation{Package: pkg.ImportPath, Import: imported, Rule: rule})
			}
		}
	}
	return violations
}

func isLegacyAllowed(pkg, dep, rule string) bool {
	for _, entry := range LegacyDependencyAllowlist {
		if entry.Package == pkg && entry.Import == dep && entry.Rule == rule {
			return true
		}
	}
	return false
}

func classify(pkg, dep string) string {
	switch {
	case hasPrefix(pkg, "contracts"):
		if hasPrefix(dep, "internal") {
			return RuleContractIsolation
		}
	case hasPrefix(pkg, "internal/contracts"):
		if hasPrefix(dep, "internal/config") || isComposition(dep) || hasPrefix(dep, "internal/platform") {
			return RuleContractsNoDomain
		}
		if isDomain(dep) {
			return RuleContractsNoDomain
		}
	case hasPrefix(pkg, "internal/config"):
		if isDomain(dep) {
			return RuleConfigNoDomain
		}
	case isDomain(pkg):
		if hasPrefix(dep, "internal/config") {
			return RuleDomainConfig
		}
		if isComposition(dep) {
			return RuleDomainComposition
		}
		if isProviderAdapter(dep) {
			return RuleDomainAdapter
		}
	case hasPrefix(pkg, "internal/httpapi") || hasPrefix(pkg, "internal/transport"):
		if hasPrefix(dep, "internal/app") {
			return RuleTransportApp
		}
		if hasPrefix(dep, "internal/platform/persistence/models") {
			return RuleTransportModels
		}
	case hasPrefix(pkg, "internal/platform"):
		if isComposition(dep) {
			return RuleAdapterComposition
		}
		if isDomain(dep) && !isPortOwner(dep) {
			return RuleAdapterDomain
		}
	}
	return ""
}

// isDomain treats every top-level internal package except the composition root,
// transport, shared contracts, config metadata, and error/status packages as a
// domain package.
func isDomain(pkg string) bool {
	rest, ok := trimPrefix(pkg, "internal/")
	if !ok {
		return false
	}
	top := rest
	if index := strings.IndexByte(rest, '/'); index >= 0 {
		top = rest[:index]
	}
	switch top {
	case "app", "httpapi", "transport", "platform", "contracts", "config", "configschema", "status", "apperror":
		return false
	}
	return true
}

func isComposition(dep string) bool {
	return hasPrefix(dep, "internal/app") ||
		hasPrefix(dep, "internal/httpapi") ||
		hasPrefix(dep, "internal/transport") ||
		hasPrefix(dep, "cmd")
}

func isProviderAdapter(dep string) bool {
	for _, adapter := range providerAdapters {
		if hasPrefix(dep, adapter) {
			return true
		}
	}
	return false
}

func isPortOwner(dep string) bool {
	for _, pkg := range portPackages {
		if dep == pkg {
			return true
		}
	}
	return false
}

func hasPrefix(value, prefix string) bool {
	return value == prefix || strings.HasPrefix(value, prefix+"/")
}

func trimPrefix(value, prefix string) (string, bool) {
	if !strings.HasPrefix(value, prefix) {
		return "", false
	}
	return strings.TrimPrefix(value, prefix), true
}
