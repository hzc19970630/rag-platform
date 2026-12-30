package agenttools

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/hzc19970630/rag-platform/internal/contracts/model"
)

func spec(name string) model.ToolSpec {
	return model.ToolSpec{
		Name: name, Description: name, ReadOnly: true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"question": map[string]any{"type": "string"},
			},
			"required": []any{"question"},
		},
	}
}

func echoTool(name string) Tool {
	return Tool{
		Spec: spec(name),
		Execute: func(ctx context.Context, call Call) (Result, error) {
			return Result{Content: "answer:" + call.Parsed["question"].(string)}, nil
		},
	}
}

func TestRegistryRegisterAndSpecs(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(echoTool("b_tool")); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := registry.Register(echoTool("a_tool")); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := registry.Register(echoTool("a_tool")); err == nil {
		t.Fatal("duplicate tool accepted")
	}
	if err := registry.Register(Tool{Spec: spec("no_exec")}); err == nil {
		t.Fatal("tool without executor accepted")
	}
	specs := registry.Specs()
	if len(specs) != 2 || specs[0].Name != "a_tool" || specs[1].Name != "b_tool" {
		t.Fatalf("specs = %+v", specs)
	}
}

func TestRegistryInvoke(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(echoTool("echo")); err != nil {
		t.Fatalf("register: %v", err)
	}
	outcome := registry.Invoke(context.Background(), "echo", Scope{}, `{"question":"hi"}`)
	if outcome.IsError || outcome.Content != "answer:hi" {
		t.Fatalf("outcome = %+v", outcome)
	}
	if outcome := registry.Invoke(context.Background(), "missing", Scope{}, `{}`); !outcome.IsError || !strings.Contains(outcome.Content, "unknown_tool") {
		t.Fatalf("unknown outcome = %+v", outcome)
	}
	if outcome := registry.Invoke(context.Background(), "echo", Scope{}, `{}`); !outcome.IsError || !strings.Contains(outcome.Content, "invalid_arguments") {
		t.Fatalf("argument outcome = %+v", outcome)
	}
}

func TestRegistryAuthorizationReadOnlyAndRecovery(t *testing.T) {
	registry := NewRegistry()
	denied := echoTool("denied")
	denied.Guard = func(context.Context, Scope) error { return errors.New("no access") }
	if err := registry.Register(denied); err != nil {
		t.Fatalf("register: %v", err)
	}
	if outcome := registry.Invoke(context.Background(), "denied", Scope{}, `{"question":"x"}`); !outcome.IsError || !strings.Contains(outcome.Content, "tool_forbidden") {
		t.Fatalf("denied outcome = %+v", outcome)
	}
	write := echoTool("write")
	write.Spec.ReadOnly = false
	if err := registry.Register(write); err != nil {
		t.Fatalf("register: %v", err)
	}
	if outcome := registry.Invoke(context.Background(), "write", Scope{}, `{"question":"x"}`); !outcome.IsError || !strings.Contains(outcome.Content, "tool_not_read_only") {
		t.Fatalf("write outcome = %+v", outcome)
	}
	crash := echoTool("crash")
	crash.Execute = func(context.Context, Call) (Result, error) { panic("boom") }
	if err := registry.Register(crash); err != nil {
		t.Fatalf("register: %v", err)
	}
	if outcome := registry.Invoke(context.Background(), "crash", Scope{}, `{"question":"x"}`); !outcome.IsError || !strings.Contains(outcome.Content, "panicked") {
		t.Fatalf("panic outcome = %+v", outcome)
	}
}

func TestRegistryTruncatesOutputAndMarshalsData(t *testing.T) {
	registry := NewRegistry()
	long := echoTool("long")
	long.OutputLimit = 32
	long.Execute = func(context.Context, Call) (Result, error) { return Result{Content: strings.Repeat("x", 100)}, nil }
	if err := registry.Register(long); err != nil {
		t.Fatalf("register: %v", err)
	}
	outcome := registry.Invoke(context.Background(), "long", Scope{}, `{"question":"x"}`)
	if !outcome.Truncated || len(outcome.Content) != 32 || !strings.Contains(outcome.Content, "[tool output truncated]") {
		t.Fatalf("truncated outcome = %q (%d)", outcome.Content, len(outcome.Content))
	}
	data := echoTool("data")
	data.Execute = func(context.Context, Call) (Result, error) { return Result{Data: map[string]any{"rows": 2}}, nil }
	if err := registry.Register(data); err != nil {
		t.Fatalf("register: %v", err)
	}
	if outcome := registry.Invoke(context.Background(), "data", Scope{}, `{"question":"x"}`); outcome.Content != `{"rows":2}` {
		t.Fatalf("data content = %q", outcome.Content)
	}
}

func TestTruncateNeverSplitsMultiByteUTF8CJKRunes(t *testing.T) {
	cjk := strings.Repeat("中文测试数据", 10)
	// Test every byte limit across rune boundaries, both below and above marker size.
	for _, limit := range []int{1, 2, 3, 4, 5, 7, 25, 26, 27, 28, 30, 31, 32, 35} {
		out, truncated := truncate(cjk, limit)
		if !truncated {
			t.Fatalf("limit=%d expected truncation", limit)
		}
		if len(out) > limit {
			t.Fatalf("limit=%d exceeded byte cap: len=%d out=%q", limit, len(out), out)
		}
		if !utf8.ValidString(out) {
			t.Fatalf("limit=%d produced invalid UTF-8 by splitting multi-byte rune: %x", limit, []byte(out))
		}
	}
	// Verify via Registry.Invoke as well.
	registry := NewRegistry()
	tool := echoTool("cjk_long")
	tool.OutputLimit = 32 // 32 - 24 (marker) = 8 bytes -> must cut at 6 bytes (2 Chinese runes), never 8!
	tool.Execute = func(context.Context, Call) (Result, error) {
		return Result{Content: "中文财务报表汇总金额共计三百万元整"}, nil
	}
	if err := registry.Register(tool); err != nil {
		t.Fatalf("register: %v", err)
	}
	outcome := registry.Invoke(context.Background(), "cjk_long", Scope{}, `{"question":"x"}`)
	if !outcome.Truncated || !utf8.ValidString(outcome.Content) || !strings.HasPrefix(outcome.Content, "中文\n[tool output truncated]") {
		t.Fatalf("unexpected CJK truncation outcome: valid=%v content=%q", utf8.ValidString(outcome.Content), outcome.Content)
	}
}

func TestTruncateUTF8BytesHandlesInvalidUTF8BeforeCJKWithoutSplittingRunes(t *testing.T) {
	// Invalid byte (0xff) immediately followed by 3-byte CJK rune '中' (0xe4 0xb8 0xad) + 'x'.
	// range + utf8.RuneLen(utf8.RuneError) miscounted 0xff as 3 bytes and cut into '中' ("\xff\xe4\xb8").
	raw := "\xff中x"
	if got := truncateUTF8Bytes(raw, 3); got != "\xff" {
		t.Fatalf("truncateUTF8Bytes(%x, 3) = %x, want %x (must not split valid CJK rune)", []byte(raw), []byte(got), []byte("\xff"))
	}
	if got := truncateUTF8Bytes(raw, 4); got != "\xff中" {
		t.Fatalf("truncateUTF8Bytes(%x, 4) = %x, want %x", []byte(raw), []byte(got), []byte("\xff中"))
	}
	if got := truncateUTF8Bytes("\xffabcd", 4); got != "\xffabc" {
		t.Fatalf("truncateUTF8Bytes invalid+ASCII = %x, want %x", []byte(got), []byte("\xffabc"))
	}
}
