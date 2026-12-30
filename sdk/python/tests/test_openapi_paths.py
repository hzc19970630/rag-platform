from pathlib import Path

from rag_platform.operations import SPEC_PATHS

_HTTP_METHODS = frozenset({"get", "post", "put", "patch", "delete", "head", "options"})


def _parse_openapi_methods(spec: str) -> dict[str, set[str]]:
    in_paths = False
    current_path: str | None = None
    methods: dict[str, set[str]] = {}
    for line in spec.splitlines():
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        if not line.startswith(" "):
            in_paths = line.rstrip() == "paths:"
            current_path = None
            continue
        if not in_paths:
            continue
        if line.startswith("  ") and not line.startswith("   ") and line.rstrip().endswith(":"):
            current_path = line.strip()[:-1].strip("'\"")
            methods.setdefault(current_path, set())
            continue
        if (
            current_path is not None
            and line.startswith("    ")
            and not line.startswith("     ")
            and line.rstrip().endswith(":")
        ):
            key = line.strip()[:-1].lower()
            if key in _HTTP_METHODS:
                methods[current_path].add(key)
    return methods


def test_operations_exist_in_openapi() -> None:
    repo_root = Path(__file__).resolve().parents[3]
    spec = (repo_root / "api" / "openapi" / "openapi.yaml").read_text()
    spec_methods = _parse_openapi_methods(spec)
    for operation, (method, path) in SPEC_PATHS.items():
        assert path in spec_methods, f"{operation}: {path} is missing from OpenAPI"
        assert method.lower() in spec_methods[path], (
            f"{operation}: method {method} is missing under {path} (found: {sorted(spec_methods[path])})"
        )
    # Regression guard: verify method check is scoped to each exact path (not global file substring).
    assert "delete" not in spec_methods["/api/v1/search"]
