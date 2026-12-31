// Command checktenancy fails when a raw SQL statement or direct GORM chain
// touches a tenant-owned table without a tenant predicate, when authorization
// bypasses authz.AuthorizeResource, or when a foreign package writes to a core
// governance table outside its authoritative owner.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"

	"github.com/hzc19970630/rag-platform/internal/archtest"
)

func main() {
	root, err := moduleRootDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "checktenancy:", err)
		os.Exit(1)
	}
	files, err := archtest.LoadTenancyFiles(root, "internal", "cmd")
	if err != nil {
		fmt.Fprintln(os.Stderr, "checktenancy:", err)
		os.Exit(1)
	}
	violations, err := archtest.CheckTenancy(files)
	if err != nil {
		fmt.Fprintln(os.Stderr, "checktenancy:", err)
		os.Exit(1)
	}
	gormViolations, err := archtest.CheckGormTenancy(files)
	if err != nil {
		fmt.Fprintln(os.Stderr, "checktenancy:", err)
		os.Exit(1)
	}
	authzViolations := archtest.CheckAuthorization(files)
	ownershipReport, err := archtest.CheckTableOwnershipReport(files)
	if err != nil {
		fmt.Fprintln(os.Stderr, "checktenancy table ownership:", err)
		os.Exit(1)
	}
	for _, violation := range violations {
		fmt.Fprintln(os.Stderr, violation)
	}
	for _, violation := range gormViolations {
		fmt.Fprintln(os.Stderr, violation)
	}
	for _, violation := range authzViolations {
		fmt.Fprintln(os.Stderr, violation)
	}
	for _, violation := range ownershipReport.Violations {
		fmt.Fprintln(os.Stderr, violation)
	}
	for _, stale := range ownershipReport.Stale {
		fmt.Fprintf(os.Stderr, "stale table ownership allowlist entry %s on %s: remove it from TableOwnershipAllowlist\n",
			stale.File, stale.Table)
	}
	if len(violations) == 0 && len(gormViolations) == 0 && len(authzViolations) == 0 &&
		len(ownershipReport.Violations) == 0 && len(ownershipReport.Stale) == 0 {
		return
	}
	fmt.Fprintf(os.Stderr, "checktenancy: %d raw statement(s), %d GORM chain(s), %d authorization bypass(es), %d cross-domain table write(s), and %d stale allowlist entry(ies) failed\n",
		len(violations), len(gormViolations), len(authzViolations), len(ownershipReport.Violations), len(ownershipReport.Stale))
	os.Exit(1)
}

func moduleRootDir() (string, error) {
	output, err := exec.Command("go", "list", "-m", "-json").Output()
	if err != nil {
		return "", fmt.Errorf("go list -m -json: %w", err)
	}
	var mod struct {
		Dir string `json:"Dir"`
	}
	if err := json.Unmarshal(output, &mod); err != nil {
		return "", fmt.Errorf("decode go list -m -json: %w", err)
	}
	if mod.Dir == "" {
		return "", fmt.Errorf("go list -m -json returned empty Dir")
	}
	return mod.Dir, nil
}
