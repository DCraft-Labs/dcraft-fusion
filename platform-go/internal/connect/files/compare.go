package files

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
)

// Traits: with named key fields, several files can hold a key, and the newest file wins.
func (s *source) Traits(_ context.Context, w connect.Wanted) (connect.Traits, error) {
	if _, err := s.o.table(w.Name); err != nil {
		return connect.Traits{}, err
	}
	return connect.Traits{Repeats: len(s.o.keys[w.Name]) > 0, Forgets: "rows of files that were deleted from the storage stay in the copy"}, nil
}

// listing is which files a table had, and in which version.
type listing struct {
	table string
	files []listed
}

func (s *source) Mark(ctx context.Context, w connect.Wanted) (connect.Mark, error) {
	p, err := s.o.table(w.Name)
	if err != nil {
		return nil, err
	}
	m := &listing{table: w.Name}
	err = s.each(ctx, p, func(o object) error {
		m.files = append(m.files, listed{id: idOf(o.Name), ver: versionOf(o), modified: o.Modified.UnixMilli()})
		return nil
	})
	return m, err
}

func (m *listing) String() string { return fmt.Sprintf("%d files", len(m.files)) }

func (m *listing) Passed(_ context.Context, raw json.RawMessage, _ contract.Pos) (bool, error) {
	var st state
	if len(raw) == 0 {
		return false, nil
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return false, errors.New("the place of the reader cannot be read")
	}
	t := st.Tables[m.table]
	if t == nil || t.Load != nil {
		return false, nil
	}
	idx, err := loadIndex(t.Index)
	if err != nil {
		return false, err
	}
	if err := idx.resolve(append([]listed{}, m.files...)); err != nil {
		return false, err
	}
	for _, f := range m.files {
		if idx.files[f.id].ver != f.ver {
			return false, nil
		}
	}
	return true, nil
}
