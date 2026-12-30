package cjk

import "testing"

func TestContainsCoversCJKExtensionAHiraganaKatakanaAndHangul(t *testing.T) {
	positives := []struct {
		name  string
		input string
	}{
		{"cjk unified", "知识库"},
		{"cjk extension A", "㐀㐁"},
		{"cjk extension B", "𠮷野"},
		{"cjk compatibility", "豈"},
		{"hiragana", "こんにちは"},
		{"katakana", "カタカナ"},
		{"hangul syllables", "한국어"},
		{"hangul jamo", "ㄱㄴㄷ"},
		{"mixed latin and hangul", "rag검색"},
	}
	for _, tc := range positives {
		if !Contains(tc.input) {
			t.Errorf("Contains(%s %q) = false, want true", tc.name, tc.input)
		}
	}
	for _, neg := range []string{"", "hello world 123", "café", "αβγ"} {
		if Contains(neg) {
			t.Errorf("Contains(%q) = true, want false", neg)
		}
	}
}
