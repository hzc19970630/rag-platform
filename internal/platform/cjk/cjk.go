// Package cjk holds the CJK detection and bigram split shared by BM25 indexing
// and the offline query-term extractor.
package cjk

import "unicode"

func Contains(value string) bool {
	for _, r := range value {
		if isCJKRune(r) {
			return true
		}
	}
	return false
}

func isCJKRune(r rune) bool {
	if unicode.Is(unicode.Han, r) {
		return true
	}
	switch {
	case r >= 0x3400 && r <= 0x4DBF: // CJK Unified Ideographs Extension A
		return true
	case r >= 0x4E00 && r <= 0x9FFF: // CJK Unified Ideographs
		return true
	case r >= 0xF900 && r <= 0xFAFF: // CJK Compatibility Ideographs
		return true
	case r >= 0x3040 && r <= 0x309F: // Hiragana
		return true
	case r >= 0x30A0 && r <= 0x30FF: // Katakana (includes U+30FC prolonged sound mark)
		return true
	case r >= 0x31F0 && r <= 0x31FF: // Katakana Phonetic Extensions
		return true
	case r >= 0x1100 && r <= 0x11FF: // Hangul Jamo
		return true
	case r >= 0x3130 && r <= 0x318F: // Hangul Compatibility Jamo
		return true
	case r >= 0xAC00 && r <= 0xD7AF: // Hangul Syllables
		return true
	default:
		return false
	}
}

// Bigrams returns every adjacent rune pair. Chinese is written without spaces,
// so a whole-run token would rarely match the indexed text.
func Bigrams(value string) []string {
	runes := []rune(value)
	result := make([]string, 0, max(0, len(runes)-1))
	for index := 0; index+1 < len(runes); index++ {
		result = append(result, string(runes[index:index+2]))
	}
	return result
}
