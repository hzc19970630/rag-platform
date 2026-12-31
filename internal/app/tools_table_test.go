package app

import (
	"testing"

	"github.com/hzc19970630/rag-platform/internal/ingestion"
)

func TestTableAgentResultOmitsPhysicalRowCitationForGroupedQueries(t *testing.T) {
	grouped := &ingestion.TableAskResult{
		Operation:   "sum",
		MatchedRows: 42,
		DocumentID:  "doc-1",
		AssetID:     "asset-1",
		Sheet:       "Orders",
		GroupBy:     []string{"Region"},
		Rows: []ingestion.TableRowView{
			{RowNumber: 1, Cells: map[string]string{"Region": "East", "metric_value": "1200", "row_count": "20"}},
			{RowNumber: 2, Cells: map[string]string{"Region": "West", "metric_value": "900", "row_count": "22"}},
		},
	}
	_, evidence := tableAgentResult(grouped, "kb-1")
	if len(evidence) != 2 {
		t.Fatalf("expected 2 grouped evidence items, got %d", len(evidence))
	}
	if evidence[0].RowStart != 0 || evidence[0].RowEnd != 0 || evidence[0].SourcePath != "sheet:Orders!group:1" {
		t.Fatalf("grouped evidence[0] fabricated row citation: %+v", evidence[0])
	}
	if evidence[1].RowStart != 0 || evidence[1].RowEnd != 0 || evidence[1].SourcePath != "sheet:Orders!group:2" {
		t.Fatalf("grouped evidence[1] fabricated row citation: %+v", evidence[1])
	}

	// Non-grouped row lookups preserve physical spreadsheet RowStart/RowEnd and !row:N SourcePath.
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
	_, rowEvidence := tableAgentResult(unGrouped, "kb-1")
	if len(rowEvidence) != 1 || rowEvidence[0].RowStart != 17 || rowEvidence[0].RowEnd != 17 || rowEvidence[0].SourcePath != "sheet:Orders!row:17" {
		t.Fatalf("row lookup evidence = %+v, want RowStart/End=17 and sheet:Orders!row:17", rowEvidence)
	}
}
