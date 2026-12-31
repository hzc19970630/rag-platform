"""Dataset loading and structural validation.

The common checks cover invariants every suite depends on before it uploads a
single fixture: the file is UTF-8 JSON, the schema version and name are declared,
fixtures have bare unique filenames and non-empty content, and every case has a
unique id, a type and a question. Suite-specific semantics (document roles,
permission probes, graph reachability) stay in the suite validators.
"""

from __future__ import annotations

import csv
import json
from pathlib import Path

MAX_FILENAME_LENGTH = 255

BINARY_MAGIC_BY_EXT: dict[str, tuple[bytes, ...]] = {
    ".pdf": (b"%PDF-",),
    ".docx": (b"PK\x03\x04",),
    ".xlsx": (b"PK\x03\x04",),
    ".pptx": (b"PK\x03\x04",),
    ".png": (b"\x89PNG\r\n\x1a\n",),
    ".jpg": (b"\xff\xd8\xff",),
    ".jpeg": (b"\xff\xd8\xff",),
}


class DatasetError(Exception):
    """Raised when a dataset cannot be read as UTF-8 JSON."""


def _validate_fixture_file_ref(file_ref: object) -> str | None:
    """Validate syntax of an optional relative fixture 'file' path (no absolute or '..')."""
    if not isinstance(file_ref, str) or not file_ref.strip():
        return "fixture file must be a non-empty relative path string"
    if file_ref != file_ref.strip():
        return f"fixture file {file_ref!r} has leading or trailing whitespace"
    if "\x00" in file_ref:
        return f"fixture file {file_ref!r} contains NUL byte"
    if file_ref.startswith(("/", "\\")):
        return f"fixture file {file_ref!r} must be a relative path, not absolute"
    # Reject Windows drive letters like C:... or pure absolute Path forms.
    if len(file_ref) >= 2 and file_ref[1] == ":":
        return f"fixture file {file_ref!r} must be a relative path without drive letters"
    norm = file_ref.replace("\\", "/")
    parts = [part for part in norm.split("/") if part != ""]
    if not parts or any(part in {".", ".."} for part in parts):
        return f"fixture file {file_ref!r} must not contain '.' or '..' traversal segments"
    if Path(file_ref).is_absolute():
        return f"fixture file {file_ref!r} must be a relative path, not absolute"
    return None


def resolve_fixture_path(file_ref: str, base_dir: Path | str) -> Path:
    """Resolve a fixture 'file' path safely inside base_dir, rejecting traversal escapes."""
    syntax_err = _validate_fixture_file_ref(file_ref)
    if syntax_err:
        raise DatasetError(syntax_err)
    base_resolved = Path(base_dir).resolve()
    candidate = (base_resolved / Path(*file_ref.replace("\\", "/").split("/"))).resolve()
    try:
        candidate.relative_to(base_resolved)
    except ValueError:
        raise DatasetError(
            f"fixture file {file_ref!r} escapes dataset directory {base_resolved}"
        ) from None
    return candidate


def validate_binary_magic(filename: str, data: bytes) -> str | None:
    """Verify leading magic bytes for known binary fixture extensions."""
    suffix = Path(filename).suffix.lower()
    expected = BINARY_MAGIC_BY_EXT.get(suffix)
    if not expected:
        return None
    if not any(data.startswith(sig) for sig in expected):
        return (
            f"binary fixture {filename!r} has invalid magic bytes for {suffix} "
            f"(got {data[:8]!r})"
        )
    return None


def load_fixture_bytes(fixture: dict, base_dir: Path | str | None = None) -> bytes:
    """Return raw bytes for a fixture ('file' binary on disk, or UTF-8 encoded 'content')."""
    file_ref = fixture.get("file")
    if file_ref is not None:
        if base_dir is None:
            raise DatasetError(
                f"fixture {fixture.get('filename')!r} declares file={file_ref!r} "
                "but no base_dir was provided"
            )
        path = resolve_fixture_path(file_ref, base_dir)
        if not path.is_file():
            raise DatasetError(f"fixture file not found: {path}")
        data = path.read_bytes()
        if not data:
            raise DatasetError(f"fixture file is empty: {path}")
        filename = str(fixture.get("filename") or path.name)
        magic_err = validate_binary_magic(filename, data)
        if magic_err:
            raise DatasetError(magic_err)
        path_magic_err = validate_binary_magic(path.name, data)
        if path_magic_err:
            raise DatasetError(path_magic_err)
        return data
    content = fixture.get("content")
    if not isinstance(content, str):
        raise DatasetError(f"fixture {fixture.get('filename')!r} content must be a string")
    return content.encode("utf-8")


def _parse_pipe_cells(line: str) -> list[str]:
    stripped = line.strip()
    if "|" not in stripped:
        return []
    if stripped.startswith("|"):
        stripped = stripped[1:]
    if stripped.endswith("|"):
        stripped = stripped[:-1]
    return [cell.strip() for cell in stripped.split("|")]


def _parse_csv_cells(line: str) -> list[str]:
    try:
        rows = list(csv.reader([line]))
    except csv.Error:
        return []
    if not rows:
        return []
    return [cell.strip() for cell in rows[0]]


def _has_contiguous_cells(row_cells: list[str], target_cells: list[str]) -> bool:
    n = len(target_cells)
    if n == 0 or len(row_cells) < n:
        return False
    for index in range(len(row_cells) - n + 1):
        if row_cells[index : index + n] == target_cells:
            return True
    return False


def marker_matches_content(marker: str, content: str) -> bool:
    """Return True if an alignedEvidence marker matches raw or pipe-table-normalized content.

    Supports exact substring matching, comma-CSV markers matching Markdown pipe
    table rows (as emitted by docreader/tablehouse ingestion), and pipe-table
    markers matching raw CSV rows or pipe rows with differing padding.
    """
    if not marker or not content:
        return False
    if marker in content:
        return True
    if "\n" in marker or "\r" in marker:
        return False

    if "," in marker:
        csv_cells = _parse_csv_cells(marker)
        if len(csv_cells) >= 2:
            for line in content.splitlines():
                if "|" not in line:
                    continue
                if _has_contiguous_cells(_parse_pipe_cells(line), csv_cells):
                    return True

    if "|" in marker:
        pipe_cells = _parse_pipe_cells(marker)
        if len(pipe_cells) >= 2:
            for line in content.splitlines():
                if "|" in line:
                    if _has_contiguous_cells(_parse_pipe_cells(line), pipe_cells):
                        return True
                if "," in line:
                    if _has_contiguous_cells(_parse_csv_cells(line), pipe_cells):
                        return True

    return False


def load_set(path: Path | str) -> dict:
    path = Path(path)
    try:
        text = path.read_text(encoding="utf-8")
    except FileNotFoundError:
        raise DatasetError(f"{path}: file not found") from None
    except UnicodeDecodeError as error:
        raise DatasetError(f"{path}: not valid UTF-8 ({error})") from None
    try:
        evaluation = json.loads(text)
    except json.JSONDecodeError as error:
        raise DatasetError(
            f"{path}: invalid JSON at line {error.lineno} column {error.colno}: {error.msg}"
        ) from None
    if not isinstance(evaluation, dict):
        raise DatasetError(f"{path}: the dataset root must be a JSON object")
    return evaluation


def validate_common(
    evaluation: dict,
    *,
    schema_version: str | None = None,
    base_dir: Path | str | None = None,
) -> list[str]:
    errors: list[str] = []
    if not isinstance(evaluation, dict):
        return ["the dataset root must be a JSON object"]

    version = evaluation.get("schemaVersion")
    if not isinstance(version, str) or not version.strip():
        errors.append("schemaVersion must be a non-empty string")
    elif schema_version and version != schema_version:
        errors.append(f"schemaVersion must be {schema_version}")

    name = evaluation.get("name")
    if not isinstance(name, str) or not name.strip():
        errors.append("name must be a non-empty string")

    notes = evaluation.get("notes")
    if notes is not None and (
        not isinstance(notes, list) or not all(isinstance(note, str) for note in notes)
    ):
        errors.append("notes must be a list of strings")

    fixtures = evaluation.get("fixtures")
    if not isinstance(fixtures, list) or not fixtures:
        errors.append("the set contains no fixtures")
        fixtures = []
    cases = evaluation.get("cases")
    if not isinstance(cases, list) or not cases:
        errors.append("the set contains no cases")
        cases = []

    filenames: set[str] = set()
    for index, fixture in enumerate(fixtures, start=1):
        label = f"fixture #{index}"
        if not isinstance(fixture, dict):
            errors.append(f"{label}: must be an object")
            continue
        filename = fixture.get("filename")
        if not isinstance(filename, str) or not filename.strip():
            errors.append(f"{label}: filename must be a non-empty string")
        else:
            if filename != filename.strip():
                errors.append(f"{filename!r}: filename has leading or trailing whitespace")
            if len(filename) > MAX_FILENAME_LENGTH:
                errors.append(f"{filename!r}: filename exceeds {MAX_FILENAME_LENGTH} characters")
            if (
                filename in {".", ".."}
                or "\x00" in filename
                or any(separator in filename for separator in ("/", "\\", ":"))
            ):
                errors.append(f"{filename!r}: filename must be a bare name without a path")
            key = filename.casefold()
            if key in filenames:
                errors.append(f"duplicate fixture filename {filename!r}")
            filenames.add(key)
        role = fixture.get("role")
        if not isinstance(role, str) or not role.strip():
            errors.append(f"{filename or label}: role must be a non-empty string")
        content = fixture.get("content")
        if not isinstance(content, str) or not content.strip():
            errors.append(f"{filename or label}: fixture content is empty")
        if "file" in fixture and fixture["file"] is not None:
            file_ref = fixture["file"]
            syntax_err = _validate_fixture_file_ref(file_ref)
            if syntax_err:
                errors.append(f"{filename or label}: {syntax_err}")
            elif base_dir is not None:
                try:
                    resolved = resolve_fixture_path(file_ref, base_dir)
                except DatasetError as exc:
                    errors.append(f"{filename or label}: {exc}")
                else:
                    if not resolved.is_file():
                        errors.append(f"{filename or label}: binary fixture file not found: {file_ref}")
                    else:
                        data = resolved.read_bytes()
                        if not data:
                            errors.append(f"{filename or label}: binary fixture file is empty: {file_ref}")
                        else:
                            magic_name = filename if isinstance(filename, str) and filename.strip() else resolved.name
                            magic_err = validate_binary_magic(magic_name, data) or validate_binary_magic(resolved.name, data)
                            if magic_err:
                                errors.append(f"{filename or label}: {magic_err}")

    case_ids: set[str] = set()
    for index, case in enumerate(cases, start=1):
        label = f"case #{index}"
        if not isinstance(case, dict):
            errors.append(f"{label}: must be an object")
            continue
        case_id = case.get("id")
        if not isinstance(case_id, str) or not case_id.strip():
            errors.append(f"{label}: id must be a non-empty string")
            continue
        if case_id in case_ids:
            errors.append(f"duplicate case id {case_id}")
        case_ids.add(case_id)
        case_type = case.get("type")
        if not isinstance(case_type, str) or not case_type.strip():
            errors.append(f"{case_id}: type must be a non-empty string")
        question = case.get("question")
        if not isinstance(question, str) or not question.strip():
            errors.append(f"{case_id}: question must be a non-empty string")

    return errors
