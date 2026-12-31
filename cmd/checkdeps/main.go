// Command checkdeps enforces the package dependency direction and architecture
// ratchet. It fails the build when a domain package imports configuration, the
// composition root or a provider adapter, when transport imports the
// composition root or models, when a platform adapter imports a domain package
// other than the port it implements, or when tracked complexity/coupling
// metrics exceed their locked baseline.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sort"

	"github.com/hzc19970630/rag-platform/internal/archtest"
)

type goModuleInfo struct {
	Path string `json:"Path"`
	Dir  string `json:"Dir"`
}

func main() {
	mod, err := goListModuleInfo()
	if err != nil {
		fmt.Fprintln(os.Stderr, "checkdeps:", err)
		os.Exit(1)
	}
	packages, err := goListPackages(mod.Dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "checkdeps:", err)
		os.Exit(1)
	}
	violations := archtest.Check(mod.Path, packages)
	staleLegacy := archtest.FindStaleLegacyDependencies(mod.Path, packages)
	_, ratchetViolations, err := archtest.CheckRatchet(mod.Dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "checkdeps ratchet:", err)
		os.Exit(1)
	}
	if len(violations) == 0 && len(staleLegacy) == 0 && len(ratchetViolations) == 0 {
		return
	}
	sort.Slice(violations, func(i, j int) bool {
		if violations[i].Package == violations[j].Package {
			return violations[i].Import < violations[j].Import
		}
		return violations[i].Package < violations[j].Package
	})
	for _, violation := range violations {
		fmt.Fprintf(os.Stderr, "%s imports %s: %s\n", violation.Package, violation.Import, violation.Rule)
	}
	for _, stale := range staleLegacy {
		fmt.Fprintf(os.Stderr, "stale legacy dependency allowlist entry %s -> %s (%s): remove it from LegacyDependencyAllowlist\n",
			stale.Package, stale.Import, stale.Rule)
	}
	for _, rv := range ratchetViolations {
		fmt.Fprintln(os.Stderr, rv)
	}
	os.Exit(1)
}

func goListModuleInfo() (goModuleInfo, error) {
	output, err := exec.Command("go", "list", "-m", "-json").Output()
	if err != nil {
		return goModuleInfo{}, fmt.Errorf("go list -m -json: %w", err)
	}
	var mod goModuleInfo
	if err := json.Unmarshal(output, &mod); err != nil {
		return goModuleInfo{}, fmt.Errorf("decode go list -m -json: %w", err)
	}
	if mod.Path == "" || mod.Dir == "" {
		return goModuleInfo{}, fmt.Errorf("go list -m -json returned empty Path/Dir")
	}
	return mod, nil
}

func goListPackages(dir string) ([]archtest.Package, error) {
	cmd := exec.Command("go", "list", "-json", "./...")
	cmd.Dir = dir
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list ./...: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(output))
	var packages []archtest.Package
	for decoder.More() {
		var pkg archtest.Package
		if err := decoder.Decode(&pkg); err != nil {
			return nil, fmt.Errorf("decode go list output: %w", err)
		}
		packages = append(packages, pkg)
	}
	return packages, nil
}
