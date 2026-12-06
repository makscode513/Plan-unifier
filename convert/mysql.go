package convert

import (
	"fmt"
	"regexp"
	"strings"

	"plan-unifier/plan"
)

func (b *builder) mysql(value any) {
	doc := b.obj(value, "$")
	p := &b.result.Plan
	if p.Source.Mode == "" {
		p.Source.Mode = "plan"
	}
	switch {
	case doc["query_plan"] != nil:
		version := str(doc["json_schema_version"])
		if version != "2.0" {
			b.fail("$", "only query_plan JSON schema 2.0 is supported")
			return
		}
		if p.Source.FormatVersion != "" && p.Source.FormatVersion != version {
			b.fail("$", "declared format version conflicts with the JSON document")
			return
		}
		p.Source.FormatVersion = version
		path := "$/query_plan"
		root := b.mysqlNode(b.obj(doc["query_plan"], path), path)
		b.variant("selected", path, root)
		b.extra(plan.PlanRef(), "$", doc, "query_plan", "json_schema_version")
	case doc["query_block"] != nil:
		if p.Source.FormatVersion != "" && p.Source.FormatVersion != "1" {
			b.fail("$", "query_block requires the legacy JSON format")
			return
		}
		p.Source.FormatVersion = "1"
		block := b.obj(doc["query_block"], "$/query_block")
		path := "$/query_block/table"
		root := b.mysqlLegacyTable(b.obj(block["table"], path), path)
		b.variant("selected", path, root)
		b.extra(plan.VariantRef("v1"), "$/query_block", block, "table")
		b.extra(plan.PlanRef(), "$", doc, "query_block")
	default:
		b.fail("$", "expected query_plan or a legacy query_block")
	}
}

func (b *builder) mysqlLegacyTable(o object, path string) string {
	if b.err != nil {
		return ""
	}
	access := str(o["access_type"])
	if access == "" {
		b.fail(path, "missing access_type")
		return ""
	}
	n := plan.Node{Path: path, NativeName: access}
	method := ""
	switch access {
	case "ALL":
		n.Kind, method = plan.Scan, "full_scan"
	case "index":
		n.Kind, method = plan.Scan, "index_scan"
	case "ref", "eq_ref", "const":
		n.Kind, method = plan.Scan, "index_lookup"
	case "range":
		n.Kind, method = plan.Scan, "index_range_scan"
	}
	n.Access = &plan.Access{SourceKind: "relation", Source: str(o["table_name"]), Method: method,
		Index: str(o["key"]), IndexKeys: stringsOf(o["used_key_parts"]), Covering: boolean(o["using_index"])}
	predicate(&n, "filter", "mysql", o["attached_condition"])
	id := b.node(n)
	ref := plan.NodeRef(id)
	b.metric(ref, field(path, "rows_examined_per_scan"), o["rows_examined_per_scan"], "examined", "rows", "planning", "estimated", "per_scan", "count")
	b.metric(ref, field(path, "rows_produced_per_join"), o["rows_produced_per_join"], "output", "rows", "planning", "estimated", "join_prefix", "count")
	b.extra(ref, path, o, "access_type", "table_name", "key", "used_key_parts", "using_index",
		"attached_condition", "rows_examined_per_scan", "rows_produced_per_join")
	if o["materialized_from_subquery"] != nil {
		b.warn("unmapped_subquery", field(path, "materialized_from_subquery"), "Legacy subquery retained in an extension.")
	}
	return id
}

var mysqlKinds = map[string]plan.Kind{
	"table": plan.Scan, "index": plan.Scan, "filter": plan.Filter, "sort": plan.Sort,
	"limit": plan.Limit, "aggregate": plan.Aggregate, "join": plan.Join,
	"materialize": plan.Materialize, "stream": plan.Transfer, "hash": plan.Transfer,
}

func (b *builder) mysqlNode(o object, path string) string {
	if b.err != nil {
		return ""
	}
	access := str(o["access_type"])
	name := str(o["operation"])
	if name == "" {
		name = access
	}
	if name == "" {
		b.fail(path, "missing operation and access_type")
		return ""
	}
	n := plan.Node{Path: path, NativeName: name, Kind: mysqlKinds[access]}
	if n.Kind == plan.Scan {
		method := str(o["index_access_type"])
		if access == "table" {
			method = "full_scan"
		}
		sourceKind := "relation"
		for _, raw := range b.array(o["inputs"], field(path, "inputs")) {
			if child, ok := raw.(map[string]any); ok && child["access_type"] == "materialize" {
				sourceKind = "intermediate"
			}
		}
		n.Access = &plan.Access{SourceKind: sourceKind, Source: str(o["table_name"]), Alias: str(o["alias"]),
			Method: method, Index: str(o["index_name"]), IndexKeys: stringsOf(o["key_columns"]), Covering: boolean(o["covering"])}
	}
	if n.Kind == plan.Join {
		n.Join = &plan.JoinInfo{Type: strings.TrimSuffix(str(o["join_type"]), " join"), Algorithm: str(o["join_algorithm"])}
	}
	if n.Kind == plan.Aggregate {
		n.Aggregation = &plan.Aggregation{Functions: stringsOf(o["functions"])}
	}
	predicate(&n, "filter", "mysql", o["condition"])
	predicate(&n, "index_condition", "mysql", o["lookup_condition"])
	n.OrderBy = sortKeys(o["sort_fields"])
	n.Limit = number(o["limit"])
	id := b.node(n)
	ref := plan.NodeRef(id)
	b.metric(ref, field(path, "estimated_rows"), o["estimated_rows"], "output", "rows", "planning", "estimated", "per_invocation", "count")
	b.extra(ref, path, o, "operation", "access_type", "inputs", "inputs_from_select_list", "table_name", "alias",
		"index_access_type", "index_name", "key_columns", "covering", "join_type", "join_algorithm", "functions",
		"condition", "lookup_condition", "sort_fields", "limit", "estimated_rows")
	for i, raw := range b.array(o["inputs"], field(path, "inputs")) {
		childPath := item(field(path, "inputs"), i)
		child := b.obj(raw, childPath)
		childID := b.mysqlNode(child, childPath)
		kind, role := plan.Input, ""
		if n.Kind == plan.Scan && child["access_type"] == "materialize" {
			kind = plan.MaterializedResult
		}
		if n.Join != nil && n.Join.Algorithm == "nested_loop" && i < 2 {
			role = []string{"outer", "inner"}[i]
		}
		b.edge(id, childID, kind, i, role, nil)
	}
	for i, raw := range b.array(o["inputs_from_select_list"], field(path, "inputs_from_select_list")) {
		childPath := item(field(path, "inputs_from_select_list"), i)
		child := b.obj(raw, childPath)
		childID := b.mysqlNode(child, childPath)
		b.edge(id, childID, plan.Subquery, i, "projection", boolean(child["dependent"]))
	}
	for _, key := range b.keys[path] {
		if strings.HasPrefix(key, "inputs_") && key != "inputs_from_select_list" {
			b.warn("unmapped_node_input", field(path, key), "Native inputs retained in an extension.")
		}
	}
	return id
}

const numeric = `[0-9]+(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?`

var (
	treeIndent = regexp.MustCompile(`^( *)->\s*(.+)$`)
	treeActual = regexp.MustCompile(`\(actual time=(` + numeric + `)\.\.(` + numeric + `) rows=(` + numeric + `) loops=(` + numeric + `)\)`)
	treeCost   = regexp.MustCompile(`\(cost=[^ ]+ rows=(` + numeric + `)\)`)
	treeLimit  = regexp.MustCompile(`^Limit: ([0-9]+) row\(s\)`)
	treeIndex  = regexp.MustCompile(`(?i)\bon (\S+) using (\S+)`)
	treeSub    = regexp.MustCompile(`^Select #[0-9]+ \(subquery in projection; (dependent|independent)\)$`)
)

type treeFrame struct {
	depth     int
	id        string
	nodeKind  plan.Kind
	nextInput int
}

func (b *builder) mysqlTree(text string) {
	root, rootPath := "", ""
	var stack []treeFrame
	var pendingSubquery *bool
	subqueryPos := 0
	analyze := false
	for i, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		path := fmt.Sprintf("line:%d", i+1)
		parts := treeIndent.FindStringSubmatch(line)
		if parts == nil || strings.Contains(parts[2], " -> ") {
			b.fail(path, "expected one TREE iterator per line with native indentation")
			return
		}
		depth, operation := len(parts[1]), strings.TrimSpace(parts[2])
		if sub := treeSub.FindStringSubmatch(operation); sub != nil {
			if root == "" || depth != 0 || pendingSubquery != nil {
				b.fail(path, "unsupported TREE subquery layout")
				return
			}
			pendingSubquery = boolean(sub[1] == "dependent")
			stack = nil
			continue
		}
		actual := treeActual.FindStringSubmatch(operation)
		estimate := treeCost.FindStringSubmatch(operation)
		label := strings.TrimSpace(treeActual.ReplaceAllString(treeCost.ReplaceAllString(operation, ""), ""))
		label = strings.TrimSuffix(label, " (never executed)")
		n := mysqlTreeNode(label, path)
		id := b.node(n)
		ref := plan.NodeRef(id)
		b.extension(ref, path, "tree_line", operation)
		if estimate != nil {
			b.metric(ref, path, estimate[1], "output", "rows", "planning", "estimated", "per_invocation", "count")
		}
		if actual != nil {
			analyze = true
			b.metric(ref, path, actual[1], "duration", "operator_startup", "execution", "observed", "per_loop_mean", "ms")
			b.metric(ref, path, actual[2], "duration", "operator_elapsed", "execution", "observed", "per_loop_mean", "ms")
			b.metric(ref, path, actual[3], "output", "rows", "execution", "observed", "per_loop_mean", "count")
			b.metric(ref, path, actual[4], "loops", "invocations", "execution", "observed", "total", "count")
		} else if strings.Contains(operation, "(never executed)") {
			analyze = true
		}
		for len(stack) > 0 && stack[len(stack)-1].depth >= depth {
			stack = stack[:len(stack)-1]
		}
		switch {
		case pendingSubquery != nil:
			if depth == 0 {
				b.fail(path, "subquery iterator must be indented")
				return
			}
			b.edge(root, id, plan.Subquery, subqueryPos, "projection", pendingSubquery)
			subqueryPos++
			pendingSubquery = nil
		case len(stack) != 0:
			parent := &stack[len(stack)-1]
			kind, role := plan.Input, ""
			if parent.nodeKind == plan.Scan && n.Kind == plan.Materialize {
				kind = plan.MaterializedResult
			}
			if parent.nodeKind == plan.Join && parent.nextInput < 2 {
				role = []string{"outer", "inner"}[parent.nextInput]
			}
			b.edge(parent.id, id, kind, parent.nextInput, role, nil)
			parent.nextInput++
		case root == "" && depth == 0:
			root, rootPath = id, path
		default:
			b.fail(path, "unsupported additional TREE root")
			return
		}
		stack = append(stack, treeFrame{depth: depth, id: id, nodeKind: n.Kind})
	}
	if root == "" || pendingSubquery != nil {
		b.fail("line:1", "TREE is empty or has an incomplete subquery")
		return
	}
	if b.result.Plan.Source.Mode == "" {
		b.result.Plan.Source.Mode = "plan"
		if analyze {
			b.result.Plan.Source.Mode = "analyze"
		}
	}
	b.variant("selected", rootPath, root)
}

func mysqlTreeNode(label, path string) plan.Node {
	n := plan.Node{NativeName: label, Path: path}
	lower := strings.ToLower(label)
	switch {
	case strings.HasPrefix(lower, "filter: "):
		n.Kind = plan.Filter
		predicate(&n, "filter", "mysql", label[len("Filter: "):])
	case strings.HasPrefix(lower, "table scan on "):
		n.Kind = plan.Scan
		n.Access = &plan.Access{SourceKind: "relation", Method: "full_scan", Source: label[len("Table scan on "):]}
	case treeIndex.MatchString(label):
		matches := treeIndex.FindStringSubmatch(label)
		method := "index_access"
		switch {
		case strings.Contains(lower, "index range scan"):
			method = "index_range_scan"
		case strings.Contains(lower, "index lookup"):
			method = "index_lookup"
		case strings.Contains(lower, "index scan"):
			method = "index_scan"
		default:
			return n
		}
		n.Kind = plan.Scan
		n.Access = &plan.Access{Source: matches[1], Index: matches[2], Method: method}
		if strings.Contains(lower, "covering index") {
			n.Access.Covering = boolean(true)
		}
	case strings.HasPrefix(lower, "limit: "):
		n.Kind = plan.Limit
		if match := treeLimit.FindStringSubmatch(label); match != nil {
			n.Limit = number(match[1])
		}
	case strings.HasPrefix(lower, "sort: "):
		n.Kind = plan.Sort
	case strings.HasPrefix(lower, "group aggregate: "), strings.HasPrefix(lower, "aggregate: "):
		n.Kind = plan.Aggregate
		_, expr, _ := strings.Cut(label, ": ")
		n.Aggregation = &plan.Aggregation{Functions: []string{expr}}
	case strings.HasPrefix(lower, "nested loop ") && strings.HasSuffix(lower, " join"):
		n.Kind = plan.Join
		n.Join = &plan.JoinInfo{Type: strings.TrimSuffix(strings.TrimPrefix(lower, "nested loop "), " join"), Algorithm: "nested_loop"}
	case lower == "materialize":
		n.Kind = plan.Materialize
	case lower == "stream results":
		n.Kind = plan.Transfer
	}
	return n
}
