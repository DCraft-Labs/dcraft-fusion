package kinesis

import (
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"errors"
	"fmt"
	"io"

	"google.golang.org/protobuf/encoding/protowire"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/kafka"
)

// The Kinesis Producer Library packs several records into one: these bytes, then a protobuf
// message, then the MD5 of the message.
var packed = []byte{0xF3, 0x89, 0x9A, 0xC2}

const mostUnpacked = 16 << 20 // of one gzipped record

type one struct {
	key  string
	data []byte
}

// unpack takes apart a record of the Producer Library. Other records come back as they are.
func unpack(r record) ([]one, error) {
	whole := []one{{r.PartitionKey, r.Data}}
	if len(r.Data) < len(packed)+md5.Size || !bytes.HasPrefix(r.Data, packed) {
		return whole, nil
	}
	body, sum := r.Data[len(packed):len(r.Data)-md5.Size], r.Data[len(r.Data)-md5.Size:]
	if got := md5.Sum(body); !bytes.Equal(got[:], sum) {
		return whole, nil // as the consumer library of AWS does: not a packed record
	}
	var keys []string
	var out []one
	var indexes []uint64
	broken := errors.New("it was packed by the Kinesis Producer Library and is damaged")
	err := fields(body, func(number protowire.Number, value []byte, _ uint64) error {
		switch number {
		case 1:
			keys = append(keys, string(value))
		case 3:
			var key uint64
			var data []byte
			if err := fields(value, func(n protowire.Number, v []byte, i uint64) error {
				switch n {
				case 1:
					key = i
				case 3:
					data = v
				}
				return nil
			}); err != nil {
				return err
			}
			indexes, out = append(indexes, key), append(out, one{data: data})
		}
		return nil
	})
	if err != nil {
		return nil, broken
	}
	for i, k := range indexes {
		if k >= uint64(len(keys)) {
			return nil, broken
		}
		out[i].key = keys[k]
	}
	return out, nil
}

// fields calls each for the fields of a protobuf message: bytes in value, numbers in number.
func fields(b []byte, each func(protowire.Number, []byte, uint64) error) error {
	for len(b) > 0 {
		number, kind, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		var value []byte
		var whole uint64
		switch kind {
		case protowire.BytesType:
			value, n = protowire.ConsumeBytes(b)
		case protowire.VarintType:
			whole, n = protowire.ConsumeVarint(b)
		default:
			n = protowire.ConsumeFieldValue(number, kind, b)
		}
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		if err := each(number, value, whole); err != nil {
			return err
		}
	}
	return nil
}

// plain unpacks gzip, which for example CloudWatch Logs writes into streams.
func plain(data []byte) ([]byte, error) {
	if len(data) < 2 || data[0] != 0x1f || data[1] != 0x8b {
		return data, nil
	}
	z, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, errors.New("it starts like gzip and cannot be unpacked")
	}
	out, err := io.ReadAll(io.LimitReader(z, mostUnpacked+1))
	if err != nil {
		return nil, errors.New("it starts like gzip and cannot be unpacked")
	}
	if len(out) > mostUnpacked {
		return nil, fmt.Errorf("it is larger than %d MB when unpacked", mostUnpacked>>20)
	}
	return out, nil
}

// messages are the records inside one Kinesis record. Those of a packed record are told apart
// by a number after the sequence number.
func (s *source) messages(stream, shard string, r record) ([]kafka.Message, error) {
	name := stream + "/" + shard + "/" + r.SequenceNumber
	if s.leaveOut[name] {
		return nil, nil
	}
	bad := func(err error) error {
		return connect.Fatal(fmt.Errorf("record %s (stream/shard/sequence number): %w", name, err))
	}
	parts, err := unpack(r)
	if err != nil {
		return nil, bad(err)
	}
	out := make([]kafka.Message, 0, len(parts))
	for i, p := range parts {
		data, err := plain(p.data)
		if err != nil {
			return nil, bad(err)
		}
		if data == nil {
			data = []byte{} // a record without content is not the deletion of a row
		}
		sequence := r.SequenceNumber
		if len(parts) > 1 {
			sequence = fmt.Sprintf("%s.%d", sequence, i)
		}
		out = append(out, kafka.Message{Key: []byte(p.key), Value: data, At: r.at(), Name: name + " (stream/shard/sequence number)",
			Position: map[string]any{colStream: stream, colShard: shard, colSequence: sequence}})
	}
	return out, nil
}
