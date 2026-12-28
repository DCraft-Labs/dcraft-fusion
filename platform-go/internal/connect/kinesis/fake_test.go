package kinesis

// A Kinesis made from its API reference: shards that split and merge, iterators that expire,
// pages, throttling and signed requests. No real Kinesis was used for these tests.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeShard struct {
	id, parent, adjacent string
	records              []record
	closed               bool
}

type fakeStream struct {
	shards    []*fakeShard
	retention int
	created   float64
}

type fake struct {
	mu       sync.Mutex
	t        *testing.T
	streams  map[string]*fakeStream
	url      string
	page     int // records in one answer
	sequence int
	// one-time errors by operation
	fail    map[string][]string
	behind  int64    // when not 0: MillisBehindLatest of every answer
	opened  []string // shards in the order in which an iterator was asked first
	unknown []string // signatures that were refused
}

func newFake(t *testing.T) *fake {
	f := &fake{t: t, streams: map[string]*fakeStream{}, page: 3, fail: map[string][]string{}}
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	f.url = server.URL
	return f
}

func (f *fake) settings() map[string]any {
	return map[string]any{"region": "eu-central-1", "endpoint": f.url, "sign_in": "access key",
		"access_key_id": "AKIDEXAMPLE", "secret_access_key": "example-secret"}
}

func (f *fake) create(name string, shards int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := &fakeStream{retention: 24, created: float64(time.Now().UnixNano()) / 1e9}
	for i := range shards {
		s.shards = append(s.shards, &fakeShard{id: fmt.Sprintf("shardId-%012d", i)})
	}
	f.streams[name] = s
}

func (f *fake) put(stream string, shard int, key, data string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sh := f.streams[stream].shards[shard]
	if sh.closed {
		f.t.Fatalf("shard %d is closed", shard)
	}
	f.sequence++
	sh.records = append(sh.records, record{SequenceNumber: strconv.Itoa(1000 + f.sequence), PartitionKey: key, Data: []byte(data),
		Arrived: float64(time.Now().UnixMilli()) / 1000})
}

func (f *fake) add(s *fakeStream, parent, adjacent *fakeShard) int {
	sh := &fakeShard{id: fmt.Sprintf("shardId-%012d", len(s.shards)), parent: parent.id}
	parent.closed = true
	if adjacent != nil {
		sh.adjacent, adjacent.closed = adjacent.id, true
	}
	s.shards = append(s.shards, sh)
	return len(s.shards) - 1
}

// split closes a shard and makes two, merge closes two and makes one.
func (f *fake) split(stream string, shard int) (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.streams[stream]
	return f.add(s, s.shards[shard], nil), f.add(s, s.shards[shard], nil)
}

func (f *fake) merge(stream string, a, b int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.streams[stream]
	return f.add(s, s.shards[a], s.shards[b])
}

func (f *fake) inject(op string, codes ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail[op] = append(f.fail[op], codes...)
}

func (f *fake) set(do func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	do()
}

func (f *fake) ServeHTTP(w http.ResponseWriter, q *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	op := strings.TrimPrefix(q.Header.Get("X-Amz-Target"), "Kinesis_20131202.")
	refuse := func(status int, code string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"__type": code, "message": "no"})
	}
	auth := q.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/") || !strings.Contains(auth, "/eu-central-1/kinesis/aws4_request") ||
		q.Header.Get("Content-Type") != "application/x-amz-json-1.1" {
		f.unknown = append(f.unknown, auth)
		refuse(403, "UnrecognizedClientException")
		return
	}
	var in struct {
		StreamName, ShardID, ShardIterator, ShardIteratorType, StartingSequenceNumber, NextToken, ExclusiveStartStreamName string
		Timestamp                                                                                                          float64
		Limit                                                                                                              int
	}
	if err := json.NewDecoder(q.Body).Decode(&in); err != nil {
		refuse(400, "SerializationException")
		return
	}
	if codes := f.fail[op]; len(codes) > 0 {
		f.fail[op] = codes[1:]
		status := 400
		if codes[0] == "InternalFailure" {
			status = 500
		}
		refuse(status, codes[0])
		return
	}
	answer := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch op {
	case "ListStreams":
		var names []string
		for name := range f.streams {
			if name > in.ExclusiveStartStreamName {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		n := min(len(names), 2)
		answer(map[string]any{"StreamNames": names[:n], "HasMoreStreams": len(names) > n})
		return
	case "ListShards":
		name, from := in.StreamName, 0
		if in.NextToken != "" {
			if name != "" {
				refuse(400, "InvalidArgumentException")
				return
			}
			var at string
			name, at, _ = strings.Cut(in.NextToken, "|")
			from, _ = strconv.Atoi(at)
		}
		s := f.streams[name]
		if s == nil {
			refuse(400, "ResourceNotFoundException")
			return
		}
		var out []shardInfo
		for _, sh := range s.shards[from:min(from+2, len(s.shards))] {
			out = append(out, shardInfo{ShardID: sh.id, Parent: sh.parent, Adjacent: sh.adjacent})
		}
		next := ""
		if from+2 < len(s.shards) {
			next = fmt.Sprintf("%s|%d", name, from+2)
		}
		answer(map[string]any{"Shards": out, "NextToken": next})
		return
	}
	if op == "GetRecords" {
		name, rest, _ := strings.Cut(in.ShardIterator, "|")
		id, at, _ := strings.Cut(rest, "|")
		s := f.streams[name]
		sh := s.shard(id)
		from, _ := strconv.Atoi(at)
		n := min(len(sh.records)-from, f.page, in.Limit)
		behind := int64(0)
		if from+n < len(sh.records) {
			behind = time.Since(sh.records[from+n-1].at()).Milliseconds() + 1
		}
		if f.behind != 0 {
			behind = f.behind
		}
		out := map[string]any{"Records": sh.records[from : from+n], "MillisBehindLatest": behind}
		if !(sh.closed && from+n == len(sh.records)) {
			out["NextShardIterator"] = fmt.Sprintf("%s|%s|%d", name, id, from+n)
		}
		answer(out)
		return
	}
	s := f.streams[in.StreamName]
	if s == nil {
		refuse(400, "ResourceNotFoundException")
		return
	}
	switch op {
	case "DescribeStreamSummary":
		answer(map[string]any{"StreamDescriptionSummary": map[string]any{"RetentionPeriodHours": s.retention, "StreamCreationTimestamp": s.created}})
	case "GetShardIterator":
		sh := s.shard(in.ShardID)
		from := 0
		switch in.ShardIteratorType {
		case "AFTER_SEQUENCE_NUMBER":
			for i, r := range sh.records {
				if r.SequenceNumber <= in.StartingSequenceNumber {
					from = i + 1
				}
			}
		case "AT_TIMESTAMP":
			for from < len(sh.records) && sh.records[from].Arrived < in.Timestamp {
				from++
			}
		}
		if !slices.Contains(f.opened, in.StreamName+"/"+sh.id) {
			f.opened = append(f.opened, in.StreamName+"/"+sh.id)
		}
		answer(map[string]any{"ShardIterator": fmt.Sprintf("%s|%s|%d", in.StreamName, sh.id, from)})
	default:
		refuse(400, "UnknownOperationException")
	}
}

func (s *fakeStream) shard(id string) *fakeShard {
	return s.shards[slices.IndexFunc(s.shards, func(sh *fakeShard) bool { return sh.id == id })]
}
