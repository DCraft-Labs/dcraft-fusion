package speedtest

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	ora "github.com/sijms/go-ora/v2"

	"dcraft/platform/internal/connect"
	_ "dcraft/platform/internal/connect/oracle"
)

// TestSpeedOracle needs an Oracle database as the live tests of the source do: SPEED_ORACLE=<JSON file with the
// settings>. The rows are written first and then read from the log, so that the writing is not measured.
func TestSpeedOracle(t *testing.T) {
	n, path := wanted(t), os.Getenv("SPEED_ORACLE")
	if path == "" {
		t.Skip("SPEED_ORACLE is not set")
	}
	raw, err := os.ReadFile(path)
	ok(t, err)
	set := map[string]any{}
	ok(t, json.Unmarshal(raw, &set))
	s := connect.Settings(set)
	db, err := sql.Open("oracle", ora.BuildUrl(s.Str("host"), s.Int("port", 1521), s.Str("owner_service"), s.Str("owner"), s.Str("password"), nil))
	ok(t, err)
	defer db.Close()
	do := func(q string) {
		if _, err := db.Exec(q); err != nil {
			t.Errorf("%.100s: %v", q, err)
		}
	}
	owner := strings.ToUpper(s.Str("owner"))
	for _, way := range []struct{ name, change string }{
		{"new rows", `INSERT INTO SPEED_ROWS SELECT (i - 1) * 10000 + LEVEL, 'customer ' || LEVEL, LEVEL + 0.25, 'note ' || LEVEL, SYSTIMESTAMP FROM DUAL CONNECT BY LEVEL <= 10000`},
		{"changed rows", `UPDATE SPEED_ROWS SET PRICE = PRICE + 1 WHERE ID > (i - 1) * 10000 AND ID <= i * 10000`},
	} {
		t.Run(way.name, func(t *testing.T) {
			if way.name == "new rows" {
				_, _ = db.Exec("DROP TABLE SPEED_ROWS PURGE")
				do("CREATE TABLE SPEED_ROWS(ID NUMBER(18) PRIMARY KEY, NAME VARCHAR2(60), PRICE NUMBER(14,2), NOTE VARCHAR2(100), AT TIMESTAMP(6))")
				time.Sleep(4 * time.Second) // Oracle can only look back to a time when the table was there
			}
			run(t, "oracle", owner, "SPEED_ROWS", n, set, func() {
				at := time.Now()
				do(fmt.Sprintf("BEGIN FOR i IN 1 .. %d LOOP %s; COMMIT; END LOOP; END;", n/10000, way.change))
				t.Logf("written in %.1f s", time.Since(at).Seconds())
			})
		})
	}
}
