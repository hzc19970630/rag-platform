package archtest

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

//go:embed ratchet_baseline.json
var defaultRatchetBaselineJSON []byte

// RatchetBaseline freezes upper bounds for structural architecture metrics so
// complexity, ORM coupling, HasTable probes, and monolith files can only shrink
// monotonically over time.
type RatchetBaseline struct {
	ProdHasTableCalls         int            `json:"prod_has_table_calls"`
	LongProdFunctionsOver120  int            `json:"long_prod_functions_over_120"`
	GormImportingPackages     int            `json:"gorm_importing_packages"`
	ModelsImportingPackages   int            `json:"models_importing_packages"`
	TransportViewsModelsFiles int            `json:"transport_views_models_files"`
	MaxFileLines              map[string]int `json:"max_file_lines"`
}

// RatchetMetrics holds the live measurements computed from the repository.
type RatchetMetrics struct {
	ProdHasTableCalls         int
	LongProdFunctionsOver120  int
	GormImportingPackages     int
	ModelsImportingPackages   int
	TransportViewsModelsFiles int
	FileLines                 map[string]int
}

// RatchetViolation describes one metric that exceeded its locked baseline.
type RatchetViolation struct {
	Metric  string
	Actual  int
	Ceiling int
	Detail  string
}

func (v RatchetViolation) String() string {
	if v.Detail != "" {
		return fmt.Sprintf("arch ratchet exceeded [%s]: got %d > ceiling %d (%s)", v.Metric, v.Actual, v.Ceiling, v.Detail)
	}
	return fmt.Sprintf("arch ratchet exceeded [%s]: got %d > ceiling %d", v.Metric, v.Actual, v.Ceiling)
}

// DefaultRatchetBaseline decodes the checked-in baseline JSON.
func DefaultRatchetBaseline() (RatchetBaseline, error) {
	var baseline RatchetBaseline
	if err := json.Unmarshal(defaultRatchetBaselineJSON, &baseline); err != nil {
		return RatchetBaseline{}, fmt.Errorf("decode ratchet_baseline.json: %w", err)
	}
	if baseline.MaxFileLines == nil {
		baseline.MaxFileLines = map[string]int{}
	}
	return baseline, nil
}

// CheckRatchet measures the repository at root against DefaultRatchetBaseline.
func CheckRatchet(root string) (RatchetMetrics, []RatchetViolation, error) {
	baseline, err := DefaultRatchetBaseline()
	if err != nil {
		return RatchetMetrics{}, nil, err
	}
	return CheckRatchetAgainst(root, baseline)
}

// CheckRatchetAgainst measures root and reports every metric exceeding baseline.
func CheckRatchetAgainst(root string, baseline RatchetBaseline) (RatchetMetrics, []RatchetViolation, error) {
	metrics, err := MeasureRatchet(root, baseline.MaxFileLines)
	if err != nil {
		return RatchetMetrics{}, nil, err
	}
	var violations []RatchetViolation
	checkMetric := func(name string, actual, ceiling int, detail string) {
		if actual > ceiling {
			violations = append(violations, RatchetViolation{
				Metric:  name,
				Actual:  actual,
				Ceiling: ceiling,
				Detail:  detail,
			})
		}
	}
	checkMetric("prod_has_table_calls", metrics.ProdHasTableCalls, baseline.ProdHasTableCalls,
		"do not add production .HasTable() probes; create tables in test fixtures or migrations")
	checkMetric("long_prod_functions_over_120", metrics.LongProdFunctionsOver120, baseline.LongProdFunctionsOver120,
		"do not add production Go functions over 120 lines; decompose helpers instead")
	checkMetric("gorm_importing_packages", metrics.GormImportingPackages, baseline.GormImportingPackages,
		"do not spread gorm.io/gorm imports to additional packages")
	checkMetric("models_importing_packages", metrics.ModelsImportingPackages, baseline.ModelsImportingPackages,
		"do not spread persistence/models imports to additional packages")
	checkMetric("transport_views_models_files", metrics.TransportViewsModelsFiles, baseline.TransportViewsModelsFiles,
		"do not add persistence/models imports in internal/transport/views")

	tracked := make([]string, 0, len(baseline.MaxFileLines))
	for file := range baseline.MaxFileLines {
		tracked = append(tracked, file)
	}
	sort.Strings(tracked)
	for _, file := range tracked {
		ceiling := baseline.MaxFileLines[file]
		actual := metrics.FileLines[file]
		checkMetric("max_file_lines:"+file, actual, ceiling,
			"monolith file grew past ratchet ceiling; extract cohesive module/helper instead of appending")
	}
	return metrics, violations, nil
}

// MeasureRatchet computes the live architecture metrics for root using Go AST
// parsing for Go metrics and newline counting for tracked monolith files.
// Fails if none of cmd/internal/contracts exist under root or if any tracked
// file in trackedFiles is missing (preventing silent-pass on wrong root or
// stale/renamed paths).
func MeasureRatchet(root string, trackedFiles map[string]int) (RatchetMetrics, error) {
	metrics := RatchetMetrics{
		FileLines: make(map[string]int, len(trackedFiles)),
	}
	gormPkgs := map[string]struct{}{}
	modelsPkgs := map[string]struct{}{}

	foundAnyDir := false
	for _, dir := range []string{"cmd", "internal", "contracts"} {
		base := filepath.Join(root, dir)
		info, err := os.Stat(base)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return RatchetMetrics{}, fmt.Errorf("stat %s: %w", base, err)
		}
		if !info.IsDir() {
			continue
		}
		foundAnyDir = true
		if err := walkRatchetGoDir(root, base, gormPkgs, modelsPkgs, &metrics); err != nil {
			return RatchetMetrics{}, fmt.Errorf("walk %s: %w", dir, err)
		}
	}
	if !foundAnyDir {
		return RatchetMetrics{}, fmt.Errorf("ratchet root %q contains none of cmd/, internal/, contracts/", root)
	}

	metrics.GormImportingPackages = len(gormPkgs)
	metrics.ModelsImportingPackages = len(modelsPkgs)

	tracked := make([]string, 0, len(trackedFiles))
	for file := range trackedFiles {
		tracked = append(tracked, file)
	}
	sort.Strings(tracked)
	for _, file := range tracked {
		full := filepath.Join(root, filepath.FromSlash(file))
		raw, err := os.ReadFile(full)
		if err != nil {
			return RatchetMetrics{}, fmt.Errorf("tracked monolith file %q missing or unreadable (update ratchet_baseline.json if renamed/deleted): %w", file, err)
		}
		metrics.FileLines[file] = countLines(raw)
	}
	return metrics, nil
}

func walkRatchetGoDir(root, base string, gormPkgs, modelsPkgs map[string]struct{}, metrics *RatchetMetrics) error {
	return filepath.WalkDir(base, func(current string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			switch entry.Name() {
			case "vendor", "testdata", "node_modules":
				return filepath.SkipDir
			}
			if current != base && strings.HasPrefix(entry.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, current)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		src, err := os.ReadFile(current)
		if err != nil {
			return err
		}
		return measureRatchetGoFile(relSlash, src, gormPkgs, modelsPkgs, metrics)
	})
}

func measureRatchetGoFile(relSlash string, src []byte, gormPkgs, modelsPkgs map[string]struct{}, metrics *RatchetMetrics) error {
	generated := isGeneratedGoFile(relSlash, src)
	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, relSlash, src, parser.SkipObjectResolution)
	if err != nil {
		return fmt.Errorf("parse %s: %w", relSlash, err)
	}
	pkgDir := path.Dir(relSlash)
	for _, imp := range parsed.Imports {
		impPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		if impPath == "gorm.io/gorm" {
			gormPkgs[pkgDir] = struct{}{}
		}
		if strings.HasSuffix(impPath, "/internal/platform/persistence/models") {
			modelsPkgs[pkgDir] = struct{}{}
			if pkgDir == "internal/transport/views" {
				metrics.TransportViewsModelsFiles++
			}
		}
	}
	if generated {
		return nil
	}
	for _, decl := range parsed.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		if fset.Position(fn.End()).Line-fset.Position(fn.Pos()).Line+1 > 120 {
			metrics.LongProdFunctionsOver120++
		}
	}
	ast.Inspect(parsed, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok || call == nil {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "HasTable" {
			metrics.ProdHasTableCalls++
		}
		return true
	})
	return nil
}

// isGeneratedGoFile follows the Go standard convention (`// Code generated ... DO NOT EDIT.`
// before the package clause) plus protobuf filename suffixes, unaffected by CRLF vs LF.
func isGeneratedGoFile(relPath string, src []byte) bool {
	if strings.HasSuffix(relPath, ".pb.go") || strings.HasSuffix(relPath, "_grpc.pb.go") {
		return true
	}
	for _, rawLine := range bytes.Split(src, []byte("\n")) {
		line := strings.TrimRight(string(rawLine), "\r")
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "package ") {
			return false
		}
		if strings.HasPrefix(line, "// Code generated ") && strings.HasSuffix(line, " DO NOT EDIT.") {
			return true
		}
	}
	return false
}

func countLines(raw []byte) int {
	if len(raw) == 0 {
		return 0
	}
	n := bytes.Count(raw, []byte("\n"))
	if raw[len(raw)-1] != '\n' {
		n++
	}
	return n
}
