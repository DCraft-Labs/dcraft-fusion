package delta

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"strings"

	"github.com/RoaringBitmap/roaring/v2/roaring64"
	"github.com/google/uuid"
	"gocloud.dev/blob"
)

// A deletion vector lists the rows of a data file that are deleted, by their place in the file.
const (
	magic = 1681511377
	z85   = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ.-:+=^!/*?&<>()[]{}@%$#"
)

func toZ85(raw []byte) string {
	var out strings.Builder
	for ; len(raw) >= 4; raw = raw[4:] {
		n := binary.BigEndian.Uint32(raw)
		for div := uint32(85 * 85 * 85 * 85); div > 0; div /= 85 {
			out.WriteByte(z85[n/div%85])
		}
	}
	return out.String()
}

func fromZ85(text string) ([]byte, error) {
	if len(text)%5 != 0 {
		return nil, errors.New("not Z85")
	}
	var out []byte
	for ; len(text) > 0; text = text[5:] {
		n := uint64(0)
		for i := range 5 {
			at := strings.IndexByte(z85, text[i])
			if at < 0 {
				return nil, errors.New("not Z85")
			}
			n = n*85 + uint64(at)
		}
		if n > 1<<32-1 {
			return nil, errors.New("not Z85")
		}
		out = binary.BigEndian.AppendUint32(out, uint32(n))
	}
	return out, nil
}

// writeVectors stores the vectors of one version in one file and describes each of them.
func writeVectors(ctx context.Context, b *blob.Bucket, sets []*roaring64.Bitmap) ([]*vector, error) {
	id := uuid.New()
	file := []byte{1}
	out := make([]*vector, len(sets))
	for i, set := range sets {
		set.RunOptimize()
		var data bytes.Buffer
		_ = binary.Write(&data, binary.LittleEndian, uint32(magic))
		if _, err := set.WriteTo(&data); err != nil {
			return nil, err
		}
		at := int32(len(file))
		out[i] = &vector{StorageType: "u", PathOrInlineDv: toZ85(id[:]), Offset: &at, SizeInBytes: int32(data.Len()), Cardinality: int64(set.GetCardinality())}
		file = binary.BigEndian.AppendUint32(file, uint32(data.Len()))
		file = append(file, data.Bytes()...)
		file = binary.BigEndian.AppendUint32(file, crc32.ChecksumIEEE(data.Bytes()))
		if len(file) > 1<<30 {
			return nil, errors.New("the list of deleted rows is too large")
		}
	}
	if err := save(ctx, b, "deletion_vector_"+id.String()+".bin", file, nil); err != nil {
		return nil, storage("writing deleted rows", err)
	}
	return out, nil
}

// name is the file of a vector, or empty for one inside the log.
func (v *vector) name() (string, error) {
	switch {
	case v == nil || v.StorageType == "i":
		return "", nil
	case v.StorageType != "u" || len(v.PathOrInlineDv) < 20:
		return "", errors.New("a list of deleted rows is outside the Delta table, which is not supported")
	}
	cut := len(v.PathOrInlineDv) - 20
	raw, err := fromZ85(v.PathOrInlineDv[cut:])
	if err != nil {
		return "", errors.New("the name of a list of deleted rows is damaged")
	}
	name := "deletion_vector_" + uuid.UUID(raw).String() + ".bin"
	if cut > 0 {
		name = v.PathOrInlineDv[:cut] + "/" + name
	}
	return name, nil
}

func (v *vector) read(ctx context.Context, b *blob.Bucket) (*roaring64.Bitmap, error) {
	set := roaring64.New()
	if v == nil {
		return set, nil
	}
	damaged := errors.New("a list of deleted rows of the Delta table is damaged")
	name, err := v.name()
	if err != nil {
		return nil, err
	}
	var data []byte
	if name == "" {
		if data, err = fromZ85(v.PathOrInlineDv); err != nil || len(data) < int(v.SizeInBytes) {
			return nil, damaged
		}
		data = data[:v.SizeInBytes]
	} else {
		at := int64(0)
		if v.Offset != nil {
			at = int64(*v.Offset)
		}
		raw, err := readRange(ctx, b, name, at, int64(v.SizeInBytes)+8)
		if err != nil {
			return nil, storage("reading deleted rows", err)
		}
		if len(raw) != int(v.SizeInBytes)+8 || binary.BigEndian.Uint32(raw) != uint32(v.SizeInBytes) {
			return nil, damaged
		}
		data = raw[4 : 4+v.SizeInBytes]
		if crc32.ChecksumIEEE(data) != binary.BigEndian.Uint32(raw[4+v.SizeInBytes:]) {
			return nil, damaged
		}
	}
	if len(data) < 4 || binary.LittleEndian.Uint32(data) != magic {
		return nil, damaged
	}
	if _, err := set.ReadFrom(bytes.NewReader(data[4:])); err != nil || int64(set.GetCardinality()) != v.Cardinality {
		return nil, fmt.Errorf("%w (its count is wrong)", damaged)
	}
	return set, nil
}
