package retrieval

// dedupeWithinDocument collapses identical text that a single document
// contributed more than once: repeated pages, copied blocks, or a parent block
// whose text equals its only child. The caller sorts candidates first, so the
// highest ranked copy survives and the result is deterministic.
//
// Identical text in different documents is intentionally kept: a second file
// stating the same thing is corroboration the answer may cite, not noise.
func dedupeWithinDocument(candidates []Candidate) ([]Candidate, int) {
	seen := make(map[string]bool, len(candidates))
	kept := make([]Candidate, 0, len(candidates))
	dropped := 0
	for _, candidate := range candidates {
		if candidate.DocumentID == "" || candidate.ContentHash == "" {
			kept = append(kept, candidate)
			continue
		}
		key := candidate.DocumentID + "\x00" + candidate.ContentHash
		if seen[key] {
			dropped++
			continue
		}
		seen[key] = true
		kept = append(kept, candidate)
	}
	return kept, dropped
}

// capPerDocument keeps at most limit candidates per document. A single
// document with many near-matches can otherwise fill every evidence slot and
// starve the rest of the knowledge base. limit <= 0 disables the quota.
func capPerDocument(candidates []Candidate, limit int) ([]Candidate, int) {
	if limit <= 0 {
		return candidates, 0
	}
	counts := make(map[string]int, len(candidates))
	kept := make([]Candidate, 0, len(candidates))
	dropped := 0
	for _, candidate := range candidates {
		if candidate.DocumentID == "" {
			kept = append(kept, candidate)
			continue
		}
		if counts[candidate.DocumentID] >= limit {
			dropped++
			continue
		}
		counts[candidate.DocumentID]++
		kept = append(kept, candidate)
	}
	return kept, dropped
}

// dedupeAcrossKnowledgeBases collapses identical content hashes across
// different knowledge bases when federated search opts into cross-KB dedupe.
// Candidates are already sorted deterministically, so the highest-ranked hit
// survives in O(n) time.
func dedupeAcrossKnowledgeBases(candidates []Candidate) ([]Candidate, int) {
	seen := make(map[string]bool, len(candidates))
	kept := make([]Candidate, 0, len(candidates))
	dropped := 0
	for _, candidate := range candidates {
		if candidate.ContentHash == "" {
			kept = append(kept, candidate)
			continue
		}
		if seen[candidate.ContentHash] {
			dropped++
			continue
		}
		seen[candidate.ContentHash] = true
		kept = append(kept, candidate)
	}
	return kept, dropped
}

// capPerKnowledgeBase keeps at most limit candidates from any single knowledge
// base in O(n) time so one large knowledge base cannot crowd out other targets
// during federated search. limit <= 0 disables the quota.
func capPerKnowledgeBase(candidates []Candidate, limit int) ([]Candidate, int) {
	if limit <= 0 {
		return candidates, 0
	}
	counts := make(map[string]int, len(candidates))
	kept := make([]Candidate, 0, len(candidates))
	dropped := 0
	for _, candidate := range candidates {
		if candidate.KnowledgeBaseID == "" {
			kept = append(kept, candidate)
			continue
		}
		if counts[candidate.KnowledgeBaseID] >= limit {
			dropped++
			continue
		}
		counts[candidate.KnowledgeBaseID]++
		kept = append(kept, candidate)
	}
	return kept, dropped
}
