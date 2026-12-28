package outside

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// An account that cannot see everything must be refused, not believed.
func TestLiveRights(t *testing.T) {
	ctx := context.Background()
	for kind, c := range map[string]struct {
		setup []string
		steps [][2]string // what the administrator does, and what the check then says; "" is no objection
	}{
		"postgres": {
			[]string{"DROP TABLE IF EXISTS er_rights", "DROP ROLE IF EXISTS er_limited", "CREATE ROLE er_limited LOGIN PASSWORD 'only-for-this-test'",
				"CREATE TABLE er_rights (id int PRIMARY KEY, mail text)", "GRANT SELECT ON er_rights TO er_limited"},
			[][2]string{{"SELECT 1", "needs SELECT and DELETE"}, {"GRANT DELETE ON er_rights TO er_limited", ""}, {"ALTER TABLE er_rights ENABLE ROW LEVEL SECURITY", "row level security"},
				{"ALTER ROLE er_limited BYPASSRLS", ""}},
		},
		"mysql": {
			[]string{"DROP TABLE IF EXISTS er_rights", "DROP USER IF EXISTS er_limited", "CREATE USER er_limited IDENTIFIED BY 'only-for-this-test'",
				"CREATE TABLE er_rights (id int PRIMARY KEY, mail varchar(80))", "GRANT SELECT, DELETE ON er_rights TO er_limited"},
			[][2]string{{"SELECT 1", "SELECT on the whole database"}, {"GRANT SELECT ON erasing.* TO er_limited", ""}},
		},
	} {
		t.Run(kind, func(t *testing.T) {
			p := livePlace(t, kind)
			s, err := open(ctx, p)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			do := func(q string) {
				t.Helper()
				if _, err := s.(*sqlSystem).db.ExecContext(ctx, q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			for _, q := range c.setup {
				do(q)
			}
			var login map[string]any
			if err := json.Unmarshal(p.Login, &login); err != nil {
				t.Fatal(err)
			}
			login["username"], login["password"] = "er_limited", "only-for-this-test"
			own := *p
			own.Login, _ = json.Marshal(login)
			own.Items = []item{{Name: "er_rights", Column: "mail"}}
			for _, step := range c.steps {
				do(step[0])
				l, err := open(ctx, &own)
				if err != nil {
					t.Fatal(err)
				}
				_, err = l.Check(ctx)
				l.Close()
				if (step[1] == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), step[1]) {
					t.Errorf("after %q: %v, want %q", step[0], err, step[1])
				}
			}
		})
	}
}
