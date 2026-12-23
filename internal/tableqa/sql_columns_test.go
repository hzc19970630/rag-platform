package tableqa

import (
	"reflect"
	"testing"
)

func TestSQLColumnNames(t *testing.T) {
	tests := []struct {
		name   string
		header []string
		want   []string
	}{
		{
			name:   "empty header",
			header: nil,
			want:   []string{},
		},
		{
			name:   "trims blanks duplicates case-insensitively and avoids __row_number",
			header: []string{"  ", "Revenue", "revenue", "__row_number", "Revenue_2"},
			want:   []string{"column_1", "Revenue", "revenue_2", "__row_number_2", "Revenue_2_2"},
		},
		{
			name:   "preserves ordinary names",
			header: []string{"Account", "Q1", "Q2"},
			want:   []string{"Account", "Q1", "Q2"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := SQLColumnNames(tc.header)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("SQLColumnNames(%v) = %v, want %v", tc.header, got, tc.want)
			}
		})
	}
}
