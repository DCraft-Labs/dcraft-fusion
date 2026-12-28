package files

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect/files/feedtest"
)

// order is one record: a number of 6 digits, a text of 4 characters, and an amount in packed form.
func order(id, cents int) string {
	var out strings.Builder
	for _, c := range fmt.Sprintf("%06d", id) {
		out.WriteByte(0xf0 + byte(c-'0'))
	}
	out.WriteString("\xc1\xc2\x40\x40") // AB
	packed := fmt.Sprintf("%07dc", cents)
	for i := 0; i < len(packed); i += 2 {
		var b byte
		_, _ = fmt.Sscanf(packed[i:i+2], "%02x", &b)
		out.WriteByte(b)
	}
	return out.String()
}

var mainframeSet = map[string]any{"tables": "orders = in/*", "format": formatMainframe, "key_fields": "orders: order_no",
	"copybooks": "[orders]\n01 ORDER-REC.\n   05 ORDER-NO PIC 9(6).\n   05 KIND PIC X(4).\n   05 AMOUNT PIC S9(5)V99 COMP-3.\n"}

func TestMainframeFiles(t *testing.T) {
	b := newBucket("files_test_mf")
	var text strings.Builder
	for i := range 1200 {
		text.WriteString(order(i, i*100+5))
	}
	b.put("in/D241226", text.String(), time.Now().Add(-time.Hour))
	run := feedtest.New(t, "files_test_mf", tableSchema, mainframeSet, "orders")
	run.Start()
	run.Wait("the load", func() bool { return run.Loads() == 1 })
	rows := run.Rows("orders")
	if len(rows) != 1200 || rows[`{"order_no":7}`] != `{"amount":"7.05","kind":"AB","order_no":7}` {
		t.Fatal(len(rows), rows[`{"order_no":7}`])
	}
	run.Stop()
	var packed bytes.Buffer
	z := gzip.NewWriter(&packed)
	_, _ = z.Write([]byte(order(7, 999) + order(5000, 1)))
	_ = z.Close()
	b.put("in/D241227.gz", packed.String(), time.Now())
	run.Start()
	run.Wait("the next day", func() bool {
		rows := run.Rows("orders")
		return len(rows) == 1201 && strings.Contains(rows[`{"order_no":7}`], `"9.99"`)
	})
	if e := run.Errors(); e != "" {
		t.Fatal(e)
	}
}

func TestMainframeFilesThatDoNotFit(t *testing.T) {
	for name, c := range map[string]struct{ file, want string }{
		"sent as text": {strings.Repeat("000123AB  9999", 10), "are no numbers"},
		"cut off":      {order(1, 1) + order(2, 2)[:5], "ends inside record 2"},
	} {
		kind := "files_test_mf_" + strings.ReplaceAll(name, " ", "_")
		b := newBucket(kind)
		b.put("in/a", c.file, time.Now())
		run := feedtest.New(t, kind, tableSchema, mainframeSet, "orders")
		run.Start()
		run.Wait("an error", func() bool { return run.Errors() != "" })
		if e := run.Errors(); !strings.Contains(e, "in/a") || !strings.Contains(e, c.want) || strings.Contains(e, "000123") {
			t.Errorf("%s: %s", name, e)
		}
		if n := len(run.Rows("orders")); name == "sent as text" && n != 0 {
			t.Errorf("%d rows of nonsense were sent", n)
		}
	}
}
