package mqtt

// Against a real broker:
//
//	MQTT_TEST_BROKER=127.0.0.1:18830 MQTT_TEST_PUBLISH="docker exec wtst-mqtt mosquitto_pub -u sensor -P secret" go test ./internal/connect/mqtt
//
// The broker must accept the user "sensor" with the password "secret", without TLS.

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/files/feedtest"
	_ "dcraft/platform/internal/connect/localtest"
)

func live(t *testing.T, version, root string) (map[string]any, func(topic, payload string, more ...string)) {
	t.Helper()
	broker, publisher := os.Getenv("MQTT_TEST_BROKER"), strings.Fields(os.Getenv("MQTT_TEST_PUBLISH"))
	if broker == "" || len(publisher) == 0 {
		t.Skip("MQTT_TEST_BROKER and MQTT_TEST_PUBLISH are not set")
	}
	host, port, _ := net.SplitHostPort(broker)
	number, _ := strconv.Atoi(port)
	set := map[string]any{"host": host, "port": number, "tls": false, "username": "sensor", "password": "secret", "version": version,
		"client_id": "t" + root}
	return set, func(topic, payload string, more ...string) {
		t.Helper()
		args := append(publisher[1:], append([]string{"-q", "1", "-t", root + "/" + topic, "-m", payload}, more...)...)
		if out, err := exec.Command(publisher[0], args...).CombinedOutput(); err != nil {
			t.Fatal(err, string(out))
		}
	}
}

func rows(run *feedtest.Run, table string) []map[string]any {
	var out []map[string]any
	for _, text := range run.Rows(table) {
		row := map[string]any{}
		_ = json.Unmarshal([]byte(text), &row)
		out = append(out, row)
	}
	return out
}

func find(run *feedtest.Run, table, column string, value any) map[string]any {
	for _, row := range rows(run, table) {
		if jsonOf(row[column]) == jsonOf(value) {
			return row
		}
	}
	return nil
}

func TestLive(t *testing.T) {
	for _, version := range []string{"3.1.1", "5"} {
		t.Run(version, func(t *testing.T) {
			root := fmt.Sprintf("v%s%d", strings.ReplaceAll(version, ".", ""), time.Now().UnixNano()%1e8)
			set, send := live(t, version, root)
			set["topics"] = fmt.Sprintf("readings = %s/plant/{site}/{sensor}\nlatest = %s/latest/{sensor}", root, root)
			set["key_fields"], set["time_fields"] = "latest: sensor", "latest: at"
			send("plant/pune/kept", `{"temp":20}`, "-r")
			run := feedtest.New(t, "mqtt", tableSchema, set, "readings", "latest")
			run.Start()
			run.Wait("the retained message as the first load", func() bool { return run.Loads() == 2 && len(run.Rows("readings")) == 1 })

			send("plant/pune/t1", `{"temp":21.5,"unit":"C"}`)
			send("plant/delhi/door", "OPEN")
			send("latest/a", `{"v":1,"at":1772359200}`)
			run.Wait("the messages", func() bool { return len(run.Rows("readings")) == 3 && len(run.Rows("latest")) == 1 })
			if row := find(run, "readings", "sensor", "door"); row["site"] != "delhi" || row["value"] != "OPEN" {
				t.Fatal(row)
			}

			send("latest/a", `{"v":3,"at":1772359400}`)
			send("latest/a", `{"v":2,"at":1772359300}`) // late: must not overwrite
			send("latest/b", `{"v":9,"at":1772359000}`)
			run.Wait("the newest values", func() bool { return len(run.Rows("latest")) == 2 })
			if row := find(run, "latest", "sensor", "a"); jsonOf(row["v"]) != "3" {
				t.Fatal("a late message was applied:", row)
			}

			run.Stop()
			send("plant/pune/while-away", `{"temp":22}`)
			before := run.Events("readings")
			run.Start()
			run.Wait("what was sent while the source did not read", func() bool { return find(run, "readings", "sensor", "while-away") != nil })
			time.Sleep(500 * time.Millisecond)
			if got := run.Events("readings") - before; got != 1 {
				t.Fatal("events after the restart, the retained message must not come again:", got)
			}

			// A message without its key field stops the source. It is not confirmed, so the broker sends it
			// and what followed it again, and nothing is lost when a person lets it be skipped.
			send("plant/pune/before", `{"temp":1}`)
			send("latest/c", `{"v":5}`)
			send("plant/pune/after", `{"temp":2}`)
			run.Wait("the error", func() bool { return strings.Contains(run.Errors(), "no time in the field at") })
			run.Stop()
			run.Set("bad_messages", "warn and skip")
			run.Start()
			run.Wait("the message after the bad one", func() bool { return find(run, "readings", "sensor", "after") != nil })
			if find(run, "readings", "sensor", "before") == nil || len(run.Rows("latest")) != 2 {
				t.Fatal(run.Rows("readings"), run.Rows("latest"))
			}

			run.Crash()
			for i := range 300 {
				send("plant/bulk/"+strconv.Itoa(i), strconv.Itoa(i))
			}
			run.Start()
			run.Wait("300 messages that waited", func() bool { return find(run, "readings", "sensor", "299") != nil })
			if n := len(run.Rows("readings")); n < 300 {
				t.Fatal(n)
			}
		})
	}
}

func TestLiveCheckAndDiscover(t *testing.T) {
	ctx := context.Background()
	root := fmt.Sprintf("d%d", time.Now().UnixNano()%1e8)
	set, send := live(t, "5", root)
	set["topics"] = fmt.Sprintf("readings = %s/{site}\nnothing = %s-other/x", root, root)
	send("pune", `{"temp":20,"ok":true}`, "-r")
	src, err := open(ctx, connect.Settings(set))
	if err != nil {
		t.Fatal(err)
	}
	if err := src.Check(ctx); err != nil {
		t.Fatal(err)
	}
	tables, err := src.Discover(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := jsonOf(tables)
	for _, want := range []string{`"name":"temp"`, `"name":"ok"`, `"name":"site"`, `"keys":["_received","_seq"]`, `"name":"nothing"`} {
		if !strings.Contains(got, want) {
			t.Error(want, "is missing in", got)
		}
	}
	// A second client with the same ID takes the connection, and the first one says why it ended.
	login := src.(*source).login
	login.clientID, login.clean = "same"+root, true
	first, err := dial(ctx, login)
	if err != nil {
		t.Fatal(err)
	}
	defer first.close()
	second, err := dial(ctx, login)
	if err != nil {
		t.Fatal(err)
	}
	defer second.close()
	if err := first.reason(); !connect.IsFatal(err) || !strings.Contains(err.Error(), "same client ID") {
		t.Fatal(err)
	}
	set["password"] = "wrong"
	src, err = open(ctx, connect.Settings(set))
	if err != nil {
		t.Fatal(err)
	}
	if err := src.Check(ctx); err == nil || !connect.IsFatal(err) || !strings.Contains(err.Error(), "did not accept") {
		t.Fatal(err)
	}
}
