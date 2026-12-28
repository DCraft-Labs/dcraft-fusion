package sqlserver

import (
	"testing"
	"time"

	"dcraft/platform/internal/connect/sqlserver/copytest"
)

// TestLiveSpread changes the same rows in many transactions while nobody reads, so that the window is read in parts.
func TestLiveSpread(t *testing.T) {
	l, settings := newLab(t)
	l.fresh("spread", "id int PRIMARY KEY, v nvarchar(50), n int")
	l.fresh("aside", "id int PRIMARY KEY, v nvarchar(50)")
	c := &copytest.Copy{T: t, Kind: "sqlserver", Settings: settings, Tables: []string{"dbo.spread", "dbo.aside"}}
	l.do("INSERT dbo.spread VALUES (0, N'first', 0)", "INSERT dbo.aside VALUES (0, N'first')")
	c.Start()
	c.Expect("dbo.spread", time.Minute, l.rows("spread"))
	c.Stop()
	l.do(`SET NOCOUNT ON; DECLARE @i int = 0; WHILE @i < 120 BEGIN
INSERT dbo.spread SELECT @i*400+k, CONCAT(N'made ', @i), 0 FROM (SELECT TOP 400 ROW_NUMBER() OVER (ORDER BY (SELECT 1)) k FROM sys.all_columns) x;
UPDATE dbo.spread SET v = CONCAT(N'changed ', @i), n = n + 1 WHERE id % 97 = @i % 97;
IF @i % 10 = 5 UPDATE dbo.spread SET id = -id WHERE id BETWEEN @i*400-30 AND @i*400+30 AND id > 0;
IF @i % 7 = 3 DELETE dbo.spread WHERE id % 41 = @i % 41;
INSERT dbo.aside VALUES (@i + 1, N'x');
SET @i += 1 END`)
	c.Resume()
	c.Expect("dbo.spread", time.Minute, l.rows("spread"))
	c.Expect("dbo.aside", time.Minute, l.rows("aside"))
}
