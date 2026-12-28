package connect

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/redis/go-redis/v9"

	"dcraft/platform/internal/contract"
)

func (s *sweeper) lettersNow() (ids []string) {
	for _, m := range s.rdb.XRange(context.Background(), "fusion:connect:dead:c", "-", "+").Val() {
		ids = append(ids, m.ID)
	}
	return ids
}

// lettersByTable has those of t first: the tables of one batch are written in any order.
func (s *sweeper) lettersByTable() (ids []string) {
	all := s.rdb.XRange(context.Background(), "fusion:connect:dead:c", "-", "+").Val()
	slices.SortStableFunc(all, func(a, b redis.XMessage) int {
		return strings.Compare(a.Values["table"].(string), b.Values["table"].(string))
	})
	for _, m := range all {
		ids = append(ids, m.ID)
	}
	return ids
}

func TestLettersAreSentAgain(t *testing.T) {
	s := newSweeper(t)
	s.dest.refuse = 5
	s.all("live t 1 4 5 6", "live u 1 5")
	s.see("one row is refused", "t/4 t/6")
	ids := s.lettersByTable()
	if len(ids) != 2 {
		t.Fatal(ids)
	}
	s.all("replay " + ids[0])
	s.see("it is still refused", "t/4 t/6")
	next := s.lettersByTable()
	if len(next) != 2 || next[0] == ids[0] || next[1] != ids[1] {
		t.Fatal("it must wait again: ", next)
	}
	s.dest.refuse = 0
	s.all("replay "+next[0], "replay "+next[0], "replay "+ids[0]) // the last ones are gone
	s.see("now it fits", "t/4 t/5 t/6")
	s.all("replay " + ids[1])
	s.see("the other table", "t/4 t/5 t/6 u/5")
	if left := s.lettersNow(); len(left) > 0 {
		t.Fatal(left)
	}
}

// Whatever came later for the key wins over the letter.
func TestLetterNeverReplacesSomethingNewer(t *testing.T) {
	for name, one := range map[string]struct {
		later []string
		want  string
	}{
		"nothing":              {nil, "t/1 t/5"},
		"another key":          {[]string{"live t 1 6"}, "t/1 t/5 t/6"},
		"another table":        {[]string{"live u 1 -5"}, "t/1 t/5"},
		"deleted":              {[]string{"live t 1 -5"}, "t/1"},
		"changed, deleted":     {[]string{"live t 1 5", "live t 1 -5"}, "t/1"},
		"emptied":              {[]string{"empty t 1 9"}, ""},
		"loaded, without it":   {[]string{"again t 2", "load t 2 1", "complete 2"}, "t/1"},
		"a load that goes on":  {[]string{"again t 2", "load t 2 1"}, "t/1 t/5"},
		"loaded, with it gone": {[]string{"again t 2", "load t 2 1 5", "live t 2 -5", "complete 2"}, "t/1"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSweeper(t)
			s.dest.refuse = 5
			s.all("live t 1 1 5")
			id := s.lettersNow()[0]
			s.dest.refuse = 0
			s.all(append(one.later, "replay "+id)...)
			s.see(name, one.want)
			if len(s.lettersNow()) > 0 {
				t.Fatal("it is still there")
			}
			if name == "a load that goes on" { // it came before the load: the end removes it, unless it was loaded
				s.all("complete 2")
				s.see("the end", "t/1")
			}
			if left := s.rdb.Keys(context.Background(), "fusion:connect:waiting:*").Val(); len(left) > 0 && one.want == "t/1" {
				t.Fatal(left)
			}
		})
	}
}

// A letter without keys: nobody knows what came later.
func TestLetterThatNeedsForce(t *testing.T) {
	s := newSweeper(t)
	m := contract.Message{Format: 2, Type: contract.TypeRows, SchemaID: 7, SourceSchema: "s", SourceTable: "t", DestSchema: "D", DestTable: "t", PrimaryKeys: []string{"id"}, Epoch: 1,
		Events: []contract.Event{{Op: "INSERT", PK: []byte(`{"id":5}`), After: []byte(`{"id":5}`)}, {Op: "INSERT", PK: []byte(`{}`), After: []byte(`{"id":6}`)}}}
	s.add(string(marshal(m)))
	s.all()
	s.add("{broken")
	s.all()
	s.see("the good row", "t/5")
	ids := s.lettersNow()
	if len(ids) != 2 {
		t.Fatal(ids)
	}
	task := s.rdb.XRange(context.Background(), "fusion:connect:dead:c", ids[0], ids[0]).Val()[0].Values["task"].(string)
	if strings.Contains(task, `"id":5`) || !strings.Contains(task, `"id":6`) {
		t.Fatal("only the bad row must wait: ", task)
	}
	s.all("replay "+ids[0], "replay "+ids[1])
	if got := s.lettersNow(); fmt.Sprint(got) != fmt.Sprint(ids) {
		t.Fatal(got)
	}
	s.all("force "+ids[0], "force "+ids[1])
	if got := s.lettersNow(); len(got) != 2 || got[0] != ids[1] { // still without a key, still broken
		t.Fatal(got)
	}
}

// Killed at every call while letters are sent again.
func TestReplayKilledAnywhere(t *testing.T) {
	for _, after := range []bool{false, true} {
		for at, died := 1, true; died; at++ {
			s := newSweeper(t)
			s.dest.refuse = 5
			s.all("live t 1 1 5", "live u 1 5")
			ids := s.lettersNow()
			s.dest.refuse, s.dest.calls, s.dest.failAt, s.dest.after = 0, 0, at, after
			s.send("replay "+ids[0], "live t 1 -5 7", "replay "+ids[1])
			_ = s.run()
			if died = s.dest.dead; died {
				s.dest.dead = false
				s.all()
			}
			s.see(fmt.Sprint("killed at ", at, after), "t/1 t/7 u/5")
			if len(s.lettersNow()) > 0 {
				t.Fatal("letters are left")
			}
		}
	}
}
