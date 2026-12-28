package mqtt

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
)

func settings(more map[string]any) connect.Settings {
	set := connect.Settings{"host": "broker.example.com", "topics": "temps = plant/{site}/temperature/{sensor}\nstate = machines/+/state/#"}
	for k, v := range more {
		set[k] = v
	}
	return set
}

func TestTopics(t *testing.T) {
	s, err := parse(settings(nil))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(s.filters(), " "); got != "plant/+/temperature/+ machines/+/state/#" {
		t.Fatal(got)
	}
	named, ok := s.topics[0].fits("plant/pune/temperature/7")
	if !ok || named["site"] != "pune" || named["sensor"] != "7" {
		t.Fatal(named, ok)
	}
	for _, not := range []string{"plant/pune/temperature", "plant/pune/temperature/7/x", "plant/pune/humidity/7"} {
		if _, ok := s.topics[0].fits(not); ok {
			t.Error(not)
		}
	}
	for _, fits := range []string{"machines/1/state", "machines/1/state/door/2"} {
		if _, ok := s.topics[1].fits(fits); !ok {
			t.Error(fits)
		}
	}
	all, _ := topicOf("all", "#")
	if _, ok := all.fits("$SYS/broker/uptime"); ok {
		t.Error("the topics of the broker itself are not for #")
	}
	for name, bad := range map[string]map[string]any{
		"overlap":             {"topics": "a = plant/#\nb = plant/x/temperature"},
		"+ and {name}":        {"topics": "a = plant/x+/t"},
		"usable column name":  {"topics": "a = plant/{_topic}"},
		"shared":              {"topics": "a = $share/g/plant"},
		"not a table":         {"key_fields": "nothing: id"},
		"only helps":          {"time_fields": "temps: ts"},
		"between 1 and 65535": {"port": 70000},
		"PEM":                 {"ca_certificate": "x"},
		"cannot be a key":     {"key_fields": "temps: _received"},
	} {
		if _, err := parse(settings(bad)); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
	a, _ := parse(settings(map[string]any{"client_id": "plant-1"}))
	b, _ := parse(settings(nil))
	if a.login.clientID != "plant-1" || b.login.clientID != "" || len(b.aside().clientID) > 23 || b.aside().clientID == b.aside().clientID {
		t.Fatal(a.login.clientID, b.login.clientID, b.aside().clientID)
	}
}

func TestMessages(t *testing.T) {
	s, err := parse(settings(map[string]any{"key_fields": "temps: site, sensor", "time_fields": "temps: at"}))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	got := func(table int, topic, payload string) (map[string]any, built, error) {
		b, ok, err := s.message(s.topics[table], publish{topic: topic, payload: []byte(payload)}, now, 7)
		if !ok {
			t.Fatal(topic, "does not fit")
		}
		out := map[string]any{}
		if err == nil {
			err = json.Unmarshal(b.Value, &out)
		}
		return out, b, err
	}
	row, b, err := got(0, "plant/pune/temperature/7", `{"value":21.50,"at":1772359200}`)
	if err != nil || row["site"] != "pune" || row["sensor"] != "7" || row["_topic"] != "plant/pune/temperature/7" || b.measured != 1772359200000 ||
		!strings.Contains(string(b.Value), `"value":21.50`) { // numbers stay as they were written
		t.Fatal(row, b.measured, err)
	}
	for _, bad := range []string{`{"value":1}`, `21.5`, `{"at":"yesterday"}`} {
		if _, _, err := got(0, "plant/pune/temperature/7", bad); err == nil || !strings.Contains(err.Error(), "time in the field at") {
			t.Error(bad, err)
		}
	}
	for payload, want := range map[string]any{"21.5": 21.5, "ON": "ON", "true": true, `"a"`: "a", "21.5 C": "21.5 C", "[1]": []any{1.0}} {
		row, b, err := got(1, "machines/1/state", payload)
		if err != nil || b.binary || jsonOf(row["value"]) != jsonOf(want) {
			t.Error(payload, row, err)
		}
	}
	if row, b, _ := got(1, "machines/1/state", "\xff\x00"); !b.binary || row["value"] != "/wA=" {
		t.Error(row, b.binary)
	}
	for text, want := range map[string]int64{`1772359200`: 1772359200000, `1772359200123`: 1772359200123,
		`"2026-03-01T10:00:00Z"`: 1772359200000, `"2026-03-01 10:00:00"`: 1772359200000} {
		if at, ok := measured(json.RawMessage(text)); !ok || at != want {
			t.Error(text, at, ok)
		}
	}
}

func jsonOf(v any) string {
	out, _ := json.Marshal(v)
	return string(out)
}
