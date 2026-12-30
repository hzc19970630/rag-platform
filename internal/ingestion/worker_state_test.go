package ingestion

import (
	"strings"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

func TestCleanNormalizedBlockTextPreservesCodeBlocksIntoTokenAwareChunker(t *testing.T) {
	chunker := NewTokenAwareChunker(TokenAwareChunkerOptions{TargetTokens: 120})

	t.Run("explicit code block preserves CRLF-normalized newlines and indentation", func(t *testing.T) {
		raw := "\r\n\r\nfunc add(a, b int) int {\r\n\tif a == 0 {\r\n\t\treturn b\r\n\t}\r\n\treturn a + b\r\n}\r\n   \r\n"
		block := DocumentBlock{
			BlockID:     "b-code",
			Kind:        "code",
			HeadingPath: "API > Helpers",
			Text:        raw,
		}
		block.Text = cleanNormalizedBlockText(block, block.Text)
		want := "func add(a, b int) int {\n\tif a == 0 {\n\t\treturn b\n\t}\n\treturn a + b\n}"
		if block.Text != want {
			t.Fatalf("cleanNormalizedBlockText(code) = %q, want %q", block.Text, want)
		}

		parts := chunker.SplitBlock(block)
		if len(parts) != 1 || parts[0] != want {
			t.Fatalf("TokenAwareChunker.SplitBlock(code) = %#v, want [%q]", parts, want)
		}

		planned := planBlockChunks(block, models.TableAsset{}, IndexModeStandard, chunker, map[string]bool{}, &chunkCoverage{})
		if len(planned) != 1 || planned[0].content != want {
			t.Fatalf("planBlockChunks(code) = %#v, want content %q", planned, want)
		}
	})

	t.Run("backtick fenced code block inside paragraph survives normalization and chunking", func(t *testing.T) {
		raw := "\r\nConfigure the client:\r\n\r\n```go\r\nfunc main() {\r\n    client := New()\r\n    client.Run()\r\n}\r\n```\r\n\r\n"
		block := DocumentBlock{
			BlockID:     "b-fence-bt",
			Kind:        "paragraph",
			HeadingPath: "Guide > Quickstart",
			Text:        raw,
		}
		block.Text = cleanNormalizedBlockText(block, block.Text)
		if !strings.Contains(block.Text, "```go\nfunc main() {\n    client := New()\n    client.Run()\n}\n```") {
			t.Fatalf("fenced code block corrupted during normalization: %q", block.Text)
		}

		parts := chunker.SplitBlock(block)
		if len(parts) != 1 || !strings.Contains(parts[0], "    client := New()\n    client.Run()") {
			t.Fatalf("TokenAwareChunker.SplitBlock(backtick fence) = %#v", parts)
		}
	})

	t.Run("tilde fenced code block inside paragraph survives normalization and chunking", func(t *testing.T) {
		raw := "\nExample script:\r\n~~~python\r\ndef greet(name):\r\n    if name:\r\n        return f'hi {name}'\r\n~~~\n\n"
		block := DocumentBlock{
			BlockID: "b-fence-tilde",
			Kind:    "paragraph",
			Text:    raw,
		}
		block.Text = cleanNormalizedBlockText(block, block.Text)
		if !strings.Contains(block.Text, "~~~python\ndef greet(name):\n    if name:\n        return f'hi {name}'\n~~~") {
			t.Fatalf("tilde fenced code block corrupted: %q", block.Text)
		}

		parts := chunker.SplitBlock(block)
		if len(parts) != 1 || !strings.Contains(parts[0], "        return f'hi {name}'") {
			t.Fatalf("TokenAwareChunker.SplitBlock(tilde fence) = %#v", parts)
		}
	})

	t.Run("plain prose still collapses newlines and extra spaces", func(t *testing.T) {
		block := DocumentBlock{
			BlockID: "b-prose",
			Kind:    "paragraph",
			Text:    "  Hello   world\r\n\tfrom   normalization  ",
		}
		if got := cleanNormalizedBlockText(block, block.Text); got != "Hello world from normalization" {
			t.Fatalf("cleanNormalizedBlockText(prose) = %q", got)
		}
	})

	t.Run("ocr block without code fence keeps multiline markdown normalization", func(t *testing.T) {
		block := DocumentBlock{
			BlockID:    "b-ocr",
			Kind:       "paragraph",
			SourcePath: "ocr:page-1",
			Text:       "  #  Title  \r\n\r\n  | A |  B | \r\n",
		}
		want := "# Title\n\n| A | B |"
		if got := cleanNormalizedBlockText(block, block.Text); got != want {
			t.Fatalf("cleanNormalizedBlockText(ocr) = %q, want %q", got, want)
		}
	})
}
