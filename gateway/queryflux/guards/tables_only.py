"""QueryFlux guard: every query may read only lake tables, named with their schema.

The access hook hears about ordinary tables in a SELECT and nothing else. A table function
(read_parquet, table_changes), a file, a metadata table (orders$files) or a name that only
looks like a WITH query would run without any access rule. This guard refuses those.

It works from lists of what is allowed: functions, parts of a query, statements. What is on
no list is refused, also when it is new or harmless, and so is what cannot be read.

DESCRIBE shows the names of columns, and the hook is not asked about it. So the guard asks
policyd itself, and without a clear yes it is refused.
"""
import http.client
import json
import logging
import os
import re
from urllib.parse import urlsplit

import sqlglot
from sqlglot import exp

logging.getLogger("sqlglot").setLevel(logging.CRITICAL)  # its warnings quote the query

CATALOG = "iceberg"
DIALECTS = {"trino": "trino", "duckdb": "duckdb"}
# These make rows from values in the query and read nothing.
ROW_MAKERS = {"unnest", "generate_series", "range", "sequence"}

# Functions that work only on the values they are given. Never add one that reads a file, an
# address, a setting, a secret or a variable, runs SQL from a text, writes, or waits.
BOTH = set("""
abs acos any_value approx_distinct arbitrary array_agg array_distinct array_intersect array_position array_sort
array_to_string ascii asin atan atan2 avg bar bit_count bool_and bool_or cardinality cast cbrt ceil ceiling chr
coalesce concat concat_ws contains corr cos cosh count count_if covar_pop covar_samp cume_dist current_catalog
current_date current_schema current_time current_timestamp current_user date date_add date_diff date_part date_sub
date_trunc day dayname day_of_month day_of_week day_of_year degrees dense_rank element_at ends_with every exp extract
filter first first_value flatten floor format from_base64 from_hex geometric_mean greatest grouping grouping_id
histogram hour if ifnull isfinite isnan json_array json_array_length json_exists json_extract json_format json_object
json_query json_value kurtosis lag last last_day last_value lead least left length listagg ln localtime
localtimestamp log log10 log2 lower lpad ltrim map map_concat map_entries map_from_entries map_keys map_values max
max_by md5 median millisecond min min_by minute mod mode month now nth_value ntile nullif overlay percent_rank
percentile_cont percentile_disc pi position pow power quarter radians rand random rank reduce regexp_count
regexp_extract regexp_extract_all regexp_like regexp_replace regexp_split regr_intercept regr_slope repeat replace
reverse right round row row_number rpad rtrim second sha1 sha256 sign sin sinh skewness split split_part sqrt
starts_with stddev stddev_pop stddev_samp string_agg strpos substr substring sum tan tanh timestamp timezone
timezone_hour timezone_minute to_base64 to_hex to_timestamp translate trim try_cast typeof unnest upper url_decode
url_encode user uuid var_pop var_samp variance week weekday width_bucket xor year yearweek
""".split())
ONLY = {
    "trino": set("""
all_match any_match approx_most_frequent approx_percentile approx_set array_except array_first array_histogram
array_join array_last array_max array_min array_remove array_union arrays_overlap at_timezone bitwise_and
bitwise_and_agg bitwise_left_shift bitwise_not bitwise_or bitwise_or_agg bitwise_right_shift
bitwise_right_shift_arithmetic bitwise_xor bitwise_xor_agg char2hexint checksum codepoint combinations
contains_sequence cosine_distance cosine_similarity crc32 current_timezone date_format date_parse dot_product dow doy
e empty_approx_set euclidean_distance format_datetime format_number from_base from_base32 from_base64url
from_big_endian_32 from_big_endian_64 from_ieee754_32 from_ieee754_64 from_iso8601_date from_iso8601_timestamp
from_iso8601_timestamp_nanos from_unixtime from_unixtime_nanos from_utf8 great_circle_distance hamming_distance
hmac_md5 hmac_sha1 hmac_sha256 hmac_sha512 human_readable_seconds index infinity intersection_cardinality
inverse_normal_cdf is_finite is_infinite is_json_scalar is_nan jaccard_index json_array_contains json_array_get
json_extract_scalar json_parse json_size last_day_of_month levenshtein_distance luhn_check map_agg map_filter
map_union map_zip_with merge multimap_agg multimap_from_entries murmur3 nan ngrams none_match normal_cdf normalize
numeric_histogram parse_data_size parse_datetime parse_duration qdigest_agg quantile_at_value reduce_agg
regexp_position sequence sha512 shuffle slice soundex split_to_map split_to_multimap spooky_hash_v2_32
spooky_hash_v2_64 st_area st_asbinary st_astext st_buffer st_centroid st_contains st_distance st_envelope st_equals
st_geometryfromtext st_geomfrombinary st_intersection st_intersects st_isempty st_isvalid st_length st_point
st_polygon st_union st_within st_x st_y t_cdf t_pdf tdigest_agg title_case to_base to_base32 to_base64url
to_big_endian_32 to_big_endian_64 to_char to_date to_geometry to_ieee754_32 to_ieee754_64 to_iso8601 to_milliseconds
to_spherical_geography to_unixtime to_utf8 transform transform_keys transform_values trim_array truncate try
url_extract_fragment url_extract_host url_extract_parameter url_extract_path url_extract_port url_extract_protocol
url_extract_query value_at_quantile values_at_quantiles week_of_year wilson_interval_lower wilson_interval_upper
with_timezone word_stem xxhash64 year_of_week yow zip zip_with
beta_cdf bing_tile bing_tile_at bing_tile_coordinates bing_tile_polygon bing_tile_quadkey bing_tile_zoom_level
bing_tiles_around color convex_hull_agg current_groups from_encoded_polyline from_geojson_geometry
geometry_collect_agg geometry_from_hadoop_shape geometry_invalid_reason geometry_nearest_points
geometry_to_bing_tiles geometry_union geometry_union_agg hash_counts inverse_beta_cdf line_interpolate_point
line_interpolate_points line_locate_point make_set_digest merge_set_digest objectid objectid_timestamp
parse_presto_data_size render rgb simplify_geometry spatial_partitioning spatial_partitions st_asewkb st_asewkt
st_boundary st_collect st_convexhull st_coorddim st_crosses st_difference st_dimension st_disjoint st_endpoint
st_envelopeaspts st_exteriorring st_force2d st_force3d st_geometries st_geometryn st_geometrytype st_geomfromewkt
st_geomfromkml st_interiorringn st_interiorrings st_isclosed st_isring st_issimple st_linefromtext st_linemerge
st_linestring st_makeline st_makepolygon st_minimumboundingcircle st_multi st_multipoint st_normalize
st_numgeometries st_numinteriorring st_numpoints st_orientedenvelope st_overlaps st_pointn st_pointonsurface
st_points st_polygonize st_reduceprecision st_relate st_setsrid st_srid st_startpoint st_symdifference st_touches
st_transform st_transformxy st_voronoipolygons st_xmax st_xmin st_ymax st_ymin st_z timestamp_objectid
to_encoded_polyline to_geojson_geometry variant_is_null
""".split()),
    "duckdb": set("""
acosh add age ago approx_count_distinct approx_quantile approx_top_k arg_max arg_max_null arg_min arg_min_null
argmax argmin array_append array_apply array_cat array_concat array_contains array_cosine_distance
array_cosine_similarity array_cross_product array_distance array_extract array_filter array_has array_has_all
array_has_any array_indexof array_inner_product array_length array_pop_back array_pop_front array_prepend
array_push_back array_push_front array_reduce array_resize array_reverse array_reverse_sort array_select array_slice
array_to_json array_transform array_unique array_value array_where array_zip asinh atanh base64 bin bit_and
bit_length bit_or bit_position bit_xor bitstring bitstring_agg century char_length character_length columns cot
countif damerau_levenshtein datediff datepart datesub datetrunc dayofmonth dayofweek dayofyear days_in_month decade
decode divide editdist3 encode entropy epoch epoch_ms epoch_ns epoch_us equi_width_bins era even factorial favg fdiv
fmod format_bytes from_binary from_json fsum gamma gcd gen_random_uuid generate_series geomean get_bit get_current_time
get_current_timestamp grade_up greatest_common_divisor group_concat hamming hash hex histogram_exact instr isinf
isodow isoyear jaccard jaro_similarity jaro_winkler_similarity json json_contains json_extract_path
json_extract_path_text json_extract_string json_group_array json_group_object json_keys json_merge_patch json_pretty
json_quote json_structure json_transform json_type json_valid julian kahan_sum kurtosis_pop lcase lcm
least_common_multiple left_grapheme len length_grapheme levenshtein lgamma list list_any_value list_append list_apply
list_avg list_cat list_concat list_contains list_cosine_distance list_cosine_similarity list_count list_distance
list_distinct list_dot_product list_element list_extract list_filter list_first list_grade_up list_has list_has_all
list_has_any list_histogram list_indexof list_inner_product list_intersect list_last list_max list_median list_min
list_mode list_pack list_position list_prepend list_product list_reduce list_resize list_reverse list_reverse_sort
list_select list_slice list_sort list_stddev_pop list_stddev_samp list_string_agg list_sum list_transform list_unique
list_value list_var_pop list_var_samp list_where list_zip mad make_date make_time make_timestamp make_timestamp_ms
make_timestamp_ns make_timestamptz map_contains map_contains_entry map_contains_value map_extract map_extract_value
mean microsecond millennium mismatches monthname multiply nanosecond nextafter nfc_normalize octet_length ord
parse_dirname parse_dirpath parse_filename parse_path prefix printf product quantile quantile_cont quantile_disc
range rank_dense regexp_escape regexp_full_match regexp_matches regexp_split_to_array regexp_split_to_table regr_avgx
regr_avgy regr_count regr_r2 regr_sxx regr_sxy regr_syy reservoir_quantile right_grapheme round_even roundbankers
row_to_json sem set_bit signbit str_split str_split_regex strftime string_split string_split_regex string_to_array
strip_accents strlen strptime struct_concat struct_contains struct_extract struct_extract_at struct_has struct_indexof
struct_insert struct_keys struct_pack struct_position struct_update struct_values subtract suffix sumkahan time_bucket
to_binary to_centuries to_days to_decades to_hours to_json to_microseconds to_millennia to_minutes to_months
to_quarters to_seconds to_weeks to_years today trunc try_strptime ucase unbin unhex unicode union_extract union_tag
union_value uuid_extract_timestamp uuid_extract_version uuidv4 uuidv7 version wavg weekofyear weighted_avg
array_dot_product count_star current_database current_localtime current_localtimestamp enum_code enum_first enum_last
enum_range formatreadabledecimalsize formatreadablesize from_json_strict json_transform_strict
list_approx_count_distinct list_bool_and list_bool_or list_entropy list_kurtosis list_mad list_skewness md5_number
parse_formatted_bytes pg_size_pretty pg_typeof substring_grapheme to_base to_milliseconds transaction_timestamp
""".split()),
}
FUNCTIONS = {dialect: BOTH | ONLY[dialect] for dialect in ONLY}

# What sqlglot calls a function though it is written without a name: signs and keywords.
SIGNS = {
    "And", "Or", "Xor", "Case", "If", "Cast", "TryCast", "Exists", "Collate", "Pow", "Array", "List", "Struct", "Map",
    "ToMap", "JSONExtract", "JSONExtractScalar", "JSONBExtract", "JSONBExtractScalar", "JSONObject", "JSONArray",
    "RegexpLike", "RegexpILike", "RegexpFullMatch", "ArrayContainsAll", "ArrayContainedBy", "ArrayOverlaps", "Extract",
    "CurrentCatalog", "CurrentDate", "CurrentSchema", "CurrentTime", "CurrentTimestamp", "CurrentUser", "Localtime",
    "Localtimestamp", "Trim", "Substring", "StrPosition", "Overlay", "Normalize", "Unnest", "GroupConcat", "Date",
    "TsOrDsToDate", "Grouping", "AnyValue", "ArgMax", "ArgMin", "PercentileCont", "PercentileDisc", "Quantile",
    "ApproxQuantile", "Chr", "JSONValue", "JSONQuery", "JSONExists", "Ceil", "Floor",
}
# Every other part that a query may be made of.
PARTS = {
    "Select", "Union", "Except", "Intersect", "Subquery", "With", "CTE", "From", "Join", "Where", "Group", "GroupingSets",
    "Cube", "Rollup", "Having", "Qualify", "Order", "Ordered", "Limit", "LimitOptions", "Offset", "Fetch", "Distinct",
    "Window", "WindowSpec", "Filter", "WithinGroup", "IgnoreNulls", "RespectNulls", "HavingMax", "Lateral", "Values",
    "Tuple", "Paren", "Star", "Column", "Columns", "Identifier", "Table", "TableAlias", "TableColumn", "TableFromRows",
    "Alias", "PivotAlias", "PivotAny", "Pivot", "UnpivotColumns", "TableSample", "Version", "MatchRecognize",
    "MatchRecognizeMeasure", "Literal", "Boolean", "Null", "Var", "National", "HexString", "BitString", "ByteString",
    "RawString", "UnicodeString", "Heredoc", "DataType", "DataTypeParam", "ColumnDef", "Interval", "IntervalSpan",
    "AtTimeZone", "Between", "In", "Is", "Like", "ILike", "SimilarTo", "Glob", "Escape", "Not", "Neg", "Add", "Sub",
    "Mul", "Div", "IntDiv", "Mod", "DPipe", "EQ", "NEQ", "GT", "GTE", "LT", "LTE", "NullSafeEQ", "NullSafeNEQ",
    "BitwiseAnd", "BitwiseOr", "BitwiseXor", "BitwiseNot", "BitwiseLeftShift", "BitwiseRightShift", "Any", "All",
    "Overlaps", "Bracket", "Slice", "Dot", "Lambda", "Kwarg", "PropertyEQ", "Comprehension", "PositionalColumn",
    "OnCondition", "FormatJson", "JSONKeyValue", "JSONPath", "JSONPathRoot", "JSONPathKey", "JSONPathSubscript",
    "JSONPathWildcard", "JSONPathSlice", "JSONPathUnion", "JSONPathRecursive", "OverflowTruncateBehavior",
}
SOURCES = (exp.Table, exp.Subquery, exp.Unnest, exp.Values, exp.Lateral, exp.Paren, exp.TableFromRows)

# The whole statement, so nothing else can stand in it.
PART = r'(?:"[^"]+"|[a-z_][a-z0-9_]*)'
DESCRIBE = re.compile(rf"\s*(?:describe|desc|show\s+columns\s+(?:from|in))\s+({PART}(?:\s*\.\s*{PART}){{1,2}})\s*;?\s*", re.I | re.A)
ANSWER_SECONDS = 1.5  # less than timeout_ms of this guard in config.yaml


class Refused(Exception):
    pass


def function_name(node, sql):
    """The name as it was written: the parser can call a function by another one. It is empty
    for signs and keywords."""
    if isinstance(node, exp.Anonymous):
        return node.name.lower()
    if "start" not in node.meta or "end" not in node.meta:
        return ""
    return sql[node.meta["start"]:node.meta["end"] + 1].strip('"').lower()


def check_function(node, sql, dialect):
    name, kind = function_name(node, sql), type(node).__name__
    if name in FUNCTIONS[dialect] or (not name and kind in SIGNS):
        # Trino has functions of a catalog. In DuckDB a dot can also mean "of this value".
        if dialect == "trino" and isinstance(node.parent, exp.Dot) and node.parent.expression is node:
            raise Refused("write the name of a function without a catalog or schema")
        return
    raise Refused(f"the function {name or kind} is not on the list of allowed functions")


def is_with_query(table):
    """Whether the bare name of this table means a WITH query that is visible here."""
    name, inside, node = table.name.lower(), table, table.parent
    while node is not None:
        clause = node.args.get("with_") or node.args.get("with")
        if clause is not None and clause is not inside:
            if any(cte.alias.lower() == name for cte in clause.expressions):
                return True
        if isinstance(node, exp.With):
            for cte in node.expressions:
                if cte is inside:
                    if node.args.get("recursive") and cte.alias.lower() == name:
                        return True
                    break
                if cte.alias.lower() == name:
                    return True
        inside, node = node, node.parent
    return False


def check_row_maker(node, sql):
    name = function_name(node, sql) or type(node).__name__.lower()
    if name not in ROW_MAKERS:
        raise Refused(f"the table function {name} is not allowed")


def check_lake_table(catalog, schema, name):
    if "$" in name:
        raise Refused("metadata tables are not allowed")
    catalog, schema = catalog.lower(), schema.lower()
    if catalog == "system" and schema == "jdbc":  # lists of tables and columns, for BI tools
        return
    if catalog not in ("", CATALOG):
        raise Refused(f"only the catalog {CATALOG} can be read")
    if not catalog and schema in ("runtime", "metadata", "jdbc", "system"):
        raise Refused(f"the schema {schema} is not part of the lake")
    if not catalog and schema == CATALOG:  # DuckDB would look in its default schema
        raise Refused(f"write the table as {CATALOG}.schema.table")


def check_table(table, sql):
    source = table.this
    if isinstance(source, exp.Func):
        check_row_maker(source, sql)
        return
    if not isinstance(source, exp.Identifier):
        raise Refused("this source in the FROM clause is not allowed")
    if not table.db:
        if not is_with_query(table):
            raise Refused(f'write "{table.name}" as schema.table')
        return
    check_lake_table(table.catalog, table.db, table.name)


def check_query(sql, dialect):
    for token in sqlglot.tokenize(sql, read=dialect):
        # Engines do not agree on where a comment in a comment ends, so one of them could run
        # what another took for a comment.
        if any("/*" in comment or "*/" in comment for comment in token.comments):
            raise Refused("a comment inside a comment is not allowed")
    trees = [t for t in sqlglot.parse(sql, read=dialect) if t is not None]
    if len(trees) != 1 or not isinstance(trees[0], exp.Query):
        raise Refused("only a single query that reads is allowed")
    for node in trees[0].walk():
        if isinstance(node, exp.Func):
            check_function(node, sql, dialect)
        elif type(node).__name__ not in PARTS:
            raise Refused(f"this part of the query is not on the list of what is allowed: {type(node).__name__}")
        if isinstance(node, exp.Table):
            check_table(node, sql)
        elif isinstance(node, (exp.From, exp.Join)):
            if not isinstance(node.this, SOURCES):
                raise Refused("this source in the FROM clause is not allowed")
        elif isinstance(node, (exp.Lateral, exp.TableFromRows)) and isinstance(node.this, exp.Func):
            check_row_maker(node.this, sql)


def ask_rules(ctx, catalog, schema, table):
    """Asks policyd whether the caller may read this table. Anything but a clear yes refuses.
    The names of masked columns are no secret: SELECT shows them too."""
    question = {"input": {
        "identity": {key: ctx.get(key) for key in ("groups", "attributes")},  # "user" is not verified
        "action": {"operation": "table.select", "resources": [
            {"catalog": catalog, "schema": schema, "table": table, "columns": None}]},
        "context": {"engine": str(ctx.get("engine_type") or "").lower(), "clusterGroup": str(ctx.get("cluster_group") or "")},
    }}
    to = urlsplit(os.environ["POLICYD_URL"])
    kind = http.client.HTTPSConnection if to.scheme == "https" else http.client.HTTPConnection
    link = kind(to.hostname, to.port, timeout=ANSWER_SECONDS)  # follows no redirect and uses no proxy
    try:
        link.request("POST", to.path.rstrip("/") + "/v1/data/queryflux/access", json.dumps(question), {
            "Authorization": "Bearer " + os.environ["POLICYD_TOKEN"], "Content-Type": "application/json"})
        reply = link.getresponse()
        answers = json.loads(reply.read())["result"]["resources"] if reply.status == 200 else []
    finally:
        link.close()
    name = ".".join(filter(None, (catalog, schema, table)))
    if [a["table"] for a in answers] != [name]:
        raise Refused("the access rules could not be asked")
    if answers[0]["allow"] is not True:
        raise Refused(answers[0].get("reason") or "an access rule does not allow it")


def check_statement(sql, dialect, ctx):
    names = DESCRIBE.fullmatch(sql)
    if names:
        parts = [p.strip('"') for p in re.findall(PART, names[1], re.I | re.A)]
        table = [""] * (3 - len(parts)) + parts
        check_lake_table(*table)
        ask_rules(ctx, *table)
    elif re.match(r"\s*(describe|desc|show)\b", sql, re.I):
        raise Refused("of these statements only DESCRIBE schema.table is allowed")
    else:
        check_query(sql, dialect)


def check(ctx):
    try:
        dialect = DIALECTS.get(str(ctx.get("dialect", "")).lower())
        if dialect is None:
            raise Refused("this engine is not set up in the guard")
        check_statement(ctx.get("translated_sql") or ctx.get("sql") or "", dialect, ctx)
    except Refused as why:
        return {"action": "deny", "reason": f"Not allowed: {why}", "code": "TABLES_ONLY"}
    except Exception:  # the text of the error can quote the query
        return {"action": "deny", "reason": "Not allowed: the query could not be read", "code": "TABLES_ONLY"}
    return None
