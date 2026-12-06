// Package convert translates supported EXPLAIN formats into a diagnostic plan.
package convert

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"

	"plan-unifier/plan"
)

type object = map[string]any

// Convert reads one saved native plan. The caller retains the original input.
func Convert(ctx context.Context, source plan.Source, input []byte) (plan.Result, error) {
	b := builder{ctx: ctx}
	if err := ctx.Err(); err != nil {
		return plan.Result{}, err
	}
	source.DBMS = strings.ToLower(strings.TrimSpace(source.DBMS))
	source.Format = strings.ToLower(strings.TrimSpace(source.Format))
	b.result.Plan.Source = source
	b.result.Plan.SchemaVersion = plan.SchemaVersion
	input = bytes.TrimPrefix(input, []byte{0xef, 0xbb, 0xbf})
	inputError := func(err error) (plan.Result, error) {
		return plan.Result{}, fmt.Errorf("%s EXPLAIN: %w", source.DBMS, err)
	}
	if source.DBMS == "mysql" && source.Format == "tree" {
		b.mysqlTree(string(input))
	} else {
		if source.Format != "" && source.Format != "json" &&
			!(source.DBMS == "mongodb" && source.Format == "extended-json") {
			return inputError(fmt.Errorf("unsupported input format %q", source.Format))
		}
		value, err := b.decode(input)
		if err != nil {
			return inputError(err)
		}
		b.result.Plan.Source.Format = "json"
		switch source.DBMS {
		case "postgresql", "postgres":
			b.result.Plan.Source.DBMS = "postgresql"
			b.postgres(value)
		case "mysql":
			b.mysql(value)
		case "mongodb":
			b.result.Plan.Source.Format = "extended-json"
			b.mongo(value)
		default:
			return inputError(fmt.Errorf("unsupported DBMS"))
		}
	}
	if b.err != nil {
		return inputError(b.err)
	}
	if err := ctx.Err(); err != nil {
		return inputError(err)
	}
	if err := b.result.Plan.Validate(); err != nil {
		return inputError(err)
	}
	return b.result, nil
}

func (b *builder) decode(data []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	b.keys = make(map[string][]string)
	value, err := b.readValue(d, "$")
	if err != nil {
		return nil, err
	}
	var trailing any
	if err := d.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("expected exactly one JSON document")
	}
	return value, nil
}

// Keep object key order for MongoDB sort patterns and compound indexes.
func (b *builder) readValue(d *json.Decoder, path string) (any, error) {
	token, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'):
		o := make(object)
		for d.More() {
			keyToken, err := d.Token()
			if err != nil {
				return nil, err
			}
			key, ok := keyToken.(string)
			if !ok {
				return nil, fmt.Errorf("%s: expected an object key", path)
			}
			if _, duplicate := o[key]; duplicate {
				return nil, fmt.Errorf("%s: duplicate object key %q", path, key)
			}
			value, err := b.readValue(d, field(path, key))
			if err != nil {
				return nil, err
			}
			o[key] = value
			b.keys[path] = append(b.keys[path], key)
		}
		_, err := d.Token()
		return o, err
	case json.Delim('['):
		values := make([]any, 0)
		for d.More() {
			v, err := b.readValue(d, item(path, len(values)))
			if err != nil {
				return nil, err
			}
			values = append(values, v)
		}
		_, err := d.Token()
		return values, err
	default:
		return token, nil
	}
}

type builder struct {
	ctx    context.Context
	result plan.Result
	err    error
	keys   map[string][]string
}

func (b *builder) fail(path, message string) {
	if b.err == nil {
		b.err = fmt.Errorf("%s: %s", path, message)
	}
}

func (b *builder) warn(code, path, message string) {
	b.result.Diagnostics = append(b.result.Diagnostics, plan.Diagnostic{Code: code, Path: path, Message: message})
}

func (b *builder) node(n plan.Node) string {
	if err := b.ctx.Err(); err != nil && b.err == nil {
		b.err = err
	}
	if n.Kind == "" || n.Kind == plan.Unknown {
		n.Kind = plan.Unknown
		b.warn("unknown_operator", n.Path, n.NativeName)
	}
	n.ID = "n" + strconv.Itoa(len(b.result.Plan.Nodes)+1)
	b.result.Plan.Nodes = append(b.result.Plan.Nodes, n)
	return n.ID
}

func (b *builder) edge(from, to string, kind plan.EdgeKind, pos int, role string, correlated *bool) {
	id := "e" + strconv.Itoa(len(b.result.Plan.Edges)+1)
	b.result.Plan.Edges = append(b.result.Plan.Edges, plan.Edge{
		ID: id, From: from, To: to, Kind: kind, Position: pos, Role: role, Correlated: correlated,
	})
}

func (b *builder) variant(role, path string, roots ...string) string {
	id := "v" + strconv.Itoa(len(b.result.Plan.Variants)+1)
	b.result.Plan.Variants = append(b.result.Plan.Variants, plan.Variant{ID: id, Role: role, Path: path, Roots: roots})
	return id
}

func (b *builder) metric(target plan.Ref, path string, value any, kind, object, phase, quality, accounting, unit string) {
	if value == nil {
		return
	}
	n := number(value)
	if n == nil {
		b.warn("invalid_metric", path, "Expected a number. The native value is available in an extension.")
		b.extension(target, path, "invalid_field", value)
		return
	}
	b.result.Plan.Metrics = append(b.result.Plan.Metrics, plan.Metric{
		Target: target, Scope: target.Kind, Path: path, Kind: kind, Object: object, Phase: phase,
		ValueKind: quality, Accounting: accounting, Unit: unit, Value: *n,
	})
}

func (b *builder) extension(target plan.Ref, path, kind string, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		b.fail("$", err.Error())
		return
	}
	b.result.Plan.Extensions = append(b.result.Plan.Extensions, plan.Extension{
		Namespace: b.result.Plan.Source.DBMS, Kind: kind, Version: 1, Target: target, Path: path, Data: data,
	})
}

func (b *builder) extra(target plan.Ref, path string, native object, used ...string) {
	remaining := make(object)
	for k, v := range native {
		remaining[k] = v
	}
	for _, k := range used {
		delete(remaining, k)
	}
	if len(remaining) > 0 {
		b.extension(target, path, "native_properties", remaining)
	}
}

func (b *builder) obj(value any, path string) object {
	raw, ok := value.(map[string]any)
	if !ok {
		b.fail(path, "expected an object")
	}
	return raw
}

func (b *builder) array(value any, path string) []any {
	if value == nil {
		return nil
	}
	raw, ok := value.([]any)
	if !ok {
		b.fail(path, "expected an array")
	}
	return raw
}

func str(value any) string {
	s, _ := value.(string)
	return s
}

func stringsOf(value any) []string {
	values, _ := value.([]any)
	var out []string
	for _, v := range values {
		if s := str(v); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func boolean(value any) *bool {
	if v, ok := value.(bool); ok {
		return &v
	}
	return nil
}

func number(value any) *json.Number {
	if obj, ok := value.(map[string]any); ok {
		for _, k := range []string{"$numberInt", "$numberLong", "$numberDouble", "$numberDecimal"} {
			if len(obj) == 1 && obj[k] != nil {
				value = obj[k]
				break
			}
		}
	}
	var n json.Number
	switch v := value.(type) {
	case json.Number:
		n = v
	case string:
		n = json.Number(v)
	default:
		return nil
	}
	if n == "" {
		return nil
	}
	if _, err := json.Marshal(n); err != nil {
		return nil
	}
	return &n
}

func field(path, key string) string {
	return path + "/" + strings.ReplaceAll(strings.ReplaceAll(key, "~", "~0"), "/", "~1")
}

func item(path string, i int) string { return field(path, strconv.Itoa(i)) }

func predicate(n *plan.Node, role, syntax string, v any) {
	if v != nil {
		raw, _ := json.Marshal(v)
		n.Predicates = append(n.Predicates, plan.Predicate{Role: role, Syntax: syntax, Value: raw})
	}
}

func sortKeys(value any) []plan.SortKey {
	var out []plan.SortKey
	for _, x := range stringsOf(value) {
		key := plan.SortKey{Expression: x}
		for _, dir := range []string{"ASC", "DESC"} {
			if strings.HasSuffix(strings.ToUpper(x), " "+dir) {
				key.Expression = x[:len(x)-len(dir)-1]
				key.Direction = strings.ToLower(dir)
				break
			}
		}
		out = append(out, key)
	}
	return out
}
