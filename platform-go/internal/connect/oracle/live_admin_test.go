package oracle

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/sqlserver/copytest"
)

// admin runs a script in a shell of the database server, as the user that owns Oracle. The
// variable holds the command, such as "docker exec -i <container> bash".
func (l *lab) admin(script string) string {
	l.Helper()
	command := strings.Fields(os.Getenv("CONNECT_TEST_ORACLE_SHELL"))
	if len(command) == 0 {
		l.Skip("CONNECT_TEST_ORACLE_SHELL is not set")
	}
	c := exec.Command(command[0], command[1:]...)
	c.Stdin = strings.NewReader(script)
	out, err := c.CombinedOutput()
	if err != nil || strings.Contains(string(out), "ORA-") {
		l.Fatalf("%v: %s", err, out)
	}
	return string(out)
}

func (l *lab) sys(statements ...string) {
	l.Helper()
	l.admin("sqlplus -s / as sysdba <<'X'\n" + strings.Join(statements, ";\n") + ";\nX\n")
}

// switching makes Oracle begin a new log file every few seconds, until stop is called.
func (l *lab) switching() (stop func()) {
	if os.Getenv("CONNECT_TEST_ORACLE_SHELL") == "" {
		return func() {}
	}
	end, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-end:
				return
			case <-time.After(2 * time.Second):
				l.sys("ALTER SYSTEM SWITCH LOGFILE")
			}
		}
	}()
	return func() { close(end); <-done }
}

func waitStatus(t *testing.T, c *copytest.Copy, words string) {
	t.Helper()
	for end := time.Now().Add(50 * time.Second); time.Now().Before(end); time.Sleep(300 * time.Millisecond) {
		if strings.Contains(strings.Join(c.Status(), "\n"), words) {
			return
		}
	}
	t.Fatalf("nobody was told about %q: %v", words, c.Status())
}

func TestLiveLostLog(t *testing.T) {
	l, settings := newLab(t)
	l.fresh("GONE", "ID NUMBER PRIMARY KEY, V NUMBER", "")
	l.do("INSERT INTO GONE SELECT LEVEL, 0 FROM DUAL CONNECT BY LEVEL <= 3")
	c := &copytest.Copy{T: t, Kind: "oracle", Settings: settings, Tables: l.names("GONE")}
	c.Start()
	c.Expect(l.owner+".GONE", 50*time.Second, l.rows("GONE"))
	c.Stop()
	l.do("DELETE FROM GONE WHERE ID = 1")
	for range 5 { // more than there are online files
		l.sys("ALTER SYSTEM SWITCH LOGFILE", "ALTER SYSTEM CHECKPOINT")
	}
	// The files vanish first, as when somebody deletes them by hand. Then Oracle forgets them too,
	// as after RMAN deleted them.
	l.admin("sqlplus -s / as sysdba <<'X' | grep '^/' | xargs rm -f\nSET PAGES 0 LINES 600\nSELECT NAME FROM V$ARCHIVED_LOG WHERE NAME IS NOT NULL;\nX\n")
	c.Resume()
	waitStatus(t, c, "removed or moved")
	l.sys("EXECUTE SYS.DBMS_BACKUP_RESTORE.RESETCFILESECTION(11)")
	waitStatus(t, c, "archived logs from SCN")
	c.Reload("now")
	c.Stop()
	c.Resume()
	l.do("INSERT INTO GONE VALUES (9, 9)")
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(time.Second) {
		if text := fmt.Sprint(c.Rows(l.owner + ".GONE")); strings.Contains(text, "ID:9") {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("the reload did not run: %v", c.Status())
		}
	}
}

func TestLiveCheck(t *testing.T) {
	l, settings := newLab(t)
	name := strings.ToUpper(fmt.Sprint(settings["username"]))
	check := func(want string) {
		t.Helper()
		src, err := open(context.Background(), connect.Settings(settings))
		if err == nil {
			err = src.Check(context.Background())
			src.Close()
		}
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("got %v, not %q", err, want)
		}
	}
	l.fresh("CHECKED", "ID NUMBER PRIMARY KEY", "")
	check("")
	for _, view := range []string{"V_$DATABASE", "V_$LOG", "V_$ARCHIVED_LOG", "V_$THREAD", "V_$TRANSACTION", "V_$LOGMNR_CONTENTS"} {
		l.sys("REVOKE SELECT ON SYS." + view + " FROM " + name + " CONTAINER=ALL")
		check("GRANT SELECT ON SYS." + view + " TO " + name)
		l.sys("GRANT SELECT ON SYS." + view + " TO " + name + " CONTAINER=ALL")
	}
	l.sys("REVOKE LOGMINING FROM " + name + " CONTAINER=ALL")
	check("GRANT LOGMINING TO " + name)
	l.sys("GRANT LOGMINING TO " + name + " CONTAINER=ALL")
	check("")
	for key, bad := range map[string][2]string{"password": {"wrong", "refused the login"}, "service_name": {"nowhere", "service name"}, "pdb": {"NOWHERE", "pluggable database does not exist"}} {
		right := settings[key]
		settings[key] = bad[0]
		check(bad[1])
		settings[key] = right
	}
	settings["service_name"] = settings["owner_service"]
	check("belongs to the pluggable database")
}

func TestLiveRefused(t *testing.T) {
	l, _ := newLab(t)
	for name, one := range map[string][2]string{
		"NOKEY":                             {"(ID NUMBER)", "no primary key"},
		"NOLOG":                             {"(ID NUMBER PRIMARY KEY)", "ADD SUPPLEMENTAL LOG DATA (PRIMARY KEY) COLUMNS"},
		"UNIQ":                              {"(ID NUMBER NOT NULL UNIQUE)", "ADD SUPPLEMENTAL LOG GROUP"},
		"UNLOG":                             {"(ID NUMBER PRIMARY KEY) NOLOGGING", "NOLOGGING"},
		"LONGCOL":                           {"(ID NUMBER PRIMARY KEY, L LONG)", "LONG"},
		"TZKEY":                             {"(ID TIMESTAMP(6) WITH LOCAL TIME ZONE PRIMARY KEY, L BFILE)", "BFILE"},
		"A_NAME_THAT_IS_LONGER_THAN_THIRTY": {"(ID NUMBER PRIMARY KEY)", "30 bytes"},
	} {
		l.db.Exec("DROP TABLE " + name + " PURGE")
		l.do("CREATE TABLE " + name + one[0])
		got, err := l.s.tables(context.Background(), l.owner, name)
		if err != nil {
			t.Fatal(err)
		}
		if err := got[tableKey(l.owner, name)].usable(l.s); err == nil || !strings.Contains(err.Error(), one[1]) {
			t.Errorf("%s: got %v, not %q", name, err, one[1])
		}
		l.do("DROP TABLE " + name + " PURGE")
	}
}
