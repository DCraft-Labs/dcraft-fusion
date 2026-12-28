package cost

import (
	"encoding/json"
	"testing"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
)

func ptr[T any](v T) *T { return &v }

const ordersBytes = 10_000

// newState has lake.orders (10,000 bytes in four equal days; id 100, day 100, cust 800,
// price 1,000, payload 8,000) and lake.small (10 bytes, no partitions). Trino costs $1 per byte.
func newState(t *testing.T, policies ...contract.Policy) *policy.State {
	t.Helper()
	at := time.Now()
	var days []partition
	for _, d := range []string{"2026-12-01", "2026-12-02", "2026-12-03", "2026-12-04"} {
		days = append(days, partition{[]string{d}, ordersBytes / 4})
	}
	old := partitions.tables.Load()
	sizes := partitionSizes{"lake.orders": {measuredAt: at, complete: true, columns: []string{"day"}, list: days}}
	partitions.tables.Store(&sizes)
	oldSpending, oldRepeats, oldRefused, oldCalls := spending, repeats, refused, calls
	calls = &tokenLedger{days: map[string]map[tokenKey]*tokenSum{}}
	spending, repeats, refused = newLedger(), &loopStore{seen: map[loopKey]*loopCount{}}, &refusals{}
	t.Cleanup(func() {
		partitions.tables.Store(old)
		spending, repeats, refused, calls = oldSpending, oldRepeats, oldRefused, oldCalls
	})
	return policy.NewState(contract.Bundle{
		Policies: policies,
		Options: map[string]json.RawMessage{"cost": json.RawMessage(
			`{"engines":{"trino":{"usd_per_tb":1000000000000,"lake_catalogs":["iceberg"]},
				"model:big":{"usd_per_million_input":10,"usd_per_million_cached":1,"usd_per_million_output":40}}}`)},
		Tables: map[string]contract.TableInfo{
			"lake.orders": {Stats: &contract.TableStats{Bytes: ptr[int64](ordersBytes), MeasuredAt: at,
				PartitionColumns: []string{"day(day)"},
				ColumnBytes:      map[string]int64{"id": 100, "day": 100, "cust": 800, "price": 1000, "payload": 8000}}},
			"lake.small": {Stats: &contract.TableStats{Bytes: ptr[int64](10), MeasuredAt: at,
				ColumnBytes: map[string]int64{"id": 7, "x": 3}}},
			"lake.stale": {Stats: &contract.TableStats{Bytes: ptr[int64](50), MeasuredAt: at.Add(-30 * 24 * time.Hour),
				ColumnBytes: map[string]int64{"id": 50}}},
		},
		Users:  []contract.User{{ID: "u1", Username: "ann", Roles: []string{"analyst"}}, {ID: "u2", Username: "ben"}},
		Agents: []contract.Agent{{ID: "a1", Subject: "bot", Owner: "u1"}, {ID: "a2", Subject: "bot2", Owner: "u1"}},
	})
}

func costRule(id string, rule contract.Rule, subjects ...string) contract.Policy {
	if len(subjects) == 0 {
		subjects = []string{"*"}
	}
	return contract.Policy{ID: id, Version: 1, Module: contract.ModuleCost, Mode: contract.ModeEnforce,
		Scope: contract.Scope{Subjects: subjects, Tables: []string{"*"}}, Rule: rule}
}

// newEngine is wired as in policyd, with a recorder that only remembers.
func newEngine(t *testing.T, policies ...contract.Policy) (*policy.Engine, *[]contract.Finding) {
	t.Helper()
	state := newState(t, policies...)
	e := policy.NewEngine(time.Hour)
	Register(e)
	var recorded []contract.Finding
	e.Record = Charge(e, func(_ contract.Question, _ policy.Identity, found []contract.Finding) {
		recorded = append(recorded, found...)
	})
	e.Load(state.Bundle)
	return e, &recorded
}

func ask(e *policy.Engine, who, sql string) contract.Answer {
	return Decide(e, "trino", sql, []Caller{{Who: who}})
}
