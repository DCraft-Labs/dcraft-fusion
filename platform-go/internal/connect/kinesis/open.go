// Package kinesis reads Amazon Kinesis Data Streams.
//
// Every stream is a table. Shards are read in parallel, and a shard that came out of a split or
// a merge is read after its parents, so that the records of one partition key keep their order.
// Where to go on is saved by this product, per shard, after the records were handed over.
//
// Records leave a stream after its retention time. When the source was away for longer than
// that, or falls that far behind, it stops and says so: Kinesis itself would go on silently.
package kinesis

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/files"
	"dcraft/platform/internal/connect/files/shape"
	"dcraft/platform/internal/connect/kafka"
)

// tableSchema is the schema name under which streams appear.
const tableSchema = "kinesis"

const (
	colStream   = "_stream"
	colShard    = "_shard"
	colSequence = "_sequence"
)

func init() { connect.RegisterSource("kinesis", open) }

type source struct {
	api      *api
	exact    []string         // streams that were named without * or ?
	patterns []*regexp.Regexp // empty: every stream
	listing  bool             // the names must be asked for
	fromEnd  bool
	rows     *kafka.Messages
	keyed    bool // one row per partition key or key field
	named    map[string][]string
	leaveOut map[string]bool
}

func open(ctx context.Context, set connect.Settings) (connect.Source, error) {
	if err := set.Need("region"); err != nil {
		return nil, err
	}
	region := set.Str("region")
	if !regexp.MustCompile(`^[a-z0-9-]+$`).MatchString(region) {
		return nil, connect.Fatal(errors.New("the region must look like eu-central-1"))
	}
	end := set.Str("endpoint")
	switch {
	case end == "" && strings.HasPrefix(region, "cn-"):
		end = "https://kinesis." + region + ".amazonaws.com.cn"
	case end == "":
		end = "https://kinesis." + region + ".amazonaws.com"
	default:
		if u, err := url.Parse(end); err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" || u.User != nil {
			return nil, connect.Fatal(errors.New("the endpoint must look like https://vpce-1234.kinesis.eu-central-1.vpce.amazonaws.com"))
		}
	}
	named, err := shape.Keys("Key fields", set.Str("key_fields"))
	if err != nil {
		return nil, connect.Fatal(err)
	}
	cfg, err := files.AWS(ctx, set)
	if err != nil {
		return nil, err
	}
	client, _ := connect.HTTP(70 * time.Second)
	s := &source{api: &api{url: strings.TrimRight(end, "/"), region: region, keys: cfg.Credentials, client: client, signer: v4.NewSigner()},
		fromEnd: set.Str("start") == "only new records", keyed: set.Str("rows") == "one row per partition key", named: named, leaveOut: map[string]bool{}}
	for _, one := range shape.Names(strings.ReplaceAll(set.Str("streams"), "\n", ",")) {
		s.patterns = append(s.patterns, shape.Pattern(one))
		if strings.ContainsAny(one, "*?") {
			s.listing = true
		} else {
			s.exact = append(s.exact, one)
		}
	}
	s.listing = s.listing || len(s.patterns) == 0
	for _, line := range strings.Fields(strings.ReplaceAll(set.Str("leave_out"), ",", "\n")) {
		if strings.Count(line, "/") != 2 {
			return nil, connect.Fatal(errors.New("records to leave out must look like stream/shard/sequence number"))
		}
		s.leaveOut[line] = true
	}
	s.rows = kafka.NewMessages(kafka.Format{PerMessage: !s.keyed && len(named) == 0, Text: set.Str("value_format") == "text",
		Debezium: set.Bool("debezium", true), KeyFields: named, Position: []connect.Column{
			{Name: colStream, Type: connect.String}, {Name: colShard, Type: connect.String}, {Name: colSequence, Type: connect.String}}})
	return s, nil
}

func (s *source) Close() error { return nil }

// explain says in plain words what Kinesis refused.
func explain(doing, stream string, err error) error {
	switch code(err) {
	case "":
		if err == nil || errors.Is(err, context.Canceled) {
			return err
		}
		return fmt.Errorf("could not %s: %w", doing, err)
	case "AccessDeniedException", "AccessDenied":
		return connect.Fatal(fmt.Errorf("Kinesis does not allow to %s. Give the sign-in the rights kinesis:DescribeStreamSummary, ListShards, GetShardIterator and GetRecords on the stream, and ListStreams when streams are chosen with *", doing))
	case "ResourceNotFoundException":
		return connect.Fatal(fmt.Errorf("could not %s: there is no stream %s in this region and account", doing, stream))
	case "UnrecognizedClientException", "InvalidSignatureException", "IncompleteSignature", "SignatureDoesNotMatch", "InvalidClientTokenId":
		return connect.Fatal(errors.New("AWS refused the access key or the secret key"))
	case "ExpiredTokenException", "ExpiredToken":
		return connect.Fatal(errors.New("the session token has expired or is wrong"))
	case "KMSAccessDeniedException", "KMSDisabledException", "KMSNotFoundException", "KMSInvalidStateException", "KMSOptInRequired":
		return connect.Fatal(fmt.Errorf("could not %s: the stream is encrypted and its KMS key cannot be used (%s). Give the sign-in kms:Decrypt on the key", doing, code(err)))
	}
	return fmt.Errorf("could not %s: %w", doing, err)
}

// offered are the streams that the settings choose.
func (s *source) offered(ctx context.Context) ([]string, error) {
	if !s.listing {
		return s.exact, nil
	}
	all, err := s.api.streams(ctx)
	if err != nil {
		return nil, explain("list the streams", "", err)
	}
	out := slices.Clone(s.exact)
	for _, name := range all {
		if !slices.Contains(out, name) && (len(s.patterns) == 0 || slices.ContainsFunc(s.patterns, func(p *regexp.Regexp) bool { return p.MatchString(name) })) {
			out = append(out, name)
		}
	}
	if len(out) == 0 {
		return nil, connect.Fatal(errors.New("no stream of this region matches the names"))
	}
	slices.Sort(out)
	return out, nil
}

// Check tries every right that Read needs on every stream.
func (s *source) Check(ctx context.Context) error {
	names, err := s.offered(ctx)
	if err != nil {
		return err
	}
	for _, name := range names {
		if _, err := s.api.describe(ctx, name); err != nil {
			return explain("describe the stream "+name, name, err)
		}
		shards, err := s.api.shards(ctx, name)
		if err != nil {
			return explain("list the shards of "+name, name, err)
		}
		if len(shards) == 0 {
			continue
		}
		at, err := s.api.iterator(ctx, name, shards[0].ShardID, "", time.Time{})
		if err == nil {
			err = s.api.call(ctx, "GetRecords", map[string]any{"ShardIterator": at, "Limit": 1}, &records{})
		}
		if err != nil && !busy(err) {
			return explain("read the stream "+name, name, err)
		}
	}
	return nil
}

const (
	sampleShards = 5
	sampleCalls  = 5
	sampleSize   = 100
)

// sample reads some of the oldest records, without moving any position.
func (s *source) sample(ctx context.Context, stream string) (out []kafka.Message, err error) {
	shards, err := s.api.shards(ctx, stream)
	if err != nil {
		return nil, explain("list the shards of "+stream, stream, err)
	}
	for _, sh := range shards[:min(len(shards), sampleShards)] {
		at, err := s.api.iterator(ctx, stream, sh.ShardID, "", time.Time{})
		for call := 0; err == nil && at != "" && call < sampleCalls; call++ {
			var got records
			if err = s.api.call(ctx, "GetRecords", map[string]any{"ShardIterator": at, "Limit": sampleSize / sampleShards}, &got); err != nil {
				break
			}
			for _, r := range got.Records {
				msgs, err := s.messages(stream, sh.ShardID, r)
				if err != nil {
					return nil, err
				}
				out = append(out, msgs...)
			}
			if len(got.Records) > 0 || got.Behind == 0 {
				break
			}
			at = got.Next // an empty answer does not mean that the shard is empty
		}
		if err != nil {
			return nil, explain("read the stream "+stream, stream, err)
		}
	}
	return out, nil
}

func (s *source) Discover(ctx context.Context) ([]connect.Table, error) {
	names, err := s.offered(ctx)
	if err != nil {
		return nil, err
	}
	var out []connect.Table
	for _, name := range names {
		sample, err := s.sample(ctx, name)
		if err != nil {
			return nil, err
		}
		if len(sample) == 0 && (s.keyed || len(s.named[name]) > 0) {
			continue // the columns of its key are not known before its first record
		}
		t, err := s.rows.Lay(ctx, name, sample)
		if err != nil {
			return nil, err
		}
		out = append(out, t.Schema(tableSchema, name))
	}
	if len(out) == 0 {
		return nil, connect.Fatal(errors.New("the streams that match hold no records yet. Choose one row per record, or send a first record"))
	}
	return out, nil
}
