"""Pure SQL AST sandbox & allowlist validator for TableHouse.

This module intentionally has zero coupling to FastAPI, DuckDB connections,
PyArrow, or S3 storage. Callers pass already-parsed DuckDB JSON AST objects
(produced by `json_serialize_sql`) and optional limit overrides.
"""

from dataclasses import dataclass
import json
import math
import os
import re


def _env_int(name, default, env=None):
    source = os.environ if env is None else env
    try:
        return int(source.get(name, str(default)))
    except ValueError:
        return default


SQL_MAX_LENGTH = max(200, _env_int("TABLEHOUSE_SQL_MAX_LENGTH", 8000))
SQL_MAX_JOINS = max(0, _env_int("TABLEHOUSE_SQL_MAX_JOINS", 2))
SQL_MAX_TABLE_REFS = max(1, _env_int("TABLEHOUSE_SQL_MAX_TABLE_REFS", 2))
SQL_MAX_CTES = max(1, _env_int("TABLEHOUSE_SQL_MAX_CTES", 6))
SQL_MAX_SET_OPS = max(0, _env_int("TABLEHOUSE_SQL_MAX_SET_OPS", 4))
SQL_MAX_GROUPING_SETS = max(1, _env_int("TABLEHOUSE_SQL_MAX_GROUPING_SETS", 8))
SQL_MAX_SUBQUERIES = max(0, _env_int("TABLEHOUSE_SQL_MAX_SUBQUERIES", 1))
SQL_MAX_WINDOW_EXPRS = max(1, _env_int("TABLEHOUSE_SQL_MAX_WINDOW_EXPRS", 8))
SQL_MAX_STRING_AMP_OPS = max(1, _env_int("TABLEHOUSE_SQL_MAX_STRING_AMP_OPS", 64))
SQL_MAX_CONCAT_ARGS = max(2, _env_int("TABLEHOUSE_SQL_MAX_CONCAT_ARGS", 128))
SQL_MAX_CONCAT_REPEATS = max(1, _env_int("TABLEHOUSE_SQL_MAX_CONCAT_REPEATS", 2))
SQL_MAX_REPLACE_PATTERN_LEN = 128
SQL_MAX_REPLACE_REPLACEMENT_LEN = 16

LEADING_COMMENTS = re.compile(r"^(?:\s+|--[^\n]*(?:\n|$)|/\*.*?\*/)*", re.S)
SELECT_STATEMENT = re.compile(r"^(?i:select|with)\b")

# Strict allowlist of safe DuckDB scalar, aggregate, date, string, math, and
# operator functions permitted in user/LLM-generated SQL queries. Any function
# not in this set (including list, list_string_agg, json_group_array, array_agg,
# string_agg, group_concat, repeat, lpad, rpad, printf, format, read_*, glob,
# duckdb_*, pragma_*, etc.) is rejected fail-closed.
SQL_ALLOWED_FUNCS = frozenset({
    # Arithmetic, concatenation, and LIKE/ILIKE operator functions
    "+",
    "-",
    "*",
    "/",
    "//",
    "%",
    "||",
    "~~",
    "!~~",
    "~~*",
    "!~~*",
    "like_escape",
    "not_like_escape",
    "ilike_escape",
    "not_ilike_escape",
    # Safe scalar aggregates (no unbounded list/string concatenation aggregates)
    "count",
    "count_star",
    "sum",
    "avg",
    "mean",
    "min",
    "max",
    "median",
    "mode",
    "stddev",
    "stddev_samp",
    "stddev_pop",
    "variance",
    "var_samp",
    "var_pop",
    "quantile",
    "quantile_cont",
    "quantile_disc",
    "percentile_cont",
    "percentile_disc",
    "any_value",
    "first",
    "last",
    "arg_min",
    "arg_max",
    "min_by",
    "max_by",
    "bool_and",
    "bool_or",
    "product",
    "approx_count_distinct",
    # Math functions
    "abs",
    "round",
    "floor",
    "ceil",
    "ceiling",
    "trunc",
    "mod",
    "power",
    "pow",
    "sqrt",
    "cbrt",
    "exp",
    "ln",
    "log",
    "log10",
    "log2",
    "sign",
    "pi",
    "sin",
    "cos",
    "tan",
    "asin",
    "acos",
    "atan",
    "atan2",
    "greatest",
    "least",
    "isnan",
    "isinf",
    "isfinite",
    # Safe non-amplifying string functions
    "lower",
    "lcase",
    "upper",
    "ucase",
    "trim",
    "btrim",
    "ltrim",
    "rtrim",
    "length",
    "char_length",
    "character_length",
    "octet_length",
    "substr",
    "substring",
    "left",
    "right",
    "replace",
    "regexp_replace",
    "concat",
    "concat_ws",
    "split_part",
    "instr",
    "position",
    "strpos",
    "starts_with",
    "prefix",
    "ends_with",
    "suffix",
    "contains",
    "reverse",
    "ascii",
    "initcap",
    "nullif",
    "ifnull",
    "coalesce",
    # Date/time functions
    "date_part",
    "datepart",
    "date_trunc",
    "datetrunc",
    "date_diff",
    "datediff",
    "date_add",
    "date_sub",
    "extract",
    "year",
    "month",
    "day",
    "dayofweek",
    "dow",
    "isodow",
    "dayofyear",
    "doy",
    "week",
    "weekofyear",
    "quarter",
    "hour",
    "minute",
    "second",
    "millisecond",
    "microsecond",
    "epoch",
    "strftime",
    "strptime",
    "make_date",
    "make_timestamp",
    "last_day",
    "age",
    "to_days",
    "to_months",
    "to_years",
    "to_hours",
    "to_minutes",
    "to_seconds",
    "current_date",
    "today",
    # Window / conditional helpers
    "row_number",
    "rank",
    "dense_rank",
    "ntile",
    "lag",
    "lead",
    "first_value",
    "last_value",
    "if",
})

# Strict allowlist for DuckDB WINDOW expressions (`class == "WINDOW"`).
# Window aggregates such as STRING_AGG(...) OVER (), LIST(...) OVER (),
# ARRAY_AGG(...) OVER (), JSON_GROUP_ARRAY(...) OVER (), HISTOGRAM(...) OVER (),
# and BITSTRING_AGG(...) OVER () produce class="WINDOW" / type="WINDOW_AGGREGATE"
# AST nodes rather than class="FUNCTION", so they must be explicitly allowlisted.
SQL_ALLOWED_WINDOW_FUNCS = frozenset({
    "row_number",
    "rank",
    "dense_rank",
    "ntile",
    "lag",
    "lead",
    "first_value",
    "last_value",
    "count",
    "sum",
    "avg",
    "min",
    "max",
})

_INJECTIVE_JOIN_KEY_FUNCS = frozenset({
    "lower",
    "lcase",
    "upper",
    "ucase",
    "trim",
    "btrim",
    "ltrim",
    "rtrim",
})

_UNALIASED_SENTINEL = "__unaliased__"
_STRING_AMP_FUNCS = frozenset({"replace", "regexp_replace", "concat", "concat_ws", "||"})
_BACKREF_RE = re.compile(r"\\[0-9]")
_REGEX_META_CHARS = frozenset(r".^$*+?{}[]\|()")
_ZERO_WIDTH_ASSERTION_RE = re.compile(r"\\b|\\B|\\A|\\Z|\\z|\(\?=|\(\?!|\(\?<=|\(\?<!")
_NUMERIC_CAST_TYPES = frozenset({
    "TINYINT",
    "SMALLINT",
    "INTEGER",
    "BIGINT",
    "HUGEINT",
    "UTINYINT",
    "USMALLINT",
    "UINTEGER",
    "UBIGINT",
    "UHUGEINT",
    "FLOAT",
    "DOUBLE",
    "DECIMAL",
    "REAL",
    "NUMERIC",
})


class SQLValidationError(ValueError):
    """Raised when SQL text or a parsed DuckDB SQL AST violates sandbox rules."""

    def __init__(self, message, status=400):
        super().__init__(message)
        self.status = status
        self.message = message


@dataclass(frozen=True)
class SQLSandboxLimits:
    max_length: int = SQL_MAX_LENGTH
    max_joins: int = SQL_MAX_JOINS
    max_table_refs: int = SQL_MAX_TABLE_REFS
    max_ctes: int = SQL_MAX_CTES
    max_set_ops: int = SQL_MAX_SET_OPS
    max_grouping_sets: int = SQL_MAX_GROUPING_SETS
    max_subqueries: int = SQL_MAX_SUBQUERIES
    max_window_exprs: int = SQL_MAX_WINDOW_EXPRS
    max_string_amp_ops: int = SQL_MAX_STRING_AMP_OPS
    max_concat_args: int = SQL_MAX_CONCAT_ARGS
    max_concat_repeats: int = SQL_MAX_CONCAT_REPEATS
    max_replace_pattern_len: int = SQL_MAX_REPLACE_PATTERN_LEN
    max_replace_replacement_len: int = SQL_MAX_REPLACE_REPLACEMENT_LEN
    allowed_funcs: frozenset = SQL_ALLOWED_FUNCS
    allowed_window_funcs: frozenset = SQL_ALLOWED_WINDOW_FUNCS


def load_limits_from_env(env=None):
    return SQLSandboxLimits(
        max_length=max(200, _env_int("TABLEHOUSE_SQL_MAX_LENGTH", 8000, env=env)),
        max_joins=max(0, _env_int("TABLEHOUSE_SQL_MAX_JOINS", 2, env=env)),
        max_table_refs=max(1, _env_int("TABLEHOUSE_SQL_MAX_TABLE_REFS", 2, env=env)),
        max_ctes=max(1, _env_int("TABLEHOUSE_SQL_MAX_CTES", 6, env=env)),
        max_set_ops=max(0, _env_int("TABLEHOUSE_SQL_MAX_SET_OPS", 4, env=env)),
        max_grouping_sets=max(1, _env_int("TABLEHOUSE_SQL_MAX_GROUPING_SETS", 8, env=env)),
        max_subqueries=max(0, _env_int("TABLEHOUSE_SQL_MAX_SUBQUERIES", 1, env=env)),
        max_window_exprs=max(1, _env_int("TABLEHOUSE_SQL_MAX_WINDOW_EXPRS", 8, env=env)),
        max_string_amp_ops=max(1, _env_int("TABLEHOUSE_SQL_MAX_STRING_AMP_OPS", 64, env=env)),
        max_concat_args=max(2, _env_int("TABLEHOUSE_SQL_MAX_CONCAT_ARGS", 128, env=env)),
        max_concat_repeats=max(1, _env_int("TABLEHOUSE_SQL_MAX_CONCAT_REPEATS", 2, env=env)),
        max_replace_pattern_len=SQL_MAX_REPLACE_PATTERN_LEN,
        max_replace_replacement_len=SQL_MAX_REPLACE_REPLACEMENT_LEN,
        allowed_funcs=SQL_ALLOWED_FUNCS,
        allowed_window_funcs=SQL_ALLOWED_WINDOW_FUNCS,
    )


def _default_limits():
    return SQLSandboxLimits(
        max_length=SQL_MAX_LENGTH,
        max_joins=SQL_MAX_JOINS,
        max_table_refs=SQL_MAX_TABLE_REFS,
        max_ctes=SQL_MAX_CTES,
        max_set_ops=SQL_MAX_SET_OPS,
        max_grouping_sets=SQL_MAX_GROUPING_SETS,
        max_subqueries=SQL_MAX_SUBQUERIES,
        max_window_exprs=SQL_MAX_WINDOW_EXPRS,
        max_string_amp_ops=SQL_MAX_STRING_AMP_OPS,
        max_concat_args=SQL_MAX_CONCAT_ARGS,
        max_concat_repeats=SQL_MAX_CONCAT_REPEATS,
        max_replace_pattern_len=SQL_MAX_REPLACE_PATTERN_LEN,
        max_replace_replacement_len=SQL_MAX_REPLACE_REPLACEMENT_LEN,
        allowed_funcs=SQL_ALLOWED_FUNCS,
        allowed_window_funcs=SQL_ALLOWED_WINDOW_FUNCS,
    )


def validate_sql_text(raw, *, max_length=None):
    sql = (raw or "").strip()
    if not sql:
        raise SQLValidationError("sql is required")
    limit = SQL_MAX_LENGTH if max_length is None else max_length
    if len(sql) > limit:
        raise SQLValidationError("sql is too long")
    return sql


def validate_select_leading_keyword(sql):
    if not SELECT_STATEMENT.match(LEADING_COMMENTS.sub("", sql or "")):
        raise SQLValidationError("only SELECT statements are allowed")


def _is_allowed_function(name, allowed_funcs=None):
    funcs = SQL_ALLOWED_FUNCS if allowed_funcs is None else allowed_funcs
    return name in funcs


def _extract_column_ref(expr):
    """Extract normalized column_names tuple if expr is a column reference
    (optionally wrapped in a non-TRY, non-BOOLEAN cast or injective 1-arg
    case-folding/trim function)."""
    if not isinstance(expr, dict):
        return None
    expr_type = expr.get("type")
    if expr_type == "COLUMN_REF":
        names = expr.get("column_names")
        if isinstance(names, list) and names:
            return tuple(str(part).strip().lower() for part in names)
        return None
    if expr_type == "OPERATOR_CAST":
        if expr.get("try_cast"):
            return None
        cast_type = expr.get("cast_type")
        type_id = str(cast_type.get("id") or "").strip().upper() if isinstance(cast_type, dict) else ""
        if type_id in ("BOOLEAN", "BOOL"):
            return None
        return _extract_column_ref(expr.get("child"))
    if expr_type == "FUNCTION" and expr.get("class") == "FUNCTION":
        fn_name = str(expr.get("function_name") or "").strip().lower()
        children = expr.get("children")
        if fn_name in _INJECTIVE_JOIN_KEY_FUNCS and isinstance(children, list) and len(children) == 1:
            return _extract_column_ref(children[0])
    return None


def _is_constant_expr(expr):
    if not isinstance(expr, dict):
        return True
    expr_type = expr.get("type")
    if expr_type in ("VALUE_CONSTANT", "VALUE_NULL"):
        return True
    if expr_type == "OPERATOR_CAST":
        return _is_constant_expr(expr.get("child"))
    return False


def _collect_table_names(node, out):
    if isinstance(node, list):
        for item in node:
            _collect_table_names(item, out)
        return
    if not isinstance(node, dict):
        return
    if node.get("type") == "BASE_TABLE":
        name = str(node.get("table_name") or "").strip().lower()
        if name:
            out.add(name)
    for key, value in node.items():
        if key != "cte_map":
            _collect_table_names(value, out)


def _has_zero_width_assertion(pattern):
    if _ZERO_WIDTH_ASSERTION_RE.search(pattern):
        return True
    in_class = False
    escaped = False
    for ch in pattern:
        if escaped:
            escaped = False
            continue
        if ch == "\\":
            escaped = True
            continue
        if ch == "[" and not in_class:
            in_class = True
            continue
        if ch == "]" and in_class:
            in_class = False
            continue
        if not in_class and ch in ("^", "$"):
            return True
    return False


def _extract_const_string(expr):
    if not isinstance(expr, dict):
        return None
    if expr.get("type") == "VALUE_CONSTANT":
        val_obj = expr.get("value")
        if isinstance(val_obj, dict) and not val_obj.get("is_null"):
            val = val_obj.get("value")
            if isinstance(val, str):
                return val
    if expr.get("type") == "OPERATOR_CAST":
        return _extract_const_string(expr.get("child"))
    return None


def _derived_source_key(node):
    return f"__derived:{id(node)}"


def _collect_table_aliases(node, out):
    """Map effective FROM scope identifier -> underlying table/CTE/derived key.

    In SQL, aliasing `FROM t AS b` shadows `t` within that scope; registering
    only the effective alias prevents correlated subquery checks from being
    fooled by outer references to `t`.
    """
    if isinstance(node, list):
        for item in node:
            _collect_table_aliases(item, out)
        return
    if not isinstance(node, dict):
        return
    ntype = node.get("type")
    if ntype == "BASE_TABLE":
        tname = str(node.get("table_name") or "").strip().lower()
        alias = str(node.get("alias") or "").strip().lower()
        if alias:
            out[alias] = tname
        elif tname:
            out[tname] = tname
        return
    if ntype == "JOIN":
        _collect_table_aliases(node.get("left"), out)
        _collect_table_aliases(node.get("right"), out)
        return
    if ntype == "SUBQUERY":
        alias = str(node.get("alias") or "").strip().lower()
        dkey = _derived_source_key(node)
        if alias:
            out[alias] = dkey
        else:
            out[dkey] = dkey
        return


def _collect_column_refs(node, out):
    if isinstance(node, list):
        for item in node:
            _collect_column_refs(item, out)
        return
    if not isinstance(node, dict):
        return
    if node.get("type") == "COLUMN_REF":
        names = node.get("column_names")
        if isinstance(names, list) and names:
            out.append(tuple(str(p).strip().lower() for p in names))
        return
    for key, val in node.items():
        if key in ("cte_map", "subquery"):
            continue
        _collect_column_refs(val, out)


def _src_col_is_tainted(src, col, taint_map, known_clean_cols=None):
    taint_set = taint_map.get(src, ())
    if col in taint_set:
        return True
    if _UNALIASED_SENTINEL in taint_set:
        clean = (known_clean_cols or {}).get(src)
        if clean is None or col not in clean:
            return True
    return False


def _expr_references_col_set(expr, alias_map, cte_col_map, known_clean_cols=None):
    refs = []
    _collect_column_refs(expr, refs)
    for parts in refs:
        if len(parts) >= 2:
            src = alias_map.get(parts[0], parts[0])
            if _src_col_is_tainted(src, parts[-1], cte_col_map, known_clean_cols):
                return True
        elif len(parts) == 1:
            col = parts[0]
            for src in set(alias_map.values()):
                if _src_col_is_tainted(src, col, cte_col_map, known_clean_cols):
                    return True
    return False


def _is_literal_null(expr):
    if not isinstance(expr, dict):
        return False
    etype = expr.get("type")
    if etype == "VALUE_NULL":
        return True
    if etype == "VALUE_CONSTANT":
        val_obj = expr.get("value")
        return isinstance(val_obj, dict) and bool(val_obj.get("is_null"))
    if etype == "OPERATOR_CAST":
        return _is_literal_null(expr.get("child"))
    return False


def _expr_has_real_column(expr, alias_map, const_cte_cols, known_cols_map=None):
    """Strict allowlist of value-preserving column derivations eligible for JOIN
    keys. Any computed expression outside this allowlist (CASE, if, nullif,
    arithmetic, TRY_CAST, regexp_replace, split_part, instr, least, substr,
    aggregates, partitioned windows, etc.) is conservatively marked non-joinable
    to prevent forged constant/low-cardinality N*N join bombs."""
    if not isinstance(expr, dict):
        return False
    etype = expr.get("type")
    eclass = expr.get("class")

    if etype == "COLUMN_REF":
        names = expr.get("column_names")
        if not isinstance(names, list) or not names:
            return False
        parts = tuple(str(p).strip().lower() for p in names)
        if len(parts) >= 2:
            src = alias_map.get(parts[0], parts[0])
            return not _src_col_is_tainted(src, parts[-1], const_cte_cols, known_cols_map)
        col = parts[0]
        sources = set(alias_map.values()) or {"t"}
        candidates = []
        for src in sources:
            taint_set = const_cte_cols.get(src, ())
            known = (known_cols_map or {}).get(src)
            if known is not None and _UNALIASED_SENTINEL not in taint_set and col not in known:
                continue
            candidates.append(src)
        if not candidates:
            candidates = list(sources)
        return any(not _src_col_is_tainted(src, col, const_cte_cols, known_cols_map) for src in candidates)

    if etype == "OPERATOR_CAST" or eclass == "CAST":
        if expr.get("try_cast"):
            return False
        cast_type = expr.get("cast_type")
        type_id = str(cast_type.get("id") or "").strip().upper() if isinstance(cast_type, dict) else ""
        if type_id in ("BOOLEAN", "BOOL"):
            return False
        return _expr_has_real_column(expr.get("child"), alias_map, const_cte_cols, known_cols_map)

    if etype == "OPERATOR_COALESCE":
        for child in expr.get("children") or []:
            if _is_literal_null(child):
                continue
            return _expr_has_real_column(child, alias_map, const_cte_cols, known_cols_map)
        return False

    if etype == "FUNCTION" and eclass == "FUNCTION":
        fn = str(expr.get("function_name") or "").strip().lower()
        children = expr.get("children") or []
        if fn in ("coalesce", "ifnull"):
            for child in children:
                if _is_literal_null(child):
                    continue
                return _expr_has_real_column(child, alias_map, const_cte_cols, known_cols_map)
            return False
        if fn in _INJECTIVE_JOIN_KEY_FUNCS and len(children) == 1:
            return _expr_has_real_column(children[0], alias_map, const_cte_cols, known_cols_map)
        return False

    if etype == "WINDOW_ROW_NUMBER":
        return not (expr.get("partitions") or [])

    return False


def _extract_const_number(expr):
    if not isinstance(expr, dict):
        return None
    etype = expr.get("type")
    if etype == "VALUE_CONSTANT":
        val = expr.get("value")
        if isinstance(val, dict) and not val.get("is_null"):
            inner = val.get("value")
            if isinstance(inner, (int, float)) and not isinstance(inner, bool):
                return inner
        return None
    if etype == "OPERATOR_CAST":
        inner_num = _extract_const_number(expr.get("child"))
        if inner_num is not None:
            return inner_num
        cast_type = expr.get("cast_type")
        type_id = str(cast_type.get("id") or "").strip().upper() if isinstance(cast_type, dict) else ""
        if type_id in _NUMERIC_CAST_TYPES:
            inner_str = _extract_const_string(expr.get("child"))
            if inner_str is not None:
                try:
                    parsed = float(inner_str.strip())
                    if math.isfinite(parsed):
                        return int(parsed) if parsed.is_integer() else parsed
                except ValueError:
                    return None
        return None
    if etype == "FUNCTION" and expr.get("class") == "FUNCTION":
        fn = str(expr.get("function_name") or "").strip().lower()
        children = expr.get("children") or []
        if fn == "-" and len(children) == 1:
            inner_num = _extract_const_number(children[0])
            return -inner_num if inner_num is not None else None
        if fn == "+" and len(children) == 1:
            return _extract_const_number(children[0])
    return None


def _expr_uses_string_amp(expr):
    if isinstance(expr, list):
        return any(_expr_uses_string_amp(i) for i in expr)
    if not isinstance(expr, dict):
        return False
    if expr.get("type") == "FUNCTION" and expr.get("class") == "FUNCTION":
        if str(expr.get("function_name") or "").strip().lower() in _STRING_AMP_FUNCS:
            return True
    return any(_expr_uses_string_amp(v) for k, v in expr.items() if k != "cte_map")


def _analyze_query_projections(
    query_node,
    explicit_aliases,
    const_cte_cols,
    amp_cte_cols,
    known_cols_map=None,
    known_clean_cols=None,
):
    """Identify constant-projected columns (which can forge N*N equi-joins),
    string-amplified columns (which can be chained across CTEs/derived tables),
    the complete projected column set (or None if STAR/unaliased expands unknown cols),
    and the explicitly named column set (for unaliased sentinel taint checks)."""
    const_cols = set()
    amp_cols = set()
    known_cols = set()
    named_cols = set()
    has_unknown_star = False
    known_cols_map = known_cols_map or {}
    if known_clean_cols is None:
        known_clean_cols = {k: v for k, v in known_cols_map.items() if v is not None}
    explicit_aliases = [str(a).strip().lower() for a in (explicit_aliases or []) if str(a).strip()]

    def _inspect_select(sel_node, pos_aliases, force_positional=False):
        nonlocal has_unknown_star
        if not isinstance(sel_node, dict):
            return [], False
        stype = sel_node.get("type")
        if stype == "SET_OPERATION_NODE":
            setop_type = str(sel_node.get("setop_type") or "").strip().upper()
            left_names, left_had_star = _inspect_select(sel_node.get("left"), pos_aliases, force_positional)
            if setop_type == "UNION_BY_NAME":
                _inspect_select(sel_node.get("right"), (), False)
            elif left_had_star:
                before_const = set(const_cols)
                before_amp = set(amp_cols)
                _inspect_select(sel_node.get("right"), (), False)
                if const_cols - before_const:
                    const_cols.update(known_cols)
                    const_cols.update(named_cols)
                    const_cols.add(_UNALIASED_SENTINEL)
                if amp_cols - before_amp:
                    amp_cols.update(known_cols)
                    amp_cols.update(named_cols)
                    amp_cols.add(_UNALIASED_SENTINEL)
            else:
                right_aliases = [
                    pos_aliases[i] if i < len(pos_aliases) and pos_aliases[i] else n
                    for i, n in enumerate(left_names)
                ]
                before_const = set(const_cols)
                before_amp = set(amp_cols)
                _, right_had_star = _inspect_select(sel_node.get("right"), right_aliases, True)
                if right_had_star:
                    if const_cols - before_const:
                        const_cols.update(n for n in left_names if n)
                        const_cols.add(_UNALIASED_SENTINEL)
                    if amp_cols - before_amp:
                        amp_cols.update(n for n in left_names if n)
                        amp_cols.add(_UNALIASED_SENTINEL)
            return left_names, left_had_star
        if stype != "SELECT_NODE":
            return [], False
        alias_map = {}
        _collect_table_aliases(sel_node.get("from_table"), alias_map)
        select_list = sel_node.get("select_list") or []
        saw_star = False
        positional_names = []
        for idx, item in enumerate(select_list):
            if not isinstance(item, dict):
                continue
            if item.get("type") == "STAR":
                if item.get("columns") or item.get("expr") is not None or item.get("rename_list"):
                    raise SQLValidationError("dynamic COLUMNS() or RENAME star expressions are not allowed")
                saw_star = True
                exclude_list = {
                    str(e).strip().lower() for e in (item.get("exclude_list") or []) if str(e).strip()
                }
                rel = str(item.get("relation_name") or "").strip().lower()
                if rel:
                    sources = [alias_map.get(rel, rel)]
                else:
                    sources = list(set(alias_map.values()))
                if sources and all(known_cols_map.get(src) is not None for src in sources):
                    for src in sources:
                        expanded = set(known_cols_map[src]) - exclude_list
                        known_cols.update(expanded)
                        named_cols.update(expanded)
                else:
                    has_unknown_star = True
                    for src in sources:
                        clean_src = known_clean_cols.get(src)
                        if clean_src:
                            named_cols.update(set(clean_src) - exclude_list)
                for src in sources:
                    const_cols.update(c for c in const_cte_cols.get(src, ()) if c not in exclude_list)
                    amp_cols.update(c for c in amp_cte_cols.get(src, ()) if c not in exclude_list)
                for rep in item.get("replace_list") or []:
                    if not isinstance(rep, dict):
                        continue
                    rcol = str(rep.get("key") or "").strip().lower()
                    rexpr = rep.get("value")
                    if not rcol:
                        continue
                    if not _expr_has_real_column(rexpr, alias_map, const_cte_cols, known_clean_cols):
                        const_cols.add(rcol)
                    if _expr_uses_string_amp(rexpr) or _expr_references_col_set(
                        rexpr, alias_map, amp_cte_cols, known_clean_cols
                    ):
                        amp_cols.add(rcol)
                continue
            col_name = ""
            if not saw_star and idx < len(pos_aliases) and pos_aliases[idx]:
                col_name = pos_aliases[idx]
            elif not force_positional:
                col_name = str(item.get("alias") or "").strip().lower()
                if not col_name and item.get("type") == "COLUMN_REF":
                    names = item.get("column_names") or []
                    if names:
                        col_name = str(names[-1]).strip().lower()
            positional_names.append(col_name)
            is_const = not _expr_has_real_column(item, alias_map, const_cte_cols, known_clean_cols)
            is_amp = _expr_uses_string_amp(item) or _expr_references_col_set(
                item, alias_map, amp_cte_cols, known_clean_cols
            )
            if not col_name:
                has_unknown_star = True
                if is_const:
                    const_cols.add(_UNALIASED_SENTINEL)
                if is_amp:
                    amp_cols.add(_UNALIASED_SENTINEL)
                continue
            known_cols.add(col_name)
            named_cols.add(col_name)
            if is_const:
                const_cols.add(col_name)
            if is_amp:
                amp_cols.add(col_name)
        return positional_names, saw_star

    _inspect_select(query_node, explicit_aliases, False)
    return const_cols, amp_cols, (None if has_unknown_star else known_cols), named_cols


def _analyze_cte_projections(cte_value, const_cte_cols, amp_cte_cols, known_cols_map=None, known_clean_cols=None):
    if not isinstance(cte_value, dict):
        return set(), set(), None, set()
    query_node = (cte_value.get("query") or {}).get("node")
    return _analyze_query_projections(
        query_node,
        cte_value.get("aliases"),
        const_cte_cols,
        amp_cte_cols,
        known_cols_map=known_cols_map,
        known_clean_cols=known_clean_cols,
    )


def _col_is_const_projected(col_tuple, join_alias_map, const_cte_cols, known_clean_cols=None):
    if not col_tuple or not const_cte_cols:
        return False
    if len(col_tuple) >= 2:
        src = join_alias_map.get(col_tuple[0], col_tuple[0])
        return _src_col_is_tainted(src, col_tuple[-1], const_cte_cols, known_clean_cols)
    col = col_tuple[0]
    return any(_src_col_is_tainted(src, col, const_cte_cols, known_clean_cols) for src in set(join_alias_map.values()))


def _validate_join_predicate(
    condition,
    left_aliases=None,
    right_aliases=None,
    const_cte_cols=None,
    known_clean_cols=None,
):
    """Enforce strict conjunctive cross-side table-qualified column-equality join
    predicates to block tautological/cartesian joins (ON 1=1, ON TRUE, ON a.x=a.x,
    same-side multi-join predicates, unqualified joins, OR 1=1, or constant-key
    CTE/derived-table joins)."""
    if not isinstance(condition, dict):
        raise SQLValidationError("JOIN requires an explicit column-equality ON condition")
    left_aliases = left_aliases or {}
    right_aliases = right_aliases or {}
    join_alias_map = {**left_aliases, **right_aliases}
    const_cte_cols = const_cte_cols or {}

    branches = []

    def _flatten_and(expr):
        if not isinstance(expr, dict):
            raise SQLValidationError("invalid JOIN condition")
        expr_type = expr.get("type")
        if expr_type == "CONJUNCTION_AND":
            for child in expr.get("children") or []:
                _flatten_and(child)
            return
        if expr_type == "CONJUNCTION_OR":
            raise SQLValidationError("OR predicates are not allowed in JOIN ON conditions")
        branches.append(expr)

    _flatten_and(condition)
    if not branches:
        raise SQLValidationError("JOIN requires an explicit column-equality ON condition")

    has_equi_join = False
    for branch in branches:
        if _is_constant_expr(branch):
            raise SQLValidationError("tautological JOIN condition is not allowed")
        btype = branch.get("type")
        if btype == "COMPARE_NOT_DISTINCT_FROM":
            raise SQLValidationError("IS NOT DISTINCT FROM is not allowed in JOIN ON conditions")
        if btype == "COMPARE_EQUAL":
            left = branch.get("left")
            right = branch.get("right")
            if _is_constant_expr(left) and _is_constant_expr(right):
                raise SQLValidationError("tautological JOIN condition is not allowed")
            left_col = _extract_column_ref(left)
            right_col = _extract_column_ref(right)
            if left_col is not None and right_col is not None:
                if left_col == right_col:
                    raise SQLValidationError("self-equal JOIN condition is not allowed")
                if len(left_col) < 2 or len(right_col) < 2:
                    raise SQLValidationError("JOIN condition must use table-qualified columns from both sides")
                lhs_alias, rhs_alias = left_col[0], right_col[0]
                if lhs_alias == rhs_alias:
                    raise SQLValidationError("JOIN condition must equate columns from both sides")
                cross_side = (lhs_alias in left_aliases and rhs_alias in right_aliases) or (
                    lhs_alias in right_aliases and rhs_alias in left_aliases
                )
                if not cross_side:
                    raise SQLValidationError("JOIN condition must equate columns from both sides")
                if _col_is_const_projected(
                    left_col, join_alias_map, const_cte_cols, known_clean_cols
                ) or _col_is_const_projected(right_col, join_alias_map, const_cte_cols, known_clean_cols):
                    raise SQLValidationError("JOIN on constant-projected CTE column is not allowed")
                has_equi_join = True
    if not has_equi_join:
        raise SQLValidationError("JOIN requires a column-equality predicate (e.g. ON a.col = b.col)")


def _flatten_pipe_concat(expr):
    if (
        isinstance(expr, dict)
        and expr.get("type") == "FUNCTION"
        and expr.get("class") == "FUNCTION"
        and str(expr.get("function_name") or "").strip().lower() == "||"
    ):
        out = []
        for child in expr.get("children") or []:
            out.extend(_flatten_pipe_concat(child))
        return out
    return [expr]


def _strip_ast_locations(obj):
    if isinstance(obj, list):
        return [_strip_ast_locations(item) for item in obj]
    if isinstance(obj, dict):
        return {k: _strip_ast_locations(v) for k, v in obj.items() if k not in ("query_location", "alias")}
    return obj


def _expr_fingerprint(expr):
    if not isinstance(expr, dict):
        return None
    if expr.get("type") == "VALUE_CONSTANT":
        return None
    return json.dumps(_strip_ast_locations(expr), sort_keys=True, separators=(",", ":"))


def _validate_string_amp_function(
    fn_name,
    node,
    children,
    scope_alias_map,
    state,
    amp_depth,
    amp_cte_cols,
    known_clean_cols=None,
    *,
    limits=None,
):
    cfg = _default_limits() if limits is None else limits
    state["str_amp_ops"] += 1
    if state["str_amp_ops"] > cfg.max_string_amp_ops:
        raise SQLValidationError(f"at most {cfg.max_string_amp_ops} string composition/replacement calls are allowed")
    max_depth = 2 if fn_name == "regexp_replace" else 1
    if amp_depth > max_depth:
        raise SQLValidationError("nested string amplification is too deep")
    for child in children:
        if _expr_references_col_set(child, scope_alias_map, amp_cte_cols, known_clean_cols):
            raise SQLValidationError("chained string amplification across CTEs is not allowed")
    if fn_name in ("concat", "concat_ws", "||"):
        args = _flatten_pipe_concat(node) if fn_name == "||" else children
        sep_to_count = None
        if fn_name == "concat_ws":
            if not args:
                raise SQLValidationError("concat_ws requires a separator argument")
            sep = args[0]
            arg_list = args[1:]
            sep_str = _extract_const_string(sep)
            if sep_str is not None:
                if len(sep_str) > cfg.max_replace_replacement_len:
                    raise SQLValidationError(
                        f"concat_ws separator exceeds {cfg.max_replace_replacement_len} characters",
                    )
            else:
                if (
                    _expr_uses_string_amp(sep)
                    or _expr_references_col_set(sep, scope_alias_map, amp_cte_cols, known_clean_cols)
                    or len(arg_list) > cfg.max_concat_repeats + 1
                ):
                    raise SQLValidationError("amplified non-constant concat_ws separator is not allowed")
                sep_to_count = sep
        else:
            arg_list = args
        if len(arg_list) > cfg.max_concat_args:
            raise SQLValidationError(f"at most {cfg.max_concat_args} arguments are allowed in {fn_name}")
        # Allow legitimate wide concat_ws(' ', c1, c2, ..., cN) over distinct
        # columns (Go TableQA keyword search) while blocking exponential
        # self-concatenation bombs like concat(x, x, x, x), wrapper bypasses
        # like concat(x, lower(x), upper(x), trim(x)), and separator reuse
        # bombs like concat_ws(a, a, a).
        seen_counts = {}
        col_counts = {}

        def _account_expr(expr_node, weight=1):
            fp = _expr_fingerprint(expr_node)
            if fp is not None:
                seen_counts[fp] = seen_counts.get(fp, 0) + weight
                if seen_counts[fp] > cfg.max_concat_repeats:
                    raise SQLValidationError(f"repeated arguments in {fn_name} are not allowed")
            arg_refs = []
            _collect_column_refs(expr_node, arg_refs)
            for ref in arg_refs:
                col_key = ref[-1]
                col_counts[col_key] = col_counts.get(col_key, 0) + weight
                if col_counts[col_key] > cfg.max_concat_repeats:
                    raise SQLValidationError(f"repeated column references in {fn_name} are not allowed")

        if sep_to_count is not None:
            sep_weight = max(1, len(arg_list) - 1)
            _account_expr(sep_to_count, weight=sep_weight)
        for arg in arg_list:
            _account_expr(arg, weight=1)
    elif fn_name in ("replace", "regexp_replace"):
        if len(children) < 3:
            raise SQLValidationError(f"{fn_name} requires pattern and replacement literals")
        pattern = _extract_const_string(children[1])
        replacement = _extract_const_string(children[2])
        if pattern is None or replacement is None:
            raise SQLValidationError(f"{fn_name} requires constant string pattern and replacement")
        if len(pattern) > cfg.max_replace_pattern_len:
            raise SQLValidationError(f"{fn_name} pattern exceeds {cfg.max_replace_pattern_len} characters")
        if len(replacement) > cfg.max_replace_replacement_len:
            raise SQLValidationError(f"{fn_name} replacement exceeds {cfg.max_replace_replacement_len} characters")
        if pattern == "" and replacement != "":
            raise SQLValidationError(f"expanding {fn_name}() with empty pattern is not allowed")
        if len(replacement) > max(len(pattern), 1):
            raise SQLValidationError(f"expanding {fn_name}() is not allowed")
        if fn_name == "regexp_replace":
            if len(children) > 4:
                raise SQLValidationError("regexp_replace accepts at most 4 arguments")
            flags = None
            if len(children) >= 4:
                flags = _extract_const_string(children[3])
                if flags is None:
                    raise SQLValidationError("regexp_replace flags must be a constant string")
            if r"\g<" in replacement:
                raise SQLValidationError("amplifying regexp_replace backreferences are not allowed")
            backref_count = len(_BACKREF_RE.findall(replacement))
            if backref_count > 1:
                raise SQLValidationError("amplifying regexp_replace backreferences are not allowed")
            is_global = bool(flags and "g" in flags)
            if is_global and replacement != "":
                if backref_count > 0:
                    raise SQLValidationError("global regexp_replace with backreferences is not allowed")
                if _has_zero_width_assertion(pattern):
                    raise SQLValidationError("global regexp_replace with zero-width assertion is not allowed")
                try:
                    compiled = re.compile(pattern)
                except re.error as err:
                    raise SQLValidationError(f"invalid regexp_replace pattern: {str(err)[:120]}") from err
                if compiled.search("") is not None:
                    raise SQLValidationError("global regexp_replace with zero-width pattern is not allowed")
                has_meta = any(ch in _REGEX_META_CHARS for ch in pattern)
                min_match_len = 1 if has_meta else len(pattern)
                if len(replacement) > min_match_len:
                    raise SQLValidationError("expanding global regexp_replace() is not allowed")


def _validate_subquery_correlation(sub_node, outer_scope_aliases, known_cols_map):
    """Reject correlated subqueries (O(N^2) nested-loop DoS) per SELECT branch
    and recursively inside any nested CTEs or derived tables, failing closed on
    unqualified column refs when subquery source schemas are incomplete."""
    if not isinstance(sub_node, dict):
        return
    local_known = dict(known_cols_map)
    cte_map = sub_node.get("cte_map")
    if isinstance(cte_map, dict) and isinstance(cte_map.get("map"), list):
        for entry in cte_map["map"]:
            if not isinstance(entry, dict):
                continue
            cte_val = entry.get("value")
            cte_qnode = (cte_val.get("query") or {}).get("node") if isinstance(cte_val, dict) else None
            _validate_subquery_correlation(cte_qnode, outer_scope_aliases, local_known)
            cname = str(entry.get("key") or "").strip().lower()
            if cname:
                _, _, k_cols, _ = _analyze_cte_projections(cte_val, {}, {}, known_cols_map=local_known)
                local_known[cname] = k_cols
    stype = sub_node.get("type")
    if stype == "SET_OPERATION_NODE":
        _validate_subquery_correlation(sub_node.get("left"), outer_scope_aliases, local_known)
        _validate_subquery_correlation(sub_node.get("right"), outer_scope_aliases, local_known)
        return
    if stype != "SELECT_NODE":
        return

    def _populate_derived_known(ref):
        if isinstance(ref, list):
            for it in ref:
                _populate_derived_known(it)
            return
        if not isinstance(ref, dict):
            return
        rtype = ref.get("type")
        if rtype == "JOIN":
            _populate_derived_known(ref.get("left"))
            _populate_derived_known(ref.get("right"))
            return
        if rtype == "SUBQUERY" and ref.get("class") != "SUBQUERY":
            inner_node = (ref.get("subquery") or {}).get("node") if isinstance(ref.get("subquery"), dict) else None
            _validate_subquery_correlation(inner_node, outer_scope_aliases, local_known)
            dkey = _derived_source_key(ref)
            if dkey not in local_known:
                if isinstance(inner_node, dict):
                    _populate_derived_known(inner_node.get("from_table"))
                _, _, k_cols, _ = _analyze_query_projections(
                    inner_node, ref.get("column_name_alias"), {}, {}, known_cols_map=local_known
                )
                local_known[dkey] = k_cols

    _populate_derived_known(sub_node.get("from_table"))
    sub_aliases = {}
    _collect_table_aliases(sub_node.get("from_table"), sub_aliases)
    outer_only = set(outer_scope_aliases.keys()) - set(sub_aliases.keys())
    sources = list(set(sub_aliases.values()))
    all_sources_have_known_schema = bool(sources) and all(local_known.get(src) is not None for src in sources)
    union_known_cols = set()
    if all_sources_have_known_schema:
        for src in sources:
            union_known_cols.update(local_known[src])
    select_aliases = {
        str(item.get("alias") or "").strip().lower()
        for item in (sub_node.get("select_list") or [])
        if isinstance(item, dict) and str(item.get("alias") or "").strip()
    }
    post_select_keys = {"group_expressions", "group_sets", "having", "qualify", "modifiers"}
    for key, val in sub_node.items():
        if key in ("cte_map", "subquery"):
            continue
        refs = []
        _collect_column_refs(val, refs)
        allowed_unqualified = (union_known_cols | select_aliases) if key in post_select_keys else union_known_cols
        for parts in refs:
            if len(parts) >= 2:
                if parts[0] in outer_only or not sub_aliases or parts[0] not in sub_aliases:
                    raise SQLValidationError("correlated subqueries are not allowed")
            elif len(parts) == 1:
                if outer_scope_aliases:
                    if not sub_aliases:
                        raise SQLValidationError("correlated subqueries are not allowed")
                    if not all_sources_have_known_schema:
                        if key not in post_select_keys or parts[0] not in select_aliases:
                            raise SQLValidationError("correlated subqueries are not allowed")
                    elif parts[0] not in allowed_unqualified:
                        raise SQLValidationError("correlated subqueries are not allowed")


def _collect_join_sources(node, out):
    if isinstance(node, list):
        for item in node:
            _collect_join_sources(item, out)
        return
    if not isinstance(node, dict):
        return
    ntype = node.get("type")
    if ntype == "BASE_TABLE":
        tname = str(node.get("table_name") or "").strip().lower()
        if tname:
            out.add(tname)
        return
    if ntype == "SUBQUERY" and node.get("class") != "SUBQUERY":
        out.add(_derived_source_key(node))
        return
    if ntype == "JOIN":
        _collect_join_sources(node.get("left"), out)
        _collect_join_sources(node.get("right"), out)
        return


def _validate_ast_node(
    node,
    active_ctes,
    depth=0,
    state=None,
    scope_aliases=None,
    in_select_list=False,
    amp_depth=0,
    parent_fn_name="",
    const_cte_cols=None,
    amp_cte_cols=None,
    known_cols_map=None,
    joined_ctes=None,
    known_clean_cols=None,
    allow_cte_map=True,
    *,
    limits=None,
):
    cfg = _default_limits() if limits is None else limits
    if state is None:
        state = {
            "joins": 0,
            "ctes": 0,
            "derived_tables": 0,
            "set_ops": 0,
            "subqueries": 0,
            "str_amp_ops": 0,
            "window_exprs": 0,
            "table_refs": {},
        }
    if scope_aliases is None:
        scope_aliases = {}
    if const_cte_cols is None:
        const_cte_cols = {}
    if amp_cte_cols is None:
        amp_cte_cols = {}
    if known_cols_map is None:
        known_cols_map = {}
    if joined_ctes is None:
        joined_ctes = set()
    if known_clean_cols is None:
        known_clean_cols = {k: set(v) for k, v in known_cols_map.items() if v is not None}
    if depth > 128:
        raise SQLValidationError("sql nesting is too deep")
    if isinstance(node, list):
        for item in node:
            _validate_ast_node(
                item,
                active_ctes,
                depth + 1,
                state,
                scope_aliases,
                in_select_list,
                amp_depth,
                parent_fn_name,
                const_cte_cols,
                amp_cte_cols,
                known_cols_map,
                joined_ctes,
                known_clean_cols,
                False,
                limits=cfg,
            )
        return
    if not isinstance(node, dict):
        return

    next_ctes = active_ctes
    next_const_cols = const_cte_cols
    next_amp_cols = amp_cte_cols
    next_known_cols = known_cols_map
    next_joined = joined_ctes
    next_clean_cols = known_clean_cols

    cte_map = node.get("cte_map")
    if isinstance(cte_map, dict) and isinstance(cte_map.get("map"), list) and cte_map["map"]:
        if not allow_cte_map:
            raise SQLValidationError("nested WITH clauses are not allowed")
        local_ctes = set(active_ctes)
        next_const_cols = dict(const_cte_cols)
        next_amp_cols = dict(amp_cte_cols)
        next_known_cols = dict(known_cols_map)
        next_joined = set(joined_ctes)
        next_clean_cols = dict(known_clean_cols)
        for entry in cte_map["map"]:
            if not isinstance(entry, dict):
                continue
            state["ctes"] += 1
            if state["ctes"] > cfg.max_ctes:
                raise SQLValidationError(f"at most {cfg.max_ctes} CTEs are allowed")
            cte_name = str(entry.get("key") or "").strip().lower()
            if cte_name == "__sheet":
                raise SQLValidationError("disallowed table reference: __sheet")
            joins_before = state["joins"]
            cte_value = entry.get("value")
            _validate_ast_node(
                cte_value,
                frozenset(local_ctes),
                depth + 1,
                state,
                {},
                False,
                0,
                "",
                next_const_cols,
                next_amp_cols,
                next_known_cols,
                next_joined,
                next_clean_cols,
                False,
                limits=cfg,
            )
            if cte_name:
                referenced = set()
                _collect_table_names(cte_value, referenced)
                if state["joins"] > joins_before or (referenced & next_joined):
                    next_joined.add(cte_name)
                c_cols, a_cols, k_cols, n_cols = _analyze_cte_projections(
                    cte_value,
                    next_const_cols,
                    next_amp_cols,
                    known_cols_map=next_known_cols,
                    known_clean_cols=next_clean_cols,
                )
                if c_cols:
                    next_const_cols[cte_name] = c_cols
                if a_cols:
                    next_amp_cols[cte_name] = a_cols
                next_known_cols[cte_name] = k_cols
                next_clean_cols[cte_name] = n_cols
                local_ctes.add(cte_name)
        next_ctes = frozenset(local_ctes)

    node_type = node.get("type")
    next_scope_aliases = scope_aliases
    next_amp_depth = amp_depth
    next_parent_fn = ""

    if node_type == "SELECT_NODE":
        group_sets = node.get("group_sets")
        if isinstance(group_sets, list) and len(group_sets) > cfg.max_grouping_sets:
            raise SQLValidationError(f"at most {cfg.max_grouping_sets} grouping sets are allowed")
        # Analyze any derived tables in FROM before validating JOIN/SELECT so
        # constant-key joins, chained string amplification, and chained joins
        # through derived tables are caught identically to CTEs.
        next_const_cols = dict(next_const_cols)
        next_amp_cols = dict(next_amp_cols)
        next_known_cols = dict(next_known_cols)
        next_joined = set(next_joined)
        next_clean_cols = dict(next_clean_cols)

        def _register_derived_tables(ref):
            if isinstance(ref, list):
                for item in ref:
                    _register_derived_tables(item)
                return
            if not isinstance(ref, dict):
                return
            rtype = ref.get("type")
            if rtype == "JOIN":
                _register_derived_tables(ref.get("left"))
                _register_derived_tables(ref.get("right"))
                return
            if rtype == "SUBQUERY" and ref.get("class") != "SUBQUERY":
                if ref.get("is_lateral") or ref.get("lateral"):
                    raise SQLValidationError("LATERAL subqueries are not allowed")
                state["derived_tables"] += 1
                if state["derived_tables"] > cfg.max_ctes:
                    raise SQLValidationError(f"at most {cfg.max_ctes} derived tables are allowed")
                joins_before = state["joins"]
                sub_query = ref.get("subquery")
                _validate_ast_node(
                    sub_query,
                    next_ctes,
                    depth + 1,
                    state,
                    {},
                    False,
                    0,
                    "",
                    next_const_cols,
                    next_amp_cols,
                    next_known_cols,
                    next_joined,
                    next_clean_cols,
                    False,
                    limits=cfg,
                )
                dkey = _derived_source_key(ref)
                sub_node = (sub_query or {}).get("node") if isinstance(sub_query, dict) else None
                referenced = set()
                _collect_table_names(sub_query, referenced)
                if state["joins"] > joins_before or (referenced & next_joined):
                    next_joined.add(dkey)
                c_cols, a_cols, k_cols, n_cols = _analyze_query_projections(
                    sub_node,
                    ref.get("column_name_alias"),
                    next_const_cols,
                    next_amp_cols,
                    known_cols_map=next_known_cols,
                    known_clean_cols=next_clean_cols,
                )
                if c_cols:
                    next_const_cols[dkey] = c_cols
                if a_cols:
                    next_amp_cols[dkey] = a_cols
                next_known_cols[dkey] = k_cols
                next_clean_cols[dkey] = n_cols

        _register_derived_tables(node.get("from_table"))
        local_aliases = {}
        _collect_table_aliases(node.get("from_table"), local_aliases)
        next_scope_aliases = local_aliases
    elif node_type == "SUBQUERY" and node.get("class") != "SUBQUERY":
        # Already validated and registered by its enclosing SELECT_NODE's
        # _register_derived_tables; do not double-count table_refs/joins.
        return
    elif node_type == "SUBQUERY" and node.get("class") == "SUBQUERY":
        if in_select_list:
            raise SQLValidationError("scalar subqueries in SELECT list are not allowed")
        state["subqueries"] += 1
        if state["subqueries"] > cfg.max_subqueries:
            raise SQLValidationError(f"at most {cfg.max_subqueries} subquery is allowed")
        sub_node = (node.get("subquery") or {}).get("node")
        _validate_subquery_correlation(sub_node, scope_aliases, next_known_cols)
    elif node_type == "RECURSIVE_CTE_NODE":
        raise SQLValidationError("recursive CTEs are not allowed")
    elif node_type == "CROSS_PRODUCT":
        raise SQLValidationError("CROSS JOIN is not allowed")
    elif node_type == "PIVOT":
        raise SQLValidationError("PIVOT/UNPIVOT is not allowed")
    elif node_type == "EXPRESSION_LIST":
        raise SQLValidationError("VALUES table expressions are not allowed")
    elif node_type == "STAR":
        if node.get("columns") or node.get("expr") is not None or node.get("rename_list"):
            raise SQLValidationError("dynamic COLUMNS() or RENAME star expressions are not allowed")
    elif node_type == "JOIN":
        ref_type = str(node.get("ref_type") or "").strip().upper()
        join_type = str(node.get("join_type") or "").strip().upper()
        if ref_type == "CROSS" or join_type == "CROSS":
            raise SQLValidationError("CROSS JOIN is not allowed")
        if ref_type in ("POSITIONAL", "NATURAL", "ASOF") or node.get("is_lateral") or node.get("lateral"):
            raise SQLValidationError(f"{ref_type or 'LATERAL'} JOIN is not allowed")
        state["joins"] += 1
        if state["joins"] > cfg.max_joins:
            raise SQLValidationError(f"at most {cfg.max_joins} JOINs are allowed")
        join_sources = set()
        _collect_join_sources(node.get("left"), join_sources)
        _collect_join_sources(node.get("right"), join_sources)
        if join_sources & next_joined:
            raise SQLValidationError("chained JOIN over a joined CTE is not allowed")
        left_aliases = {}
        right_aliases = {}
        _collect_table_aliases(node.get("left"), left_aliases)
        _collect_table_aliases(node.get("right"), right_aliases)
        join_alias_map = {**left_aliases, **right_aliases}
        using_cols = node.get("using_columns")
        if isinstance(using_cols, list) and using_cols:
            if not all(isinstance(col, str) and col.strip() for col in using_cols):
                raise SQLValidationError("invalid USING join columns")
            for col in using_cols:
                cname = col.strip().lower()
                if any(
                    _src_col_is_tainted(src, cname, next_const_cols, next_clean_cols)
                    for src in set(join_alias_map.values())
                ):
                    raise SQLValidationError("JOIN USING constant-projected CTE column is not allowed")
        else:
            _validate_join_predicate(
                node.get("condition"),
                left_aliases,
                right_aliases,
                next_const_cols,
                next_clean_cols,
            )
    elif node_type == "SET_OPERATION_NODE":
        state["set_ops"] += 1
        if state["set_ops"] > cfg.max_set_ops:
            raise SQLValidationError(f"at most {cfg.max_set_ops} set operations are allowed")
    elif node_type == "BASE_TABLE":
        if node.get("column_name_alias"):
            raise SQLValidationError("table column alias lists are not allowed")
        catalog = str(node.get("catalog_name") or "").strip().lower()
        schema = str(node.get("schema_name") or "").strip().lower()
        table = str(node.get("table_name") or "").strip().lower()
        if catalog or schema:
            raise SQLValidationError(f"disallowed qualified table reference: {table or schema or catalog}")
        if table == "__sheet":
            raise SQLValidationError("disallowed table reference: __sheet")
        if table != "t" and table not in next_ctes:
            raise SQLValidationError(f"disallowed table reference: {table}")
        ref_count = state["table_refs"].get(table, 0) + 1
        state["table_refs"][table] = ref_count
        if ref_count > cfg.max_table_refs:
            raise SQLValidationError(f"table or CTE referenced too many times: {table}")
    elif node_type == "TABLE_FUNCTION":
        fn = node.get("function") if isinstance(node.get("function"), dict) else {}
        fn_name = str(fn.get("function_name") or "").strip().lower() or "table_function"
        raise SQLValidationError(f"disallowed table function: {fn_name}")
    elif node.get("class") == "WINDOW":
        fn_catalog = str(node.get("catalog") or "").strip().lower()
        fn_schema = str(node.get("schema") or "").strip().lower()
        fn_name = str(node.get("function_name") or "").strip().lower()
        if fn_catalog or (fn_schema and fn_schema != "main"):
            raise SQLValidationError(f"disallowed window function schema: {fn_schema or fn_catalog}.{fn_name}")
        if fn_name not in cfg.allowed_window_funcs:
            raise SQLValidationError(f"disallowed window function: {fn_name}")
        state["window_exprs"] += 1
        if state["window_exprs"] > cfg.max_window_exprs:
            raise SQLValidationError(f"at most {cfg.max_window_exprs} window expressions are allowed")
    elif node_type == "FUNCTION" and node.get("class") == "FUNCTION":
        fn_catalog = str(node.get("catalog") or "").strip().lower()
        fn_schema = str(node.get("schema") or "").strip().lower()
        fn_name = str(node.get("function_name") or "").strip().lower()
        if fn_catalog or (fn_schema and fn_schema != "main"):
            raise SQLValidationError(f"disallowed function schema: {fn_schema or fn_catalog}.{fn_name}")
        if not _is_allowed_function(fn_name, cfg.allowed_funcs):
            raise SQLValidationError(f"disallowed function: {fn_name}")
        if fn_name in _STRING_AMP_FUNCS:
            # Flatten associative `a || b || c || d` chains so normal multi-part
            # formatting stays at depth 1 while nested concat/replace still increments.
            if fn_name == "||" and parent_fn_name == "||":
                next_amp_depth = amp_depth
            else:
                next_amp_depth = amp_depth + 1
                _validate_string_amp_function(
                    fn_name,
                    node,
                    node.get("children") or [],
                    next_scope_aliases,
                    state,
                    next_amp_depth,
                    next_amp_cols,
                    next_clean_cols,
                    limits=cfg,
                )
            next_parent_fn = fn_name

    for key, value in node.items():
        if key == "cte_map":
            continue
        child_in_select = (node_type == "SELECT_NODE" and key == "select_list") or (
            in_select_list and node_type != "SELECT_NODE"
        )
        child_allow_cte = allow_cte_map and node_type is None and key == "node"
        _validate_ast_node(
            value,
            next_ctes,
            depth + 1,
            state,
            next_scope_aliases,
            child_in_select,
            next_amp_depth,
            next_parent_fn,
            next_const_cols,
            next_amp_cols,
            next_known_cols,
            next_joined,
            next_clean_cols,
            child_allow_cte,
            limits=cfg,
        )


def _validate_sql_ast(ast, base_columns=None, *, limits=None):
    if not isinstance(ast, dict):
        raise SQLValidationError("invalid sql ast")
    if ast.get("error"):
        raise SQLValidationError(f"invalid sql: {str(ast.get('error_message', ''))[:160]}")
    ast_statements = ast.get("statements") or []
    if len(ast_statements) != 1:
        raise SQLValidationError("exactly one statement is allowed")
    initial_known_cols = None
    if base_columns is not None:
        initial_known_cols = {"t": {str(c).strip().lower() for c in base_columns if str(c).strip()}}
    _validate_ast_node(ast_statements[0], frozenset(), known_cols_map=initial_known_cols, limits=limits)


validate_sql_ast = _validate_sql_ast
