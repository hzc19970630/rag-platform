package app

import (
	"strings"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/ingestion"
)

func TestTableAgentResultOmitsPhysicalRowCitationForGroupedQueries(t *testing.T) {
	// 1. Non-paginated grouped aggregate query uses 1-based group ranks ("group N:") and !group:N paths.
	grouped := &ingestion.TableAskResult{
		Operation:   "sum",
		MatchedRows: 42,
		DocumentID:  "doc-1",
		AssetID:     "asset-1",
		Sheet:       "Orders",
		GroupBy:     []string{"Region"},
		Rows: []ingestion.TableRowView{
			{RowNumber: 1, Cells: map[string]string{"Region": "East", "metric_value": "1200", "row_count": "20"}},
			{RowNumber: 0, Cells: map[string]string{"Region": "West", "metric_value": "900", "row_count": "22"}},
		},
	}
	content, evidence := tableAgentResult(grouped, "kb-1")
	if len(evidence) != 2 {
		t.Fatalf("expected 2 grouped evidence items, got %d", len(evidence))
	}
	if strings.Contains(content, "offset=") {
		t.Fatalf("non-paginated summary must omit offset=: %q", content)
	}
	if strings.Contains(content, "row 1:") || !strings.Contains(content, "group 1: Region=East") || !strings.Contains(content, "group 2: Region=West") {
		t.Fatalf("grouped content must format rows as 'group N:':\n%s", content)
	}
	if evidence[0].RowStart != 0 || evidence[0].RowEnd != 0 || evidence[0].SourcePath != "sheet:Orders!group:1" || !strings.HasPrefix(evidence[0].Text, "group 1: ") {
		t.Fatalf("grouped evidence[0] mismatch: %+v", evidence[0])
	}
	if evidence[1].RowStart != 0 || evidence[1].RowEnd != 0 || evidence[1].SourcePath != "sheet:Orders!group:2" || !strings.HasPrefix(evidence[1].Text, "group 2: ") {
		t.Fatalf("grouped evidence[1] mismatch: %+v", evidence[1])
	}

	// 2. Paginated grouped query (Offset: 20) emits offset=20 in header and offset-aware group ranks 21, 22.
	pagedGrouped := &ingestion.TableAskResult{
		Operation:   "sum",
		MatchedRows: 100,
		Offset:      20,
		DocumentID:  "doc-1",
		AssetID:     "asset-1",
		Sheet:       "Orders",
		GroupBy:     []string{"Region"},
		Rows: []ingestion.TableRowView{
			{RowNumber: 1, Cells: map[string]string{"Region": "North", "metric_value": "300", "row_count": "5"}},
			{RowNumber: 2, Cells: map[string]string{"Region": "South", "metric_value": "250", "row_count": "4"}},
		},
	}
	pagedContent, pagedEv := tableAgentResult(pagedGrouped, "kb-1")
	if !strings.HasPrefix(pagedContent, "operation=sum matchedRows=100 offset=20\n") {
		t.Fatalf("paginated grouped summary header mismatch:\n%s", pagedContent)
	}
	if !strings.Contains(pagedContent, "group 21: Region=North") || !strings.Contains(pagedContent, "group 22: Region=South") {
		t.Fatalf("paginated grouped lines missing offset-aware ranks:\n%s", pagedContent)
	}
	if len(pagedEv) != 2 ||
		pagedEv[0].RowStart != 0 || pagedEv[0].RowEnd != 0 || pagedEv[0].SourcePath != "sheet:Orders!group:21" || !strings.HasPrefix(pagedEv[0].Text, "group 21: ") ||
		pagedEv[1].RowStart != 0 || pagedEv[1].RowEnd != 0 || pagedEv[1].SourcePath != "sheet:Orders!group:22" || !strings.HasPrefix(pagedEv[1].Text, "group 22: ") {
		t.Fatalf("paginated grouped evidence mismatch: %+v", pagedEv)
	}

	// 3. Non-grouped row lookups preserve physical spreadsheet RowStart/RowEnd, "row N:" lines, and !row:N SourcePath.
	unGrouped := &ingestion.TableAskResult{
		Operation:   "rows",
		MatchedRows: 1,
		DocumentID:  "doc-1",
		AssetID:     "asset-1",
		Sheet:       "Orders",
		Rows: []ingestion.TableRowView{
			{RowNumber: 17, Cells: map[string]string{"OrderID": "A-17"}},
		},
	}
	rowContent, rowEvidence := tableAgentResult(unGrouped, "kb-1")
	if !strings.Contains(rowContent, "row 17: OrderID=A-17") {
		t.Fatalf("non-grouped row content mismatch:\n%s", rowContent)
	}
	if len(rowEvidence) != 1 || rowEvidence[0].RowStart != 17 || rowEvidence[0].RowEnd != 17 || rowEvidence[0].SourcePath != "sheet:Orders!row:17" || rowEvidence[0].Text != "row 17: OrderID=A-17" {
		t.Fatalf("row lookup evidence = %+v, want RowStart/End=17 and sheet:Orders!row:17", rowEvidence)
	}
}
