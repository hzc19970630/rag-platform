package dlp

import (
	"strings"
	"testing"
)

func TestEngineMasksFinancialPIIAndPreservesCitations(t *testing.T) {
	engine, err := Compile(PolicySpec{
		Enabled:      true,
		Mode:         ModeMask,
		BuiltinRules: DefaultBuiltinRules(),
		CustomRules: []CustomRuleConfig{
			{Name: "acct", Pattern: `ACCT-\d{6}`, Action: ActionRedact, Enabled: true},
		},
	})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	// Valid GB 11643 ID: 11010519491231002X; invalid checksum: 110105194912310021.
	// Valid Luhn card: 6222021001123456780? Let's verify: 6222020200001234560 -> check via validBankCard.
	sample := "客户张三身份证11010519491231002X，非身份证订单号110105194912310021，手机13812345678，邮箱alice@bank.example.com，账号ACCT-987654，密钥sk-live1234567890abcd [1][2]。"
	res := engine.Apply(sample)
	if !res.Modified || res.Blocked {
		t.Fatalf("expected modified=true blocked=false, got %+v", res)
	}
	if strings.Contains(res.Text, "11010519491231002X") {
		t.Fatalf("valid CN ID card leaked: %s", res.Text)
	}
	if !strings.Contains(res.Text, "110105194912310021") {
		t.Fatalf("invalid-checksum order number should not be falsely masked: %s", res.Text)
	}
	if !strings.Contains(res.Text, "138****5678") {
		t.Fatalf("expected masked mobile, got %s", res.Text)
	}
	if !strings.Contains(res.Text, "al***@bank.example.com") {
		t.Fatalf("expected masked email, got %s", res.Text)
	}
	if !strings.Contains(res.Text, "[REDACTED:ACCT]") {
		t.Fatalf("expected custom rule redaction, got %s", res.Text)
	}
	if !strings.Contains(res.Text, "[REDACTED:SECRET]") {
		t.Fatalf("expected secret redaction, got %s", res.Text)
	}
	if !strings.Contains(res.Text, "[1][2]") {
		t.Fatalf("citation markers must stay intact: %s", res.Text)
	}
}

func TestEngineBankCardLuhnAndBlockMode(t *testing.T) {
	if !validBankCard("4532015112830366") {
		t.Fatalf("expected valid Luhn card")
	}
	if validBankCard("4532015112830367") {
		t.Fatalf("expected invalid Luhn card to fail")
	}
	if validBankCard("0000000000000000") {
		t.Fatalf("expected all-zero digits to fail")
	}

	engine, err := Compile(PolicySpec{
		Enabled:      true,
		Mode:         ModeBlock,
		BuiltinRules: DefaultBuiltinRules(),
	})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	res := engine.Apply("卡号 4532015112830366 请打款")
	if !res.Blocked || res.Total != 1 {
		t.Fatalf("expected block mode to block bank card, got %+v", res)
	}
}

func TestEngineKWayHeapMergeOverlapPriority(t *testing.T) {
	// Custom redact rule overlaps the same span as builtin cn_mobile (mask):
	// higher priority (redact > mask) must win deterministically via k-way heap.
	engine, err := Compile(PolicySpec{
		Enabled: true,
		Mode:    ModeMask,
		BuiltinRules: []BuiltinRuleConfig{
			{ID: RuleCNMobile, Enabled: true, Action: ActionMask},
			{ID: RuleEmail, Enabled: true, Action: ActionMask},
		},
		CustomRules: []CustomRuleConfig{
			{Name: "vip_phone", Pattern: `138\d{8}`, Action: ActionRedact, Replacement: "[VIP_PHONE]", Enabled: true},
		},
	})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	res := engine.Apply("主叫13812345678 被叫13987654321 邮箱a@fin.test")
	if res.Blocked || !res.Modified || res.Total != 3 {
		t.Fatalf("unexpected k-way merge result: %+v", res)
	}
	want := "主叫[VIP_PHONE] 被叫139****4321 邮箱a***@fin.test"
	if res.Text != want {
		t.Fatalf("got %q, want %q", res.Text, want)
	}
}

func TestEngineHigherPriorityBlockAndRedactNotSwallowedByEarlierLowerPriorityMask(t *testing.T) {
	// P0 regression: email mask span starting at or before a secret_token block
	// span must NEVER swallow the higher-priority block trigger.
	blockEngine, err := Compile(PolicySpec{
		Enabled: true,
		Mode:    ModeMask,
		BuiltinRules: []BuiltinRuleConfig{
			{ID: RuleEmail, Enabled: true, Action: ActionMask},
			{ID: RuleSecretToken, Enabled: true, Action: ActionBlock},
			{ID: RuleCNMobile, Enabled: true, Action: ActionMask},
		},
	})
	if err != nil {
		t.Fatalf("Compile blockEngine: %v", err)
	}
	for _, sample := range []string{
		"sk-abcdefghijkl123456@example.com",
		"alice+sk-abcdefghijkl123456@example.com",
		"prefix foo.sk-abcdefghijkl123456@example.com suffix",
		"phone 13812345678 and alice.sk-abcdefghijkl123456@example.com",
	} {
		res := blockEngine.Apply(sample)
		if !res.Blocked {
			t.Fatalf("Apply(%q) must trigger block, got %+v", sample, res)
		}
		foundBlock := false
		for _, f := range res.Findings {
			if f.Rule == RuleSecretToken && f.Action == ActionBlock {
				foundBlock = true
			}
		}
		if !foundBlock {
			t.Fatalf("Apply(%q) missing secret_token:block finding: %+v", sample, res.Findings)
		}
	}

	// Higher-priority redact nested inside an earlier-starting mask span also wins,
	// while non-overlapping mask spans elsewhere in the text are still applied.
	redactEngine, err := Compile(PolicySpec{
		Enabled: true,
		Mode:    ModeMask,
		BuiltinRules: []BuiltinRuleConfig{
			{ID: RuleEmail, Enabled: true, Action: ActionMask},
			{ID: RuleSecretToken, Enabled: true, Action: ActionRedact},
			{ID: RuleCNMobile, Enabled: true, Action: ActionMask},
		},
	})
	if err != nil {
		t.Fatalf("Compile redactEngine: %v", err)
	}
	res := redactEngine.Apply("tel 13812345678 mail foo.sk-abcdefghijkl123456@example.com ok bob@bank.test")
	if res.Blocked || !res.Modified {
		t.Fatalf("unexpected redact result: %+v", res)
	}
	if strings.Contains(res.Text, "sk-abcdefghijkl123456") {
		t.Fatalf("secret leaked: %s", res.Text)
	}
	if !strings.Contains(res.Text, "[REDACTED:SECRET]") || !strings.Contains(res.Text, "138****5678") || !strings.Contains(res.Text, "bo***@bank.test") {
		t.Fatalf("expected nested redact + surrounding masks, got %q", res.Text)
	}
}

func TestEngineDiscardedBroadLowerTierSpanDoesNotShadowNestedSameTierPII(t *testing.T) {
	// Regression: a broad lower-priority mask rule ("TAG:...END") overlaps BOTH a
	// nested higher-priority secret_token redact span AND a non-overlapping same-tier
	// cn_mobile mask span. Because the broad span is rejected for colliding with the
	// higher-priority span, it MUST NOT shadow the nested cn_mobile span into leaking cleartext.
	engine, err := Compile(PolicySpec{
		Enabled: true,
		Mode:    ModeMask,
		BuiltinRules: []BuiltinRuleConfig{
			{ID: RuleSecretToken, Enabled: true, Action: ActionRedact},
			{ID: RuleCNMobile, Enabled: true, Action: ActionMask},
		},
		CustomRules: []CustomRuleConfig{
			{Name: "broad_tag", Pattern: `TAG:[^\n]+END`, Action: ActionMask, Enabled: true},
			// Custom rule intentionally matching trailing hyphen/space must NOT be trimmed.
			{Name: "trailing_sep", Pattern: `CODE-\d{4}-`, Action: ActionRedact, Replacement: "[CODE]", Enabled: true},
		},
	})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	input := "TAG: mobile 13812345678 secret sk-abcdefghijkl123456 END and CODE-1234-done"
	res := engine.Apply(input)
	if res.Blocked || !res.Modified {
		t.Fatalf("unexpected result: %+v", res)
	}
	if strings.Contains(res.Text, "13812345678") {
		t.Fatalf("nested cn_mobile leaked in cleartext due to broad span shadowing: %q", res.Text)
	}
	if strings.Contains(res.Text, "sk-abcdefghijkl123456") {
		t.Fatalf("secret_token leaked: %q", res.Text)
	}
	if !strings.Contains(res.Text, "138****5678") || !strings.Contains(res.Text, "[REDACTED:SECRET]") {
		t.Fatalf("expected both masked mobile and redacted secret, got %q", res.Text)
	}
	if !strings.Contains(res.Text, "[CODE]done") {
		t.Fatalf("custom rule trailing separator must be preserved in replacement, got %q", res.Text)
	}
}
