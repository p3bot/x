package docformat

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
)

// EncodeConfig encodes cfg as a config.cue that DecodeConfig reads back: format,
// name, kind, driver, size_cap, policy, then fields, with the schema in order and
// policy paths sorted, so a config always encodes to the same bytes. A part left to
// its default is not written, and a zero SizeCap is the default. fields is
// always written, as DecodeConfig requires it.
//
// A cfg that DecodeConfig would refuse is an error, the *DecodeError it
// returns, or another error for what CUE cannot hold unaltered.
func EncodeConfig(cfg Config) ([]byte, error) {
	fields := []Field{
		{Name: "format", Value: StringValue(ConfigFormat)},
		{Name: "name", Value: StringValue(cfg.Name)},
		{Name: "kind", Value: cfg.Kind.value()},
	}
	if cfg.Driver != "" {
		fields = append(fields, Field{Name: "driver", Value: StringValue(string(cfg.Driver))})
	}
	if cfg.SizeCap != 0 && cfg.SizeCap != DefaultSizeCap {
		size, err := FormatSize(cfg.SizeCap)
		if err != nil {
			return nil, fmt.Errorf("encode config: %w", err)
		}
		fields = append(fields, Field{Name: "size_cap", Value: StringValue(size)})
	}
	if policy := encodePolicies(cfg.Policies); len(policy.fields) > 0 {
		fields = append(fields, Field{Name: "policy", Value: policy})
	}
	fields = append(fields, Field{Name: "fields", Value: encodeSchema(cfg.Schema)})

	if !(Value{kind: KindStruct, fields: fields}).validUTF8() {
		return nil, errors.New("encode config: a name or value is not valid UTF-8")
	}
	b, err := formatFields(fields)
	if err != nil {
		return nil, fmt.Errorf("encode config: %w", err)
	}
	if _, err := DecodeConfig(b); err != nil {
		return nil, err
	}
	return b, nil
}

// FormatSize writes a size cap of n bytes as config.cue spells it, in the
// largest unit that divides it, such as "20MiB".
func FormatSize(n int64) (string, error) {
	if n > 0 {
		for _, u := range []struct {
			suffix string
			bytes  int64
		}{{"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}} {
			if n%u.bytes == 0 {
				return strconv.FormatInt(n/u.bytes, 10) + u.suffix, nil
			}
		}
	}
	return "", fmt.Errorf("size cap %d is not a positive whole number of KiB", n)
}

func encodePolicies(p Policies) Value {
	v := Value{kind: KindStruct}
	if p.Default != "" {
		v.fields = append(v.fields, Field{Name: "default", Value: StringValue(string(p.Default))})
	}
	if len(p.Paths) > 0 {
		paths := Value{kind: KindStruct}
		for _, path := range slices.Sorted(maps.Keys(p.Paths)) {
			paths.fields = append(paths.fields, Field{Name: path, Value: StringValue(string(p.Paths[path]))})
		}
		v.fields = append(v.fields, Field{Name: "paths", Value: paths})
	}
	return v
}

func encodeSchema(s Schema) Value {
	v := Value{kind: KindStruct}
	for _, f := range s {
		spec := Value{kind: KindStruct, fields: []Field{{Name: "type", Value: StringValue(string(f.Type))}}}
		if f.Values != nil {
			spec.fields = append(spec.fields, Field{Name: "values", Value: StringListValue(f.Values...)})
		}
		v.fields = append(v.fields, Field{Name: f.Name, Value: spec})
	}
	return v
}
