package lake

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	// The control plane holds a file in memory while it looks into it. Lists of files are far smaller than this.
	mostFile = 256 << 20
	tableAge = time.Minute
)

// fileQuestion names one file of one table. The settings of the destination come from the control plane's own
// records and never from the question.
type fileQuestion struct {
	DestinationID string `json:"destination_id"`
	Table         string `json:"table"` // schema.table
	File          string `json:"file"`
}

// refusal is an answer in our own words.
type refusal struct {
	status int
	text   string
}

func (r refusal) Error() string { return r.text }

// tables are kept for a moment: one look at a table asks for many of its files.
type tables struct {
	lake *Lake
	mu   sync.Mutex
	kept map[[2]string]keptTable
}

type keptTable struct {
	table *Table
	at    time.Time
}

func (t *tables) get(ctx context.Context, q fileQuestion, fresh bool) (*Table, error) {
	key := [2]string{q.DestinationID, q.Table}
	t.mu.Lock()
	for k, v := range t.kept {
		if time.Since(v.at) >= tableAge {
			delete(t.kept, k)
		}
	}
	found, ok := t.kept[key]
	t.mu.Unlock()
	if ok && !fresh {
		return found.table, nil
	}
	tbl, err := t.lake.Table(ctx, q.DestinationID, q.Table)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	t.kept[key] = keptTable{tbl, time.Now()}
	t.mu.Unlock()
	return tbl, nil
}

// open finds the file, if it is one of the table's own and the table is in the storage of this installation.
func (t *tables) open(ctx context.Context, q fileQuestion) (io.ReadCloser, int64, error) {
	tbl, err := t.get(ctx, q, false)
	if err == nil && !Within(tbl.Location(), q.File) { // the table may have been made anew
		tbl, err = t.get(ctx, q, true)
	}
	switch {
	case errors.Is(err, ErrNoTable):
		return nil, 0, refusal{http.StatusNotFound, "The table does not exist in the lake yet."}
	case err != nil:
		return nil, 0, err
	case !tbl.Settings.installation:
		return nil, 0, refusal{http.StatusForbidden, "The destination does not use the storage of this installation. Enter its storage keys in the destination."}
	case !Within(tbl.Location(), q.File):
		return nil, 0, refusal{http.StatusForbidden, "The table names files outside its own folder, so they are not read."}
	}
	store, err := tbl.FS(ctx)
	if err != nil {
		return nil, 0, err
	}
	f, err := store.Open(ctx, q.File)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, refusal{http.StatusNotFound, "The table changed while it was looked at."}
	}
	if err != nil {
		return nil, 0, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	if info.Size() > mostFile {
		_ = f.Close()
		return nil, 0, refusal{http.StatusRequestEntityTooLarge, "A file of the copy is too large to look into."}
	}
	return f, info.Size(), nil
}

// FileHandler lets the control plane read the files of tables in this installation's storage, to compare copies with
// their sources. The control plane has no storage keys and gets none here: it can only read, one table at a time.
func FileHandler(l *Lake, token string) http.Handler {
	known := &tables{lake: l, kept: map[[2]string]keptTable{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("POST /v1/lake/file", func(w http.ResponseWriter, r *http.Request) {
		if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Worker-Token")), []byte(token)) != 1 {
			http.Error(w, "not allowed", http.StatusUnauthorized)
			return
		}
		var q fileQuestion
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&q); err != nil || q.DestinationID == "" || q.Table == "" || q.File == "" {
			http.Error(w, "the request is not valid", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		defer cancel()
		f, size, err := known.open(ctx, q)
		if err != nil {
			answer := refusal{http.StatusBadGateway, "The storage or the catalog did not give the file."}
			if !errors.As(err, &answer) { // its text can hold addresses and names
				slog.Warn("a file for the control plane could not be read", "destination", q.DestinationID, "table", q.Table, "err", err)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(answer.status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": answer.text})
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10)) // so that a file cut off halfway is noticed
		if _, err := io.Copy(w, f); err != nil {
			slog.Warn("a file for the control plane was cut off", "destination", q.DestinationID, "table", q.Table, "err", err)
		}
	})
	return mux
}
