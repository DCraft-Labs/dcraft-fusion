package mqtt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"

	"dcraft/platform/internal/connect/kafka"
	"dcraft/platform/internal/connect/spread"
)

// prepared is what can be done for a message without knowing the ones before it.
type prepared struct {
	mark  string
	topic *topic // nil: nobody wants the message
	built
	read kafka.Read
	err  error
}

// prepare reads the messages of a batch on several processors.
func (r *reader) prepare(ctx context.Context, batch []publish) []prepared {
	now, first := time.Now(), int64(r.st.Run)<<40|r.seq
	r.seq += int64(len(batch))
	out := make([]prepared, len(batch))
	spread.Each(len(batch), 100, func(i int) {
		one, m := &out[i], batch[i]
		one.mark = fingerprint([]byte(m.topic), m.payload)
		if len(m.payload) == 0 {
			return
		}
		for k, t := range r.topics {
			if !slices.Contains(r.names, t.name) {
				continue
			}
			var ok bool
			if one.built, ok, one.err = r.message(t, m, now, first+int64(i)+1); !ok {
				continue
			}
			if one.topic = &r.topics[k]; one.err == nil {
				one.read = r.rows.Decode(ctx, t.name, []kafka.Message{one.Message})[0]
			}
			return
		}
	})
	return out
}

// built is one message as a row will be made from it.
type built struct {
	kafka.Message
	measured int64 // by the time field, in ms; 0: none
	binary   bool
}

// message turns a publication into a row of a table. ok says that the topic belongs to the table.
func (s *source) message(t topic, m publish, at time.Time, seq int64) (built, bool, error) {
	var out built
	named, ok := t.fits(m.topic)
	if !ok {
		return out, false, nil
	}
	object := map[string]json.RawMessage{}
	text := bytes.TrimSpace(m.payload)
	switch {
	case len(text) > 0 && text[0] == '{' && json.Valid(text):
		if err := json.Unmarshal(text, &object); err != nil {
			return out, true, err
		}
	case json.Valid(text) && utf8.Valid(text):
		object[colValue] = json.RawMessage(text)
	case utf8.Valid(m.payload):
		object[colValue] = quoted(string(m.payload)) // such as ON or 21.5 C
	default:
		object[colValue], out.binary = quoted(base64.StdEncoding.EncodeToString(m.payload)), true
	}
	if field := s.times[t.name]; field != "" {
		when, ok := measured(object[field])
		if !ok {
			return out, true, fmt.Errorf("a message of %s has no time in the field %s", m.topic, field)
		}
		out.measured = when
	}
	object[colTopic] = quoted(m.topic)
	for column, value := range named {
		object[column] = quoted(value)
	}
	for _, key := range s.keys[t.name] {
		if v, ok := object[key]; !ok || string(v) == "null" {
			return out, true, fmt.Errorf("a message of %s has no value in the key field %s", m.topic, key)
		}
	}
	if len(s.keys[t.name]) > 0 {
		object[colReceived] = quoted(at.UTC().Format(time.RFC3339Nano))
	}
	value, err := json.Marshal(object)
	if err != nil {
		return out, true, err
	}
	out.Message = kafka.Message{Value: value, At: at, Name: "a message of " + m.topic,
		Position: map[string]any{colReceived: at.UTC().Format(time.RFC3339Nano), colSeq: seq}}
	return out, true, nil
}

func quoted(text string) json.RawMessage {
	out, _ := json.Marshal(text)
	return out
}

// measured reads a time as sensors write it: RFC 3339 text, or seconds or milliseconds since 1970.
func measured(raw json.RawMessage) (int64, bool) {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05"} {
			if at, err := time.Parse(layout, text); err == nil {
				return at.UnixMilli(), true
			}
		}
		return 0, false
	}
	n, err := strconv.ParseFloat(string(raw), 64)
	if err != nil || n <= 0 || math.IsInf(n, 0) {
		return 0, false
	}
	if n < 1e11 { // seconds
		n *= 1000
	}
	return int64(n), true
}

func fingerprint(parts ...[]byte) string {
	sum := sha256.New()
	for _, p := range parts {
		sum.Write(p)
		sum.Write([]byte{0})
	}
	return hex.EncodeToString(sum.Sum(nil)[:12])
}
