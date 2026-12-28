package connect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/cespare/xxhash/v2"
	"github.com/redis/go-redis/v9"

	"dcraft/platform/internal/contract"
)

// What cannot be written is set aside as a letter, until a person sends it again or throws it away:
//
//	fusion:connect:dead:<conn>            stream: task (a message with only the rows concerned), table,
//	                                      reason, entry (where it came from), keys (hashes, when known)
//	fusion:connect:waiting:<conn>:<table> hash: key to "<letter> <entry>", while the letter holds the
//	                                      newest value of that key
//
// Everything newer that arrives for a key, also its deletion, takes the key out of the hash. So a
// letter that is sent again never replaces a newer row. The control plane reads both
// (services/platform/connect_letters.py), and transform-worker/postgres_letters.py keeps the same.

func (d *delivery) deadKey() string { return "fusion:connect:dead:" + d.conn }
func (d *delivery) waitingKey(ref string) string {
	return "fusion:connect:waiting:" + d.conn + ":" + ref
}

func keyHash(key []any) string { return strconv.FormatUint(xxhash.Sum64(marshal(key)), 16) }

// kept is a row, and the change it was made from.
type kept struct {
	row   Row
	from  *entry
	event *contractEvent
}

// put writes rows. When the destination refuses their content, it finds the bad ones.
func (d *delivery) put(ctx context.Context, t *Target, rows []Row) error {
	if len(rows) == 0 {
		return nil
	}
	err := d.dest.Apply(ctx, t, rows)
	if err == nil {
		return nil
	}
	if !isBadRow(err) {
		return fmt.Errorf("writing to %s: %w", t.ref(), err)
	}
	if len(rows) > 1 {
		half := len(rows) / 2
		return errors.Join(d.put(ctx, t, rows[:half]), d.put(ctx, t, rows[half:]))
	}
	return d.rowAside(ctx, t, rows[0].Key, err)
}

// rowAside sets the change aside that a row was made from.
func (d *delivery) rowAside(ctx context.Context, t *Target, key []any, why error) error {
	o, ok := d.last[keyText(key)]
	if !ok {
		return fmt.Errorf("a row of %s was refused, but its change is not known: %w", t.ref(), why)
	}
	return d.changesAside(ctx, *o.from, []contractEvent{*o.event}, []string{keyHash(key)}, why)
}

func (d *delivery) changesAside(ctx context.Context, e entry, events []contractEvent, keys []string, why error) error {
	m := e.msg
	m.Events = events
	return d.letter(ctx, e.id, string(marshal(m)), strings.ToLower(m.DestSchema+"."+m.DestTable), keys, why)
}

// letter keeps something that cannot be written until a person handles it.
func (d *delivery) letter(ctx context.Context, entry, raw, table string, keys []string, why error) error {
	if err := d.keepRows(ctx, table, "some of its rows could not be written and were set aside"); err != nil {
		return err
	}
	values := []any{"task", raw, "table", table, "reason", cut(why.Error(), 2000), "entry", entry}
	if len(keys) > 0 {
		values = append(values, "keys", string(marshal(keys)))
	}
	id, err := d.w.Redis.XAdd(ctx, &redis.XAddArgs{Stream: d.deadKey(), Values: values}).Result()
	if err != nil {
		return fmt.Errorf("Redis: %w", err)
	}
	for _, k := range keys {
		if err := d.w.Redis.HSet(ctx, d.waitingKey(table), k, id+" "+entry).Err(); err != nil {
			return fmt.Errorf("Redis: %w", err)
		}
	}
	d.letters = true
	d.counts.aside += int64(len(keys))
	d.alert(ctx, "sink_dead_letter", "critical", "Changes are set aside",
		"Some changes of "+table+" were not written. They wait in the dead letter queue until somebody sends them again or throws them away.", 1)
	return nil
}

// arrived notes that newer values came for these rows.
func (d *delivery) arrived(ctx context.Context, ref string, rows []Row) error {
	if !d.letters || len(rows) == 0 {
		return nil
	}
	keys := make([]string, len(rows))
	for i, r := range rows {
		keys[i] = keyHash(r.Key)
	}
	return d.notWaiting(ctx, ref, keys)
}

func (d *delivery) notWaiting(ctx context.Context, ref string, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	if err := d.w.Redis.HDel(ctx, d.waitingKey(ref), keys...).Err(); err != nil {
		return fmt.Errorf("Redis: %w", err)
	}
	return nil
}

// allArrived is for a table that was emptied, or loaded completely from the entry since on. "" is now.
func (d *delivery) allArrived(ctx context.Context, ref, since string) error {
	if !d.letters {
		return nil
	}
	if since == "" {
		return d.w.Redis.Del(ctx, d.waitingKey(ref)).Err()
	}
	all, err := d.w.Redis.HGetAll(ctx, d.waitingKey(ref)).Result()
	if err != nil {
		return fmt.Errorf("Redis: %w", err)
	}
	var old []string
	for k, v := range all {
		if _, entry, _ := strings.Cut(v, " "); earlier(entry, since) {
			old = append(old, k)
		}
	}
	return d.notWaiting(ctx, ref, old)
}

// replay sends a letter again. It comes through the connection's own stream, so nothing newer is
// written meanwhile.
func (d *delivery) replay(ctx context.Context, e entry) error {
	var ask struct {
		Letter string `json:"letter"`
		Force  bool   `json:"force"` // also when it is not known whether something newer was written
	}
	if err := json.Unmarshal([]byte(e.raw), &ask); err != nil || ask.Letter == "" {
		return nil
	}
	found, err := d.w.Redis.XRangeN(ctx, d.deadKey(), ask.Letter, ask.Letter, 1).Result()
	if err != nil {
		return fmt.Errorf("Redis: %w", err)
	}
	if len(found) == 0 {
		return nil // it was sent or thrown away already
	}
	text := func(name string) string { s, _ := found[0].Values[name].(string); return s }
	again := entry{id: text("entry"), again: true}
	if again.id == "" {
		again.id = "0-0"
	}
	if err := json.Unmarshal([]byte(text("task")), &again.msg); err != nil || again.msg.Format != 2 || again.msg.Type != contract.TypeRows {
		d.log.Warn("a letter cannot be sent again", "letter", ask.Letter)
		return nil // the control plane does not offer it
	}
	var keys []string
	_ = json.Unmarshal([]byte(text("keys")), &keys)
	if !ask.Force && len(keys) != len(again.msg.Events) {
		d.log.Warn("a letter was not sent again, because newer values may have been written", "letter", ask.Letter)
		return nil
	}
	ref := text("table")
	if !ask.Force {
		mine, err := d.waitingFor(ctx, ref, ask.Letter, keys)
		if err != nil {
			return err
		}
		all := again.msg.Events
		again.msg.Events = nil
		for i, k := range keys {
			if mine[k] {
				again.msg.Events = append(again.msg.Events, all[i])
			}
		}
		d.log.Info("a letter is sent again", "letter", ask.Letter, "rows", len(again.msg.Events), "left_out", len(all)-len(again.msg.Events))
	}
	if len(again.msg.Events) > 0 {
		d.letters = true
		if err := d.apply(ctx, []entry{again}); err != nil {
			return err
		}
	}
	// Only now: a kill before this sends it again. Rows that were refused again wait in another letter.
	mine, err := d.waitingFor(ctx, ref, ask.Letter, keys)
	if err != nil {
		return err
	}
	if err := d.notWaiting(ctx, ref, slices.Collect(maps.Keys(mine))); err != nil {
		return err
	}
	return d.w.Redis.XDel(ctx, d.deadKey(), ask.Letter).Err()
}

// waitingFor gives those of the keys whose newest value is in the letter.
func (d *delivery) waitingFor(ctx context.Context, ref, letter string, keys []string) (map[string]bool, error) {
	mine := map[string]bool{}
	if len(keys) == 0 {
		return mine, nil
	}
	all, err := d.w.Redis.HMGet(ctx, d.waitingKey(ref), keys...).Result()
	if err != nil {
		return nil, fmt.Errorf("Redis: %w", err)
	}
	for i, v := range all {
		text, _ := v.(string)
		if id, _, _ := strings.Cut(text, " "); id == letter {
			mine[keys[i]] = true
		}
	}
	return mine, nil
}

func (d *delivery) alert(ctx context.Context, kind, severity, title, message string, count int) {
	in := map[string]any{"connection_id": d.conn, "alert_type": kind, "severity": severity, "title": title, "message": message,
		"context": map[string]any{"count": count}}
	if _, err := d.w.CP.Do(ctx, http.MethodPost, "/lake/alerts", nil, in, nil); err != nil {
		d.log.Error("alert not delivered", "kind", kind, "err", err)
	}
}
