package connect

import (
	"bytes"
	"strconv"

	"dcraft/platform/internal/connect/spread"
	"dcraft/platform/internal/contract"
)

// perWorker is the smallest number of rows that is worth a goroutine.
const perWorker = 250

// eventsOf builds the events of many rows on several processors, in the order of the rows.
func eventsOf(rows []Change, keys []string, chosen *choice) ([]contract.Event, error) {
	out, errs := make([]contract.Event, len(rows)), make([]error, len(rows))
	spread.Each(len(rows), perWorker, func(i int) { out[i], errs[i] = eventOf(rows[i], keys, chosen) })
	for _, err := range errs { // the first one in the order of the rows
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// encoded is the JSON of a message. json.Marshal would read every row again that marshal has written already.
func encoded(m contract.Message) string {
	events := m.Events
	m.Events = []contract.Event{}
	raw := marshal(m)
	// Only Loaded comes after the events. Inside a text the quotes would have a backslash.
	mark := []byte(`"events":[`)
	at := bytes.LastIndex(raw, mark) + len(mark)
	size := len(raw)
	for _, e := range events {
		size += len(e.PK) + len(e.After) + 100
	}
	out := append(make([]byte, 0, size), raw[:at]...)
	for i, e := range events {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(append(append(out, `{"op":`...), marshal(e.Op)...), `,"pk":`...)
		if e.PK == nil {
			out = append(out, "null"...)
		}
		out = append(append(out, e.PK...), `,"pos":[`...)
		for n, p := range e.Pos {
			if n > 0 {
				out = append(out, ',')
			}
			out = strconv.AppendUint(out, p, 10)
		}
		out = strconv.AppendInt(append(out, `],"ts":`...), e.TS, 10)
		if len(e.After) > 0 {
			out = append(append(out, `,"after":`...), e.After...)
		}
		out = append(out, '}')
	}
	return string(append(out, raw[at:]...))
}
