package cost

// reserved words never stand for a column or an alias.
var reserved = wordSet(`select from where group order by having qualify window limit offset fetch union intersect
	except minus on using join and or not in is null like ilike rlike similar regexp between exists case when then
	else end as distinct all any some true false asc desc nulls over partition rows groups preceding
	following unbounded interval cast try_cast with recursive values lateral tablesample sample pivot unpivot
	match_recognize for escape array map row struct within filter respect ignore collate into cluster distribute sort
	exclude replace at glob unnest set default`)

var units = wordSet(`year years quarter quarters month months week weeks day days hour hours minute minutes
	second seconds millisecond milliseconds microsecond microseconds to`)

// unitFirst are functions whose first argument is a bare unit such as day.
var unitFirst = wordSet(`dateadd datediff date_add date_diff timestampadd timestampdiff timeadd timediff extract
	date_part date_trunc trunc last_day`)

// typed are the words that turn a text into a date: date '2026-01-01'.
var typed = wordSet("date timestamp timestamptz timestamp_ntz timestamp_ltz timestamp_tz datetime")

// aggregates need all their input before they answer.
var aggregates = wordSet(`count sum avg min max count_if countif approx_distinct approx_count_distinct
	approx_percentile percentile median stddev variance array_agg listagg string_agg group_concat any_value
	arbitrary max_by min_by bool_and bool_or corr collect_list collect_set quantile mode histogram`)
