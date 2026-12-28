package delta

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"gocloud.dev/blob"
	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect"
)

// The actions of the transaction log, https://github.com/delta-io/delta/blob/master/PROTOCOL.md.
type action struct {
	Protocol *protocol       `json:"protocol,omitempty"`
	MetaData *metaData       `json:"metaData,omitempty"`
	Add      *addFile        `json:"add,omitempty"`
	Remove   *removeFile     `json:"remove,omitempty"`
	Txn      *txn            `json:"txn,omitempty"`
	Commit   json.RawMessage `json:"commitInfo,omitempty"`
}

type protocol struct {
	MinReaderVersion int      `json:"minReaderVersion"`
	MinWriterVersion int      `json:"minWriterVersion"`
	ReaderFeatures   []string `json:"readerFeatures,omitempty"`
	WriterFeatures   []string `json:"writerFeatures,omitempty"`
}

type metaData struct {
	ID          string  `json:"id"`
	Name        *string `json:"name,omitempty"`
	Description *string `json:"description,omitempty"`
	Format      struct {
		Provider string `json:"provider"`
		Options  pairs  `json:"options"`
	} `json:"format"`
	SchemaString     string   `json:"schemaString"`
	PartitionColumns []string `json:"partitionColumns"`
	CreatedTime      *int64   `json:"createdTime,omitempty"`
	Configuration    pairs    `json:"configuration"`
}

type vector struct {
	StorageType    string `json:"storageType"`
	PathOrInlineDv string `json:"pathOrInlineDv"`
	Offset         *int32 `json:"offset,omitempty"`
	SizeInBytes    int32  `json:"sizeInBytes"`
	Cardinality    int64  `json:"cardinality"`
}

type addFile struct {
	Path             string  `json:"path"`
	PartitionValues  pairs   `json:"partitionValues"`
	Size             int64   `json:"size"`
	ModificationTime int64   `json:"modificationTime"`
	DataChange       bool    `json:"dataChange"`
	Stats            *string `json:"stats,omitempty"`
	Tags             pairs   `json:"tags,omitempty"`
	DeletionVector   *vector `json:"deletionVector,omitempty"`

	parsed *stats
}

type removeFile struct {
	Path                 string  `json:"path"`
	DeletionTimestamp    *int64  `json:"deletionTimestamp,omitempty"`
	DataChange           bool    `json:"dataChange"`
	ExtendedFileMetadata bool    `json:"extendedFileMetadata,omitempty"`
	PartitionValues      pairs   `json:"partitionValues,omitempty"`
	Size                 *int64  `json:"size,omitempty"`
	DeletionVector       *vector `json:"deletionVector,omitempty"`
}

type txn struct {
	AppID       string `json:"appId"`
	Version     int64  `json:"version"`
	LastUpdated *int64 `json:"lastUpdated,omitempty"`
}

// pairs is a map as JSON writes it in the log, and as a list of pairs, as Arrow writes it.
type pairs map[string]*string

func (p *pairs) UnmarshalJSON(raw []byte) error {
	if len(raw) == 0 || raw[0] != '[' {
		return json.Unmarshal(raw, (*map[string]*string)(p))
	}
	var list []struct {
		Key   string  `json:"key"`
		Value *string `json:"value"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return err
	}
	*p = pairs{}
	for _, e := range list {
		(*p)[e.Key] = e.Value
	}
	return nil
}

// MarshalJSON never gives null: the protocol requires the maps, also when they are empty.
func (p pairs) MarshalJSON() ([]byte, error) {
	if p == nil {
		return []byte("{}"), nil
	}
	return json.Marshal(map[string]*string(p))
}

func (p pairs) get(key string) string {
	if v := p[key]; v != nil {
		return *v
	}
	return ""
}

// id tells one deletion vector of a file from another.
func (v *vector) id() string {
	if v == nil {
		return ""
	}
	if v.Offset == nil {
		return v.StorageType + v.PathOrInlineDv
	}
	return v.StorageType + v.PathOrInlineDv + "@" + strconv.Itoa(int(*v.Offset))
}

func fileKey(path string, v *vector) string { return path + "\x00" + v.id() }

// snapshot is the state of the table at one version.
type snapshot struct {
	version    int64 // -1 for no table
	checkpoint int64 // version of the newest checkpoint, or -1
	protocol   *protocol
	meta       *metaData
	files      map[string]*addFile
	gone       map[string]*removeFile // removed files that must not be deleted yet
	txns       map[string]*txn
}

func empty() *snapshot {
	return &snapshot{version: -1, checkpoint: -1, files: map[string]*addFile{}, gone: map[string]*removeFile{}, txns: map[string]*txn{}}
}

func (s *snapshot) apply(version int64, actions []action) error {
	for _, a := range actions { // the order inside a version means nothing, so removes go first
		if r := a.Remove; r != nil {
			if f := s.files[r.Path]; f != nil && f.DeletionVector.id() == r.DeletionVector.id() {
				delete(s.files, r.Path)
			}
			s.gone[fileKey(r.Path, r.DeletionVector)] = r
		}
	}
	for _, a := range actions {
		switch {
		case a.Protocol != nil:
			s.protocol = a.Protocol
		case a.MetaData != nil:
			if s.meta = a.MetaData; s.meta.PartitionColumns == nil {
				s.meta.PartitionColumns = []string{}
			}
		case a.Txn != nil:
			s.txns[a.Txn.AppID] = a.Txn
		case a.Add != nil:
			if f := s.files[a.Add.Path]; f != nil && f.DeletionVector.id() != a.Add.DeletionVector.id() {
				return fmt.Errorf("version %d of the Delta table is damaged: a file is added twice", version)
			}
			s.files[a.Add.Path] = a.Add
			delete(s.gone, fileKey(a.Add.Path, a.Add.DeletionVector))
		}
	}
	s.version = version
	return nil
}

const logDir = "_delta_log/"

func logName(version int64) string { return fmt.Sprintf("%s%020d.json", logDir, version) }

func readLog(ctx context.Context, b *blob.Bucket, version int64) ([]action, error) {
	raw, err := b.ReadAll(ctx, logName(version))
	if err != nil {
		return nil, err
	}
	var out []action
	dec := json.NewDecoder(bytes.NewReader(raw))
	for {
		var a action
		if err := dec.Decode(&a); errors.Is(err, io.EOF) {
			return out, nil
		} else if err != nil {
			return nil, fmt.Errorf("version %d of the Delta table cannot be read", version)
		}
		if a.Commit == nil {
			out = append(out, a)
		}
	}
}

// load reads the table from its newest known checkpoint, or gives an empty snapshot.
func load(ctx context.Context, b *blob.Bucket) (*snapshot, error) {
	s := empty()
	var last struct {
		Version int64 `json:"version"`
		Parts   int   `json:"parts"`
	}
	raw, err := b.ReadAll(ctx, logDir+"_last_checkpoint")
	switch {
	case err == nil && json.Unmarshal(raw, &last) == nil:
		if s, err = readCheckpoint(ctx, b, last.Version, last.Parts); err == nil {
			break
		}
		fallthrough // it is only a hint
	default:
		if err != nil && !absent(err) {
			return nil, storage("reading the Delta log", err)
		}
		if s, err = search(ctx, b); err != nil {
			return nil, err
		}
	}
	if err := s.follow(ctx, b); err != nil {
		return nil, err
	}
	if s.version >= 0 && (s.protocol == nil || s.meta == nil) {
		return nil, connect.Fatal(errors.New("the Delta log has no protocol or no schema; it is damaged"))
	}
	return s, nil
}

// search lists the log when there is no _last_checkpoint.
func search(ctx context.Context, b *blob.Bucket) (*snapshot, error) {
	newest, parts, first, any := int64(-1), 0, false, false
	for it := b.List(&blob.ListOptions{Prefix: logDir}); ; {
		o, err := it.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, storage("listing the Delta log", err)
		}
		name := strings.TrimPrefix(o.Key, logDir)
		first = first || o.Key == logName(0)
		if v, kind, ok := logVersion(name); ok {
			any = true
			if p, good := checkpointParts(kind); good && v >= newest {
				newest, parts = v, p
			}
		}
	}
	if newest >= 0 {
		return readCheckpoint(ctx, b, newest, parts)
	}
	if any && !first {
		return nil, connect.Fatal(errors.New("the Delta log has no beginning and no checkpoint that can be read"))
	}
	return empty(), nil
}

// logVersion splits 00000000000000000010.checkpoint.parquet into 10 and checkpoint.parquet.
func logVersion(name string) (int64, string, bool) {
	number, kind, ok := strings.Cut(name, ".")
	if !ok || len(number) != 20 {
		return 0, "", false
	}
	v, err := strconv.ParseInt(number, 10, 64)
	return v, kind, err == nil
}

// checkpointParts gives the number of files of a checkpoint, 0 for one file.
func checkpointParts(kind string) (int, bool) {
	if kind == "checkpoint.parquet" {
		return 0, true
	}
	var part, all int
	if n, err := fmt.Sscanf(kind, "checkpoint.%010d.%010d.parquet", &part, &all); err != nil || n != 2 {
		return 0, false
	}
	return all, part == all
}

// follow reads the versions after the snapshot.
func (s *snapshot) follow(ctx context.Context, b *blob.Bucket) error {
	for width := 1; ; width = min(width*4, 16) {
		found := make([][]action, width)
		var g errgroup.Group
		for i := range found {
			g.Go(func() error {
				list, err := readLog(ctx, b, s.version+1+int64(i))
				if absent(err) {
					return nil
				}
				found[i] = append(list, action{}) // never nil for a version that exists
				return err
			})
		}
		if err := g.Wait(); err != nil {
			return storage("reading the Delta log", err)
		}
		for _, actions := range found {
			if actions == nil {
				return nil
			}
			if err := s.apply(s.version+1, actions); err != nil {
				return err
			}
		}
	}
}

// errLost says that the newest version this process knows is no longer in the log.
var errLost = errors.New("the Delta table was deleted, or its log was cleaned up meanwhile")

var errTooLarge = errors.New("one version of the Delta table would change too many files")

// commit writes the next version. It gives false when another writer was faster; the snapshot then
// has to follow, and everything that was decided from it has to be decided again.
func (s *snapshot) commit(ctx context.Context, b *blob.Bucket, operation string, actions []action) (bool, error) {
	id := uuid.NewString()
	info, _ := json.Marshal(map[string]any{"timestamp": time.Now().UnixMilli(), "operation": operation, "operationParameters": map[string]string{},
		"engineInfo": "connect", "isBlindAppend": false, "txnId": id})
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	enc.SetEscapeHTML(false)
	for _, a := range append([]action{{Commit: info}}, actions...) {
		if err := enc.Encode(a); err != nil {
			return false, errors.New("the Delta log entry cannot be written")
		}
	}
	if s.version >= 0 { // else a version could be written that others had and deleted long ago
		there, err := exists(ctx, b, logName(s.version))
		if err != nil {
			return false, storage("reading the Delta log", err)
		}
		if !there {
			return false, errLost
		}
	}
	if body.Len() > 15<<20 { // a larger object is uploaded in parts, for which not every storage keeps to the condition
		return false, errTooLarge
	}
	next := s.version + 1
	failed := save(ctx, b, logName(next), body.Bytes(), &blob.WriterOptions{IfNotExist: true, ContentType: "application/json"})
	if failed != nil {
		// The entry may be there all the same, when only the answer was lost.
		there, err := b.ReadAll(ctx, logName(next))
		switch {
		case absent(err):
			return false, storage("writing the Delta log", failed)
		case err != nil:
			return false, storage("reading the Delta log", err)
		case !bytes.Contains(there, []byte(`"`+id+`"`)):
			return false, nil
		}
	}
	return true, s.apply(next, actions)
}

// clean leaves out removed files whose time is over, and what a checkpoint does not keep.
func (s *snapshot) clean(before int64) {
	for k, r := range s.gone {
		if r.DeletionTimestamp == nil || *r.DeletionTimestamp < before {
			delete(s.gone, k)
		}
	}
}

func (s *snapshot) paths() []string {
	out := make([]string, 0, len(s.files))
	for p := range s.files {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

func removal(f *addFile, change bool) action {
	now := time.Now().UnixMilli()
	return action{Remove: &removeFile{Path: f.Path, DeletionTimestamp: &now, DataChange: change, ExtendedFileMetadata: true,
		PartitionValues: pairs{}, Size: &f.Size, DeletionVector: f.DeletionVector}}
}
