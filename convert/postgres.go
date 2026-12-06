package convert

import (
	"strings"

	"plan-unifier/plan"
)

func (b *builder) postgres(value any) {
	list := b.array(value, "$")
	if len(list) != 1 {
		b.fail("$", "expected one EXPLAIN result in the PostgreSQL JSON array")
		return
	}
	doc := b.obj(list[0], "$/0")
	root := b.obj(doc["Plan"], "$/0/Plan")
	id := b.pgNode(root, "$/0/Plan")
	b.variant("selected", "$/0/Plan", id)
	if b.result.Plan.Source.Mode == "" {
		b.result.Plan.Source.Mode = "plan"
		if doc["Execution Time"] != nil || root["Actual Loops"] != nil {
			b.result.Plan.Source.Mode = "analyze"
		}
	}
	ref := plan.PlanRef()
	b.metric(ref, "$/0/Planning Time", doc["Planning Time"], "duration", "planning", "planning", "observed", "total", "ms")
	b.metric(ref, "$/0/Execution Time", doc["Execution Time"], "duration", "execution", "execution", "observed", "total", "ms")
	b.extra(ref, "$/0", doc, "Plan", "Execution Time", "Planning Time")
}

func (b *builder) pgNode(o object, path string) string {
	if b.err != nil {
		return ""
	}
	name := str(o["Node Type"])
	if name == "" {
		b.fail(path, "missing Node Type")
		return ""
	}
	n := plan.Node{Path: path, NativeName: name}
	var method string
	switch name {
	case "Seq Scan":
		n.Kind, method = plan.Scan, "full_scan"
	case "Index Scan", "Index Only Scan":
		n.Kind, method = plan.Scan, "index_access"
	case "Bitmap Heap Scan", "Bitmap Index Scan":
		n.Kind, method = plan.Scan, "bitmap_access"
	case "BitmapOr", "BitmapAnd", "Append", "Merge Append":
		n.Kind = plan.Combine
	case "Sort", "Incremental Sort":
		n.Kind = plan.Sort
	case "Limit":
		n.Kind = plan.Limit
	case "Aggregate", "Group":
		n.Kind = plan.Aggregate
		n.Aggregation = &plan.Aggregation{Keys: stringsOf(o["Group Key"]), Strategy: str(o["Strategy"])}
	case "Hash Join", "Merge Join", "Nested Loop":
		n.Kind = plan.Join
		algorithms := map[string]string{"Hash Join": "hash", "Merge Join": "merge", "Nested Loop": "nested_loop"}
		n.Join = &plan.JoinInfo{Type: strings.ToLower(str(o["Join Type"])), Algorithm: algorithms[name]}
	case "Materialize":
		n.Kind = plan.Materialize
	case "Gather", "Gather Merge":
		n.Kind = plan.Transfer
	}
	relation := str(o["Relation Name"])
	if method != "" || relation != "" {
		n.Access = &plan.Access{Source: relation, Method: method, Index: str(o["Index Name"]), Alias: str(o["Alias"])}
		if relation != "" {
			n.Access.SourceKind = "relation"
		}
		if name == "Index Only Scan" {
			n.Access.Covering = boolean(true)
		}
	}
	for _, mapping := range [][2]string{
		{"Filter", "filter"}, {"Index Cond", "index_condition"}, {"Recheck Cond", "recheck"},
		{"Join Filter", "join_filter"}, {"Hash Cond", "join_condition"}, {"Merge Cond", "join_condition"},
	} {
		predicate(&n, mapping[1], "postgresql", o[mapping[0]])
	}
	n.OrderBy = sortKeys(o["Sort Key"])
	id := b.node(n)
	ref := plan.NodeRef(id)
	used := []string{"Node Type", "Plans", "Parent Relationship", "Relation Name", "Index Name", "Alias",
		"Filter", "Index Cond", "Recheck Cond", "Join Filter", "Hash Cond", "Merge Cond",
		"Join Type", "Group Key", "Strategy", "Sort Key", "Actual Loops", "Actual Total Time", "Actual Startup Time"}
	bitmap := name == "BitmapOr" || name == "BitmapAnd" || name == "Bitmap Index Scan"
	if !bitmap {
		b.metric(ref, field(path, "Plan Rows"), o["Plan Rows"], "output", "rows", "planning", "estimated", "per_invocation", "count")
		b.metric(ref, field(path, "Actual Rows"), o["Actual Rows"], "output", "rows", "execution", "observed", "per_loop_mean", "count")
		used = append(used, "Plan Rows", "Actual Rows")
	} else if o["Actual Rows"] != nil || o["Plan Rows"] != nil {
		b.warn("bitmap_cardinality", path, "Native bitmap counters are retained without assigning row-output semantics.")
	}
	b.metric(ref, field(path, "Actual Loops"), o["Actual Loops"], "loops", "invocations", "execution", "observed", "total", "count")
	b.metric(ref, field(path, "Actual Total Time"), o["Actual Total Time"], "duration", "operator_elapsed", "execution", "observed", "per_loop_mean", "ms")
	b.metric(ref, field(path, "Actual Startup Time"), o["Actual Startup Time"], "duration", "operator_startup", "execution", "observed", "per_loop_mean", "ms")
	b.extra(ref, path, o, used...)
	for i, value := range b.array(o["Plans"], field(path, "Plans")) {
		childPath := item(field(path, "Plans"), i)
		child := b.obj(value, childPath)
		childID := b.pgNode(child, childPath)
		role := strings.ToLower(str(child["Parent Relationship"]))
		kind := plan.Input
		if role == "initplan" || role == "subplan" {
			kind = plan.Subquery
		}
		b.edge(id, childID, kind, i, role, nil)
	}
	return id
}
