package kinesis

// The HTTP API of Kinesis Data Streams, as its API reference describes it. Requests are signed
// with the AWS core; there is no library for the service here.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/protocol/restjson"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"

	"dcraft/platform/internal/connect"
)

const (
	perCall  = 10_000   // records, the most GetRecords gives
	mostBody = 32 << 20 // 10 MB of data is about 14 MB as base64
)

type api struct {
	url, region string
	keys        aws.CredentialsProvider
	client      *http.Client
	signer      *v4.Signer
}

// refused is an error answer of Kinesis.
type refused struct {
	code   string
	status int
}

func (r refused) Error() string { return "Kinesis answered " + r.code }

func code(err error) string {
	var r refused
	if errors.As(err, &r) {
		return r.code
	}
	return ""
}

// busy answers mean: ask again a little later.
func busy(err error) bool {
	var r refused
	if !errors.As(err, &r) {
		return false
	}
	switch r.code {
	case "ProvisionedThroughputExceededException", "LimitExceededException", "ThrottlingException", "KMSThrottlingException":
		return true
	}
	return r.status >= 500
}

// read is one GetRecords. The caller decides when to try again, so that it does not wait here
// while it holds room for an answer.
func (a *api) read(ctx context.Context, at string, out *records) error {
	body, err := json.Marshal(map[string]any{"ShardIterator": at, "Limit": perCall})
	if err != nil {
		return err
	}
	return a.once(ctx, "GetRecords", body, out)
}

// call asks once and, when Kinesis is busy or the connection fails, a few times more.
func (a *api) call(ctx context.Context, op string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	for try := 1; ; try++ {
		err = a.once(ctx, op, body, out)
		again := busy(err) || err != nil && code(err) == "" && !errors.Is(err, errKeys) && ctx.Err() == nil
		if err == nil || !again || try == 5 {
			return err
		}
		if err := sleep(ctx, time.Duration(try)*time.Second); err != nil {
			return err
		}
	}
}

var errKeys = errors.New("no AWS identity could be used. Check the access key, or that the connect service has a role and may assume the role you entered")

func (a *api) once(ctx context.Context, op string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.url+"/", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "Kinesis_20131202."+op)
	keys, err := a.keys.Retrieve(ctx)
	if err != nil {
		return connect.Fatal(errKeys)
	}
	sum := sha256.Sum256(body)
	if err := a.signer.SignHTTP(ctx, keys, req, hex.EncodeToString(sum[:]), "kinesis", a.region, time.Now()); err != nil {
		return err
	}
	res, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	data := io.LimitReader(res.Body, mostBody)
	if res.StatusCode != http.StatusOK {
		kind := res.Header.Get("X-Amzn-Errortype")
		if kind == "" {
			kind, _, _ = restjson.GetErrorInfo(json.NewDecoder(data))
		}
		if kind == "" {
			kind = fmt.Sprint(res.StatusCode)
		}
		kind, _, _ = strings.Cut(kind, ":")
		return refused{code: restjson.SanitizeErrorCode(kind), status: res.StatusCode}
	}
	if err := json.NewDecoder(data).Decode(out); err != nil {
		return fmt.Errorf("the answer of Kinesis cannot be read: %w", err)
	}
	return nil
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

type shardInfo struct {
	ShardID  string `json:"ShardId"`
	Parent   string `json:"ParentShardId"`
	Adjacent string `json:"AdjacentParentShardId"`
}

type record struct {
	SequenceNumber string
	PartitionKey   string
	Data           []byte
	Arrived        float64 `json:"ApproximateArrivalTimestamp"` // seconds
}

func (r record) at() time.Time { return time.UnixMilli(int64(r.Arrived * 1000)) }

type records struct {
	Records []record
	Next    string `json:"NextShardIterator"` // empty: the shard is closed and read to its end
	Behind  int64  `json:"MillisBehindLatest"`
}

type summary struct {
	Retention int     `json:"RetentionPeriodHours"`
	Created   float64 `json:"StreamCreationTimestamp"`
}

func (a *api) describe(ctx context.Context, stream string) (summary, error) {
	var out struct{ StreamDescriptionSummary summary }
	err := a.call(ctx, "DescribeStreamSummary", map[string]any{"StreamName": stream}, &out)
	return out.StreamDescriptionSummary, err
}

// shards lists what has data: open shards, and closed ones until their records expire.
func (a *api) shards(ctx context.Context, stream string) (all []shardInfo, err error) {
	in := map[string]any{"StreamName": stream}
	for {
		var out struct {
			Shards    []shardInfo
			NextToken string
		}
		if err := a.call(ctx, "ListShards", in, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Shards...)
		if out.NextToken == "" {
			return all, nil
		}
		in = map[string]any{"NextToken": out.NextToken} // the stream must not be named again
	}
}

func (a *api) streams(ctx context.Context) (all []string, err error) {
	in := map[string]any{"Limit": 100}
	for {
		var out struct {
			StreamNames    []string
			HasMoreStreams bool
		}
		if err := a.call(ctx, "ListStreams", in, &out); err != nil {
			return nil, err
		}
		all = append(all, out.StreamNames...)
		if !out.HasMoreStreams || len(out.StreamNames) == 0 {
			return all, nil
		}
		in["ExclusiveStartStreamName"] = out.StreamNames[len(out.StreamNames)-1]
	}
}

// from says where to start in a shard: after a record, at a time, or at the oldest record.
func (a *api) iterator(ctx context.Context, stream, shard, after string, since time.Time) (string, error) {
	in := map[string]any{"StreamName": stream, "ShardId": shard, "ShardIteratorType": "TRIM_HORIZON"}
	switch {
	case after != "":
		in["ShardIteratorType"], in["StartingSequenceNumber"] = "AFTER_SEQUENCE_NUMBER", after
	case !since.IsZero():
		in["ShardIteratorType"], in["Timestamp"] = "AT_TIMESTAMP", float64(since.UnixMilli())/1000
	}
	var out struct{ ShardIterator string }
	err := a.call(ctx, "GetShardIterator", in, &out)
	return out.ShardIterator, err
}
