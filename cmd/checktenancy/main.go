// Command checktenancy fails when a raw SQL statement touches a tenant-owned
// table without a tenant predicate and without an explicit allowlist reason.
// It is the raw-SQL counterpart to the tenantdb guard used by GORM chains.
package main

import (
	"fmt"
	"os"

	"github.com/hzc19970630/rag-platform/internal/archtest"
)

func main() {
	files, err := archtest.LoadTenancyFiles(".", "internal", "cmd")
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
	for _, violation := range violations {
		fmt.Fprintln(os.Stderr, violation)
	}
	for _, violation := range gormViolations {
		fmt.Fprintln(os.Stderr, violation)
	}
	for _, violation := range authzViolations {
		fmt.Fprintln(os.Stderr, violation)
	}
	if len(violations) == 0 && len(gormViolations) == 0 && len(authzViolations) == 0 {
		return
	}
	fmt.Fprintf(os.Stderr, "checktenancy: %d raw statement(s), %d GORM chain(s), and %d authorization bypass(es) failed\n",
		len(violations), len(gormViolations), len(authzViolations))
	os.Exit(1)
}
