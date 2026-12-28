package kafka

import (
	"context"
	"encoding/base64"
	"fmt"
	"strconv"
	"time"

	"github.com/bufbuild/protocompile"
	"github.com/bufbuild/protocompile/linker"
	_ "google.golang.org/genproto/googleapis/type/date" // schemas in a registry import these without a reference
	_ "google.golang.org/genproto/googleapis/type/datetime"
	_ "google.golang.org/genproto/googleapis/type/dayofweek"
	_ "google.golang.org/genproto/googleapis/type/decimal"
	_ "google.golang.org/genproto/googleapis/type/latlng"
	_ "google.golang.org/genproto/googleapis/type/money"
	_ "google.golang.org/genproto/googleapis/type/timeofday"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/files/shape"
)

// Files that Confluent's registry knows without a reference.
var confluentFiles = map[string]string{
	"confluent/type/decimal.proto": `syntax = "proto3";
package confluent.type;
message Decimal { bytes value = 1; uint32 precision = 2; int32 scale = 3; }`,
	"confluent/type/variant.proto": `syntax = "proto3";
package confluent.type;
message Variant { bytes metadata = 1; bytes value = 2; }`,
	"confluent/meta.proto": `syntax = "proto3";
package confluent;
import "google/protobuf/descriptor.proto";
message Meta { string doc = 1; map<string, string> params = 2; repeated string tags = 3; repeated Rule rules = 4; }
message Rule { string name = 1; string doc = 2; string expr = 3; string sql = 4; }
extend google.protobuf.FileOptions { Meta file_meta = 1088; }
extend google.protobuf.MessageOptions { Meta message_meta = 1088; }
extend google.protobuf.FieldOptions { Meta field_meta = 1088; }
extend google.protobuf.EnumOptions { Meta enum_meta = 1088; }
extend google.protobuf.EnumValueOptions { Meta enum_value_meta = 1088; }`,
}

const mainProto = "dcraft_schema.proto"

// compileProto builds the file that a registry returned. files holds its references by name.
func compileProto(ctx context.Context, main string, files map[string]string) (linker.File, error) {
	find := protocompile.ResolverFunc(func(path string) (protocompile.SearchResult, error) {
		if path == mainProto {
			return protoText(main), nil
		}
		if text, ok := files[path]; ok {
			return protoText(text), nil
		}
		if text, ok := confluentFiles[path]; ok {
			return protoText(text), nil
		}
		if fd, err := protoregistry.GlobalFiles.FindFileByPath(path); err == nil {
			return protocompile.SearchResult{Proto: protodesc.ToFileDescriptorProto(fd)}, nil
		}
		return protocompile.SearchResult{}, protoregistry.NotFound
	})
	c := protocompile.Compiler{Resolver: protocompile.WithStandardImports(find)}
	out, err := c.Compile(ctx, mainProto)
	if err != nil {
		return nil, fmt.Errorf("its Protobuf schema cannot be compiled: %w", err)
	}
	return out[0], nil
}

// pickMessage follows the message indexes of the wire format.
func pickMessage(file protoreflect.FileDescriptor, index []int) (protoreflect.MessageDescriptor, error) {
	list := file.Messages()
	var m protoreflect.MessageDescriptor
	for _, i := range index {
		if i < 0 || i >= list.Len() {
			return nil, fmt.Errorf("it names a message that its schema does not have")
		}
		m = list.Get(i)
		list = m.Messages()
	}
	if m == nil {
		return nil, fmt.Errorf("its schema has no message")
	}
	return m, nil
}

func readProto(raw []byte, m protoreflect.MessageDescriptor) (map[string]any, error) {
	msg := dynamicpb.NewMessage(m)
	if err := proto.Unmarshal(raw, msg); err != nil {
		return nil, fmt.Errorf("it is not a valid %s message", m.FullName())
	}
	return messageRow(msg), nil
}

func messageRow(m protoreflect.Message) map[string]any {
	fields := m.Descriptor().Fields()
	row := make(map[string]any, fields.Len())
	for i := range fields.Len() {
		f := fields.Get(i)
		if f.HasPresence() && !m.Has(f) {
			row[string(f.Name())] = nil
			continue
		}
		row[string(f.Name())] = fieldValue(f, m.Get(f))
	}
	return row
}

func fieldValue(f protoreflect.FieldDescriptor, v protoreflect.Value) any {
	switch {
	case f.IsMap():
		out := map[string]any{}
		v.Map().Range(func(k protoreflect.MapKey, x protoreflect.Value) bool {
			out[k.String()] = single(f.MapValue(), x)
			return true
		})
		return out
	case f.IsList():
		out := make([]any, v.List().Len())
		for i := range out {
			out[i] = single(f, v.List().Get(i))
		}
		return out
	}
	return single(f, v)
}

func single(f protoreflect.FieldDescriptor, v protoreflect.Value) any {
	switch f.Kind() {
	case protoreflect.EnumKind:
		if e := f.Enum().Values().ByNumber(v.Enum()); e != nil {
			return string(e.Name())
		}
		return strconv.Itoa(int(v.Enum()))
	case protoreflect.BytesKind:
		return base64.StdEncoding.EncodeToString(v.Bytes())
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return strconv.FormatUint(v.Uint(), 10)
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return int64(v.Uint())
	case protoreflect.FloatKind, protoreflect.DoubleKind:
		return shape.Float(v.Float())
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return known(v.Message())
	}
	return v.Interface()
}

// known writes the well-known messages that are really single values.
func known(m protoreflect.Message) any {
	get := func(name string) protoreflect.Value {
		return m.Get(m.Descriptor().Fields().ByName(protoreflect.Name(name)))
	}
	switch m.Descriptor().FullName() {
	case "google.protobuf.Timestamp":
		t := time.Unix(get("seconds").Int(), get("nanos").Int())
		return moment(t, get("seconds").Int(), true)
	case "google.type.Date":
		y, mo, d := get("year").Int(), get("month").Int(), get("day").Int()
		if y < 1 || mo < 1 || d < 1 { // a year or a month alone is allowed there
			return fmt.Sprintf("%04d-%02d-%02d", y, mo, d)
		}
		return time.Date(int(y), time.Month(mo), int(d), 0, 0, 0, 0, time.UTC).Format(time.DateOnly)
	case "google.type.TimeOfDay":
		n := (get("hours").Int()*3600+get("minutes").Int()*60+get("seconds").Int())*int64(time.Second) + get("nanos").Int()
		return timeOfDay(n, time.Nanosecond)
	case "google.type.Decimal":
		return get("value").String()
	case "confluent.type.Decimal":
		return decimalText(get("value").Bytes(), int(get("scale").Int()))
	case "google.protobuf.BoolValue", "google.protobuf.StringValue", "google.protobuf.BytesValue", "google.protobuf.Int32Value",
		"google.protobuf.Int64Value", "google.protobuf.UInt32Value", "google.protobuf.UInt64Value", "google.protobuf.FloatValue",
		"google.protobuf.DoubleValue":
		f := m.Descriptor().Fields().ByName("value")
		return single(f, m.Get(f))
	}
	return messageRow(m)
}

// protoShape lists the columns of a message.
func protoShape(m protoreflect.MessageDescriptor) *node {
	n := plain(connect.Struct)
	for i := range m.Fields().Len() {
		f := m.Fields().Get(i)
		n.fields = append(n.fields, named(protoColumn(f), string(f.Name()), true))
	}
	return n
}

func protoColumn(f protoreflect.FieldDescriptor) *node {
	switch {
	case f.IsMap():
		return plain(connect.Struct)
	case f.IsList():
		return plain(connect.List)
	}
	switch f.Kind() {
	case protoreflect.BoolKind:
		return plain(connect.Boolean)
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return plain(connect.Int)
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind, protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return plain(connect.Long)
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return &node{col: shape.DecimalColumn(20, 0)}
	case protoreflect.FloatKind:
		return plain(connect.Float)
	case protoreflect.DoubleKind:
		return plain(connect.Double)
	case protoreflect.BytesKind:
		return plain(connect.Binary)
	case protoreflect.MessageKind, protoreflect.GroupKind:
		switch f.Message().FullName() {
		case "google.protobuf.Timestamp":
			return plain(connect.Timestamptz)
		case "google.type.Date":
			return plain(connect.Date)
		case "google.type.TimeOfDay":
			return plain(connect.Time)
		case "google.protobuf.BoolValue", "google.protobuf.StringValue", "google.protobuf.BytesValue", "google.protobuf.Int32Value",
			"google.protobuf.Int64Value", "google.protobuf.UInt32Value", "google.protobuf.UInt64Value", "google.protobuf.FloatValue",
			"google.protobuf.DoubleValue":
			return protoColumn(f.Message().Fields().ByName("value"))
		case "google.type.Decimal", "confluent.type.Decimal":
			return plain(connect.String) // the scale may differ from message to message
		}
		return plain(connect.Struct)
	}
	return plain(connect.String)
}

func protoText(text string) protocompile.SearchResult {
	return protocompile.SearchResult{Source: stringsReader(text)}
}
