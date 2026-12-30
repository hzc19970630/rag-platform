#!/usr/bin/env python3
"""Bridge module so `unittest discover -s scripts/evalkit/tests` also runs integrity tests."""

from __future__ import annotations

import sys
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[3]
if str(REPO_ROOT) not in sys.path:
    sys.path.insert(0, str(REPO_ROOT))

from scripts.evalkit.test_integrity import (  # noqa: E402, F401
    AntiCheatDetectionTests,
    CorpusRealismGateTests,
    IntegrityCliTests,
    LegacyCheckedInSetsAuditTests,
    RealisticSuiteIntegrityTests,
)
from scripts.evalkit.test_semantic import (  # noqa: E402, F401
    M3EvalSemanticCompatibilityTests,
    SemanticScoringTests,
    SemanticTokenizerTests,
)

if __name__ == "__main__":
    unittest.main()
