package connect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"
)

// agreed plays the contracts of the control plane.
type agreed struct {
	rules   []ruleSpec
	schemas map[string]bool
	reports []string
	onWait  func() // somebody decides
}

func (a *agreed) serve(path string, in map[string]any, say func(any)) bool {
	switch path {
	case "/contracts/c":
		tables := map[string]any{}
		if a.rules != nil {
			tables["d.t"] = map[string]any{"contract_id": "k", "number": 3, "rules": a.rules, "schemas": a.schemas}
		}
		say(map[string]any{"digest": "x", "tables": tables})
	case "/table-schemas/7":
		if a.rules == nil {
			return false
		}
		say(map[string]any{"columns": []Column{{Name: "id", Type: Long}, {Name: "status", Type: String}}})
	case "/contracts/c/report":
		raw, _ := json.Marshal([]any{in["checked"], in["waiting"]})
		a.reports = append(a.reports, string(raw))
		if waiting, _ := in["waiting"].([]any); len(waiting) > 0 && a.onWait != nil {
			a.onWait()
		}
		say(map[string]any{})
	default:
		return false
	}
	return true
}

// change adds one message; every row is "key status", "key -" is a deletion.
func (s *sweeper) change(rows ...string) string {
	var events []string
	for _, row := range rows {
		key, status, _ := strings.Cut(row, " ")
		if status == "-" {
			events = append(events, fmt.Sprintf(`{"op":"DELETE","pk":{"id":%s},"pos":[1,0,0]}`, key))
		} else {
			events = append(events, fmt.Sprintf(`{"op":"UPDATE","pk":{"id":%s},"pos":[1,0,0],"after":{"id":%s,"status":%q}}`, key, key, status))
		}
	}
	return s.add(`{"format":2,"type":"cdc_transform","schema_id":7,"source_schema":"s","source_table":"t","dest_schema":"D","dest_table":"t","primary_keys":["id"],"epoch":1,"events":[` +
		strings.Join(events, ",") + `]}`)
}

// runWith returns the writer of this run, which waits only shortly for a decision.
func (s *sweeper) runWith(t *testing.T) *delivery {
	t.Helper()
	d := &delivery{w: s.w, conn: "c", log: slog.New(slog.DiscardHandler)}
	d.contracts = newContracts(d)
	d.contracts.wait = time.Millisecond
	if err := s.live(d); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	return d
}

func status(action string) []ruleSpec {
	return []ruleSpec{{ID: "allowed:status", Column: "status", Check: "allowed", Action: action, Values: []string{"new", "paid"}}}
}

func TestContractOnlyWarns(t *testing.T) {
	s := newSweeper(t)
	s.agreed.rules = status("warn")
	s.change("1 new", "2 wrong", "3 -")
	d := s.runWith(t)
	s.see("all are written", "t/1 t/2")
	if n := d.contracts.counts[contractCount{"k", 3}]; n == nil || n.rows != 2 || n.broken["allowed:status"] != 1 {
		t.Fatal(n)
	}
	if err := d.contracts.report(context.Background()); err != nil || len(d.contracts.counts) > 0 {
		t.Fatal(err)
	}
	if got := s.agreed.reports; !slices.Equal(got, []string{`[[{"broken":{"allowed:status":1},"contract_id":"k","number":3,"rows":2}],[]]`}) {
		t.Fatal(got)
	}
}

func TestContractSetsRowsAside(t *testing.T) {
	s := newSweeper(t)
	s.agreed.rules = status("aside")
	s.dest.values = map[string][]any{}
	s.change("1 new", "2 new", "3 wrong", "4 wrong", "5 new")
	s.change("1 wrong", "3 new", "5 -", "6 wrong")
	s.all()
	s.see("without the bad ones", "t/1 t/2 t/3")
	if s.dest.values["t/1"][1] != "new" {
		t.Fatal("the last good version of row 1 must be there")
	}
	ids := s.lettersNow()
	if len(ids) != 2 { // 4, and 1 with 6; row 3 was repaired
		t.Fatal(ids)
	}
	for i, want := range []string{"1 6 ", "4 "} {
		found := s.rdb.XRange(context.Background(), "fusion:connect:dead:c", ids[i], ids[i]).Val()[0].Values
		var m struct {
			Events []struct{ PK struct{ ID int } }
		}
		if err := json.Unmarshal([]byte(found["task"].(string)), &m); err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, e := range m.Events {
			got += fmt.Sprint(e.PK.ID, " ")
		}
		if got != want || found["reason"] != "its data contract does not allow it: status has a value that is not allowed" {
			t.Fatal(got, found["reason"])
		}
	}
	s.change("6 paid") // newer than the letter
	s.all("replay "+ids[0], "replay "+ids[1])
	s.see("a person sent them again", "t/1 t/2 t/3 t/4 t/6")
	if s.dest.values["t/1"][1] != "wrong" || len(s.lettersNow()) > 0 {
		t.Fatal("row 1 must have its newest version, and nothing may wait")
	}
}

func TestContractHoldsUntilSomebodyDecides(t *testing.T) {
	for _, decision := range []string{"warn", "aside"} {
		t.Run(decision, func(t *testing.T) {
			s := newSweeper(t)
			s.agreed.rules = status("hold")
			s.agreed.onWait = func() {
				s.see("nothing is written meanwhile", "")
				s.agreed.rules = status(decision)
			}
			s.change("1 new", "2 wrong", "3 wrong")
			s.runWith(t)
			if want := `[[],[{"contract_id":"k","rows":2,"rule_id":"allowed:status"}]]`; s.agreed.reports[0] != want || !strings.HasSuffix(s.agreed.reports[1], ",[]]") {
				t.Fatal(s.agreed.reports)
			}
			s.see("after it", map[string]string{"warn": "t/1 t/2 t/3", "aside": "t/1"}[decision])
		})
	}
}

func TestContractHoldsChangedColumns(t *testing.T) {
	s := newSweeper(t)
	s.agreed.rules, s.agreed.schemas = []ruleSpec{}, map[string]bool{"7": false}
	s.agreed.onWait = func() { s.agreed.schemas = map[string]bool{"7": true} }
	s.change("1 new")
	s.runWith(t)
	if !strings.Contains(s.agreed.reports[0], `"rule_id":"schema"`) {
		t.Fatal(s.agreed.reports)
	}
	s.see("after it", "t/1")
	s.agreed.schemas = map[string]bool{"6": true}
	s.change("2 new")
	if err := s.run(); err == nil || !strings.Contains(err.Error(), "does not know the columns 7") {
		t.Fatal(err)
	}
}

func TestNothingIsWrittenBeforeTheContractsAreKnown(t *testing.T) {
	s := newSweeper(t)
	s.broken = "/contracts/c"
	s.change("1 new")
	if err := s.run(); err == nil || !strings.Contains(err.Error(), "data contracts cannot be loaded") {
		t.Fatal(err)
	}
	s.see("nothing", "")
}

func TestManyRowsAreJudgedAlike(t *testing.T) {
	table := &contractTable{Rules: status("aside"), rules: newRowRules(status("aside"))}
	const n = 30_001
	j := table.judge(n, func(i int) string {
		if i%10 == 3 {
			return ""
		}
		return []string{`{"status":"new"}`, `{"status":"bad"}`}[min(i%7, 1)]
	})
	want, rows := int64(0), int64(0)
	for i := range n {
		if i%10 == 3 {
			continue
		}
		rows++
		if i%7 > 0 {
			if j.aside[want].at != i {
				t.Fatal(i)
			}
			want++
		}
	}
	if j.rows != rows || j.broken[0] != want || int64(len(j.aside)) != want {
		t.Fatal(j.rows, j.broken, len(j.aside))
	}
}
