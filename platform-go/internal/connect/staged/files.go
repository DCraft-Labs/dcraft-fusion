package staged

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"gocloud.dev/blob"
	"gocloud.dev/gcerrors"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse"
)

// Bucket is where the batches wait until the warehouse has read them. They are deleted right after that. What a
// killed service left is deleted by the next one, when it is a day old.
type Bucket struct {
	Open         func() (*blob.Bucket, error)
	Name, Folder string
	b            *blob.Bucket
	swept        time.Time
}

const batches = "cdc-connect-batch-"

var folders = regexp.MustCompile(`^[A-Za-z0-9_.=-]+(/[A-Za-z0-9_.=-]+)*$`)

// BucketOf reads the settings that every destination with such a bucket has.
func BucketOf(ctx context.Context, s connect.Settings, region string) (*Bucket, error) {
	if err := s.Need("bucket"); err != nil {
		return nil, err
	}
	name, folder := s.Str("bucket"), strings.Trim(s.Str("folder"), "/")
	if !folders.MatchString(name) || strings.Contains(name, "/") || folder != "" && (!folders.MatchString(folder) || strings.Contains("/"+folder+"/", "/../")) {
		return nil, connect.Fatal(errors.New("the bucket and the folder may only have letters, numbers, _, -, = and dots between slashes"))
	}
	open, err := warehouse.S3{Bucket: name, Region: region, SignIn: s.Str("sign_in"), KeyID: s.Str("access_key_id"), Secret: s.Str("secret_access_key")}.Open(ctx)
	if err != nil {
		return nil, err
	}
	return &Bucket{Open: open, Name: name, Folder: folder}, nil
}

func (b *Bucket) at(name string) string {
	if b.Folder == "" {
		return name
	}
	return b.Folder + "/" + name
}

// Address is how the warehouse finds a file.
func (b *Bucket) Address(name string) string { return "s3://" + b.Name + "/" + b.at(name) }

func (b *Bucket) opened() (*blob.Bucket, error) {
	if b.b == nil {
		one, err := b.Open()
		if err != nil {
			return nil, connect.Fatal(errors.New("the settings of the bucket cannot be used"))
		}
		b.b = one
	}
	return b.b, nil
}

// put stores a file under a name that no other file begins with: COPY reads every object that begins with it.
func (b *Bucket) put(ctx context.Context, body []byte) (string, error) {
	one, err := b.opened()
	if err != nil {
		return "", err
	}
	name := batches + uuid.NewString() + ".json.gz"
	return name, wrong("writing to the bucket", one.WriteAll(ctx, b.at(name), body, &blob.WriterOptions{ContentType: "application/gzip"}))
}

func (b *Bucket) remove(ctx context.Context, name string) error {
	one, err := b.opened()
	if err != nil {
		return err
	}
	if err := one.Delete(ctx, b.at(name)); err != nil && gcerrors.Code(err) != gcerrors.NotFound {
		return wrong("deleting from the bucket", err)
	}
	return nil
}

// sweep deletes files that a killed service left behind.
func (b *Bucket) sweep(ctx context.Context, now time.Time) error {
	if now.Sub(b.swept) < time.Hour {
		return nil
	}
	one, err := b.opened()
	if err != nil {
		return err
	}
	var old []string
	for it := one.List(&blob.ListOptions{Prefix: b.at(batches)}); ; {
		o, err := it.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return wrong("listing the bucket", err)
		}
		if now.Sub(o.ModTime) > 24*time.Hour {
			old = append(old, o.Key)
		}
	}
	for _, key := range old {
		if err := one.Delete(ctx, key); err != nil && gcerrors.Code(err) != gcerrors.NotFound {
			return wrong("deleting from the bucket", err)
		}
	}
	if len(old) > 0 {
		slog.Info("files of an ended service were deleted from the bucket", "files", len(old))
	}
	b.swept = now
	return nil
}

func (b *Bucket) close() {
	if b.b != nil {
		_ = b.b.Close()
	}
}

func wrong(doing string, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%s was stopped: %w", doing, err)
	case gcerrors.Code(err) == gcerrors.PermissionDenied || gcerrors.Code(err) == gcerrors.NotFound:
		return connect.Fatal(fmt.Errorf("%s failed: the bucket does not exist, or its sign-in has not the rights to read, write, list and delete there", doing))
	}
	return fmt.Errorf("%s failed: %w", doing, err)
}

// lines writes one JSON object per row: k0, k1 for the keys, c0, c1 for the columns, d for a delete. NULL is left
// out. Every value is text, so that no number loses digits; only nested values stay what they are.
func lines(t *connect.Target, rows []connect.Row, l warehouse.Limits, longest int) ([]byte, error) {
	kinds := make([]connect.Column, len(t.Keys))
	for i, k := range t.Keys {
		kinds[i] = columnOf(t, k)
	}
	var out bytes.Buffer
	zip, _ := gzip.NewWriterLevel(&out, gzip.BestSpeed)
	var line []byte
	add := func(name byte, n int, c connect.Column, v any) error {
		if len(line) > 1 {
			line = append(line, ',')
		}
		line = append(append(strconv.AppendInt(append(line, '"', name), int64(n), 10), '"'), ':')
		if raw, ok := v.(json.RawMessage); ok {
			if bytes.IndexByte(raw, '\n') >= 0 { // one line is one row
				var flat bytes.Buffer
				if err := json.Compact(&flat, raw); err != nil {
					return err
				}
				raw = flat.Bytes()
			}
			line = append(line, raw...)
			return nil
		}
		text, err := json.Marshal(text(c, v, l))
		line = append(line, text...)
		return err
	}
	for _, r := range rows {
		line = append(line[:0], '{')
		for i, v := range r.Key {
			if err := add('k', i, kinds[i], v); err != nil {
				return nil, connect.BadRow(errors.New("a key cannot be written as JSON"))
			}
		}
		if r.Delete {
			line = append(line, `,"d":"true"`...)
		}
		for i, v := range r.Values {
			if v == nil {
				continue
			}
			if err := add('c', i, t.Columns[i], v); err != nil {
				return nil, connect.BadRow(errors.New("a row cannot be written as JSON"))
			}
		}
		if line = append(line, '}', '\n'); len(line) > longest {
			return nil, connect.BadRow(fmt.Errorf("a row is larger than %d MB, the most that one row may have here", longest>>20))
		}
		_, _ = zip.Write(line)
	}
	if err := zip.Close(); err != nil {
		return nil, errors.New("the batch cannot be packed")
	}
	return out.Bytes(), nil
}

func text(c connect.Column, v any, l warehouse.Limits) string {
	switch x := v.(type) {
	case string:
		switch c.Type {
		case connect.Time:
			if n, err := warehouse.Clock(x); err == nil {
				return time.UnixMicro(n).UTC().Format("15:04:05.000000")
			}
		case connect.Decimal:
			if p, s, ok := l.Decimal(c); ok {
				if n, err := warehouse.Unscaled(x, p, s); err == nil {
					return decimal(n, s)
				}
			}
		}
		return x
	case float64:
		switch {
		case math.IsNaN(x):
			return "NaN"
		case math.IsInf(x, 1):
			return "Infinity"
		case math.IsInf(x, -1):
			return "-Infinity"
		}
		bits := 64
		if c.Type == connect.Float {
			bits = 32
		}
		return strconv.FormatFloat(x, 'g', -1, bits)
	case time.Time:
		switch c.Type {
		case connect.Date:
			return x.Format("2006-01-02")
		case connect.Timestamptz:
			return x.UTC().Format("2006-01-02 15:04:05.000000") + "+00"
		}
		return x.Format("2006-01-02 15:04:05.000000")
	case []byte:
		return base64.StdEncoding.EncodeToString(x)
	}
	return fmt.Sprint(v)
}

// decimal writes a number without an exponent, which not every CAST understands.
func decimal(n *big.Int, scale int) string {
	digits := new(big.Int).Abs(n).String()
	if len(digits) <= scale {
		digits = strings.Repeat("0", scale-len(digits)+1) + digits
	}
	if scale > 0 {
		digits = digits[:len(digits)-scale] + "." + digits[len(digits)-scale:]
	}
	if n.Sign() < 0 {
		return "-" + digits
	}
	return digits
}
