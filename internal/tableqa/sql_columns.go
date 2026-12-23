package tableqa

import (
	"fmt"
	"strings"
)

// SQLColumnNames mirrors services/tablehouse._sql_columns so generated SQL
// statements and HTTP catalog views bind to the exact same Parquet columns.
func SQLColumnNames(header []string) []string {
	names := make([]string, len(header))
	seen := make(map[string]bool, len(header))
	for index, raw := range header {
		name := strings.TrimSpace(raw)
		if name == "" {
			name = fmt.Sprintf("column_%d", index+1)
		}
		candidate := name
		for suffix := 2; seen[strings.ToLower(candidate)] || strings.EqualFold(candidate, "__row_number"); suffix++ {
			candidate = fmt.Sprintf("%s_%d", name, suffix)
		}
		seen[strings.ToLower(candidate)] = true
		names[index] = candidate
	}
	return names
}
