package sqlserver

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"dcraft/platform/internal/connect/sqlserver/copytest"
)

// TestLiveSpeed tells how fast changes that SQL Server has already captured get into Redis.
// CONNECT_TEST_SPEED=1000000 is the number of rows, in transactions of 100,000 and of 10.
func TestLiveSpeed(t *testing.T) {
	rows, _ := strconv.Atoi(os.Getenv("CONNECT_TEST_SPEED"))
	if rows == 0 {
		t.Skip("CONNECT_TEST_SPEED is not set")
	}
	l, settings := newLab(t)
	settings["username"] = settings["owner"]
	opt, err := redis.ParseURL(os.Getenv("CONNECT_TEST_REDIS"))
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(opt)
	defer rdb.Close()
	for _, each := range []int{100_000, 10} {
		n := rows
		if each == 10 {
			n = rows / 10
		}
		l.fresh("speed", "id int PRIMARY KEY, name nvarchar(200), price decimal(12,2), note nvarchar(200)")
		c := &copytest.Copy{T: t, Kind: "sqlserver", Settings: settings, Tables: []string{"dbo.speed"}}
		c.Start()
		from, out := "-", 0
		read := func() int {
			for {
				list, err := rdb.XRangeN(context.Background(), "fusion:connect:stream:c", from, "+", 200).Result()
				if err != nil {
					t.Fatal(err)
				}
				for _, m := range list {
					out += events(m.Values["task"].(string))
					from = "(" + m.ID
				}
				if len(list) < 200 {
					return out
				}
			}
		}
		l.do("INSERT dbo.speed VALUES (0, N'first', 0, N'')")
		for read() < 1 {
			time.Sleep(200 * time.Millisecond)
		}
		c.Stop()
		l.do(fmt.Sprintf(`SET NOCOUNT ON; DECLARE @a int = 1; WHILE @a <= %d BEGIN
INSERT dbo.speed SELECT @a+k, CONCAT(N'customer ',@a+k,N' x'), @a+k+0.25, CONCAT(N'note ',@a+k) FROM (SELECT TOP (%d) ROW_NUMBER() OVER (ORDER BY (SELECT 1))-1 k FROM sys.all_columns a CROSS JOIN sys.all_columns b) x; SET @a += %d END`, n, each, each))
		for got := 0; got < n; time.Sleep(500 * time.Millisecond) {
			if err := l.db.QueryRow("SELECT COUNT(*) - 1 FROM cdc.dbo_speed_CT WITH (NOLOCK)").Scan(&got); err != nil {
				t.Fatal(err)
			}
		}
		before, begin := read(), time.Now()
		c.Resume()
		for read() < before+n && time.Since(begin) < 3*time.Minute {
			time.Sleep(50 * time.Millisecond)
		}
		t.Logf("%d rows in transactions of %d: %.0f rows/s", n, each, float64(n)/time.Since(begin).Seconds())
		c.Stop()
	}
}

func events(task string) (n int) {
	for i := 0; i+6 < len(task); i++ {
		if task[i:i+6] == `{"op":` {
			n++
		}
	}
	return n
}
