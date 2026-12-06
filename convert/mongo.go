package convert

import (
	"fmt"
	"strings"

	"plan-unifier/plan"
)

func (b *builder) mongo(value any) {
	doc := b.obj(value, "$")
	p := &b.result.Plan
	if version := str(doc["explainVersion"]); version != "" {
		if p.Source.FormatVersion != "" && p.Source.FormatVersion != version {
			b.fail("$", "declared explainVersion conflicts with the document")
			return
		}
		p.Source.FormatVersion = version
	}
	if server, ok := doc["serverInfo"].(map[string]any); ok && p.Source.ServerVersion == "" {
		p.Source.ServerVersion = str(server["version"])
	}
	if doc["stages"] != nil {
		root := b.mongoPipeline(b.array(doc["stages"], "$/stages"))
		b.variant("selected", "$/stages", root)
	} else {
		planner := b.obj(doc["queryPlanner"], "$/queryPlanner")
		execution, _ := doc["executionStats"].(map[string]any)
		b.mongoQuery(planner, "$/queryPlanner", execution, "$/executionStats", true)
	}
	if p.Source.Mode == "" {
		p.Source.Mode = "queryPlanner"
		if stats, ok := doc["executionStats"].(map[string]any); ok {
			p.Source.Mode = "executionStats"
			if stats["allPlansExecution"] != nil {
				p.Source.Mode = "allPlansExecution"
			}
		} else if doc["stages"] != nil {
			p.Source.Mode = "pipeline"
		}
	}
	b.extra(plan.PlanRef(), "$", doc, "explainVersion", "stages", "queryPlanner", "executionStats")
}

type mongoStage struct {
	id       string
	native   object
	children []*mongoStage
}

func (b *builder) mongoQuery(planner object, plannerPath string, stats object, statsPath string, variants bool) string {
	namespace := str(planner["namespace"])
	path := field(plannerPath, "winningPlan")
	winner := b.mongoPlannedStage(b.obj(planner["winningPlan"], path), path, namespace)
	if winner == nil {
		return ""
	}
	target := plan.NodeRef(winner.id)
	type candidate struct {
		ref  plan.Ref
		tree *mongoStage
	}
	var candidates []candidate
	if variants {
		candidates = append(candidates, candidate{plan.VariantRef(b.variant("selected", path, winner.id)), winner})
		rejectedPath := field(plannerPath, "rejectedPlans")
		for i, raw := range b.array(planner["rejectedPlans"], rejectedPath) {
			childPath := item(rejectedPath, i)
			tree := b.mongoPlannedStage(b.obj(raw, childPath), childPath, namespace)
			if tree == nil {
				return ""
			}
			candidates = append(candidates, candidate{plan.VariantRef(b.variant("rejected", childPath, tree.id)), tree})
		}
		b.extra(target, plannerPath, planner, "winningPlan", "rejectedPlans")
	} else {
		b.extra(target, plannerPath, planner, "winningPlan")
		if rejected, ok := planner["rejectedPlans"].([]any); ok && len(rejected) != 0 {
			b.warn("cursor_alternatives", field(plannerPath, "rejectedPlans"), "Cursor alternatives are retained at cursor scope.")
		}
	}
	if stats == nil {
		return winner.id
	}
	if variants {
		b.mongoStats(plan.PlanRef(), stats, statsPath, "execution", "total")
		b.extra(plan.PlanRef(), statsPath, stats, "nReturned", "totalDocsExamined", "totalKeysExamined",
			"executionTimeMillis", "executionTimeMillisEstimate", "executionStages", "allPlansExecution")
	} else {
		// $cursor wrapper and executionStats can both report output. Keep cursor
		// execution totals under their own metric paths.
		start := len(b.result.Plan.Metrics)
		b.mongoStats(target, stats, statsPath, "execution", "total")
		for i := start; i < len(b.result.Plan.Metrics); i++ {
			b.result.Plan.Metrics[i].Scope = "cursor"
		}
		b.extra(target, statsPath, stats, "nReturned", "totalDocsExamined", "totalKeysExamined",
			"executionTimeMillis", "executionTimeMillisEstimate", "executionStages", "allPlansExecution")
	}
	if stage := stats["executionStages"]; stage != nil {
		execPath := field(statsPath, "executionStages")
		actual := b.obj(stage, execPath)
		if matchesMongoStage(winner, actual) {
			b.mongoExecutionStage(winner, actual, execPath, variants)
		} else {
			b.extension(target, execPath, "execution_tree", actual)
			b.warn("unmatched_execution_tree", execPath, "Execution tree retained without pairing stage metrics to planner nodes.")
		}
	}
	trialPath := field(statsPath, "allPlansExecution")
	for i, raw := range b.array(stats["allPlansExecution"], trialPath) {
		at := item(trialPath, i)
		sample := b.obj(raw, at)
		actual, _ := sample["executionStages"].(map[string]any)
		var matches []plan.Ref
		for _, c := range candidates {
			if matchesMongoStage(c.tree, actual) {
				matches = append(matches, c.ref)
			}
		}
		if len(matches) == 1 {
			b.mongoStats(matches[0], sample, at, "trial", "total")
			b.extension(matches[0], at, "trial_details", sample)
		} else {
			b.extension(target, at, "trial_details", sample)
			b.warn("unmatched_trial", at, "Candidate sample retained without a unique variant match.")
		}
	}
	return winner.id
}

func (b *builder) mongoPlannedStage(o object, path, namespace string) *mongoStage {
	if b.err != nil {
		return nil
	}
	if o["queryPlan"] != nil {
		childPath := field(path, "queryPlan")
		tree := b.mongoPlannedStage(b.obj(o["queryPlan"], childPath), childPath, namespace)
		if tree != nil {
			b.extra(plan.NodeRef(tree.id), path, o, "queryPlan")
		}
		return tree
	}
	name := str(o["stage"])
	if name == "" {
		b.fail(path, "missing MongoDB stage")
		return nil
	}
	n := plan.Node{Path: path, NativeName: name}
	var access string
	switch name {
	case "COLLSCAN":
		n.Kind, access = plan.Scan, "full_scan"
	case "IXSCAN", "DISTINCT_SCAN", "COUNT_SCAN":
		n.Kind, access = plan.Scan, "index_access"
	case "FETCH":
		n.Kind, access = plan.Fetch, "document_fetch"
	case "PROJECTION_COVERED", "PROJECTION_SIMPLE", "PROJECTION_DEFAULT":
		n.Kind = plan.Project
	case "SORT", "SORT_SIMPLE", "SORT_DEFAULT":
		n.Kind = plan.Sort
	case "LIMIT":
		n.Kind = plan.Limit
	case "GROUP":
		n.Kind = plan.Aggregate
	case "AND_HASH", "AND_SORTED", "OR", "SORT_MERGE":
		n.Kind = plan.Combine
	case "EQ_LOOKUP":
		n.Kind = plan.Lookup
	}
	if access != "" {
		n.Access = &plan.Access{SourceKind: "collection", Source: namespace, Method: access,
			Index: str(o["indexName"]), IndexKeys: b.keys[field(path, "keyPattern")]}
	}
	if name == "PROJECTION_COVERED" {
		n.Access = &plan.Access{Covering: boolean(true)}
	}
	predicate(&n, "filter", "mongodb", o["filter"])
	predicate(&n, "index_bounds", "mongodb", o["indexBounds"])
	n.OrderBy = b.mongoSort(o["sortPattern"], field(path, "sortPattern"))
	n.Limit = number(o["limitAmount"])
	tree := &mongoStage{id: b.node(n), native: o}
	b.extra(plan.NodeRef(tree.id), path, o, "stage", "inputStage", "inputStages", "indexName",
		"filter", "indexBounds", "sortPattern", "limitAmount")
	for _, k := range []string{"inputStage", "inputStages"} {
		if value := o[k]; value != nil {
			at := field(path, k)
			if k == "inputStage" {
				b.addMongoChild(tree, value, at, namespace)
			} else {
				for i, child := range b.array(value, at) {
					b.addMongoChild(tree, child, item(at, i), namespace)
				}
			}
		}
	}
	for _, k := range []string{"outerStage", "innerStage", "thenStage", "elseStage", "child"} {
		if o[k] != nil {
			b.warn("unmapped_stage_input", field(path, k), "Native subtree retained in an extension.")
		}
	}
	return tree
}

func (b *builder) addMongoChild(tree *mongoStage, value any, path, ns string) {
	child := b.mongoPlannedStage(b.obj(value, path), path, ns)
	if child != nil {
		b.edge(tree.id, child.id, plan.Input, len(tree.children), "", nil)
		tree.children = append(tree.children, child)
	}
}

// Classic execution and planner stages can be paired when names, selected
// indexes and ordered child structures agree. SBE is retained independently.
func matchesMongoStage(planned *mongoStage, actual object) bool {
	if planned == nil || actual == nil || str(planned.native["stage"]) != str(actual["stage"]) ||
		str(planned.native["indexName"]) != str(actual["indexName"]) {
		return false
	}
	if id := number(planned.native["planNodeId"]); id != nil {
		if other := number(actual["planNodeId"]); other == nil || *id != *other {
			return false
		}
	}
	children := mongoExecutionChildren(actual, "$")
	if len(children) != len(planned.children) {
		return false
	}
	for i, child := range children {
		if !matchesMongoStage(planned.children[i], child.native) {
			return false
		}
	}
	return true
}

type mongoExecChild struct {
	native object
	path   string
}

func mongoExecutionChildren(o object, path string) []mongoExecChild {
	var out []mongoExecChild
	if o["inputStage"] != nil {
		child, _ := o["inputStage"].(map[string]any)
		out = append(out, mongoExecChild{child, field(path, "inputStage")})
	}
	if list, ok := o["inputStages"].([]any); ok {
		for i, value := range list {
			child, _ := value.(map[string]any)
			out = append(out, mongoExecChild{child, item(field(path, "inputStages"), i)})
		}
	}
	return out
}

func (b *builder) mongoExecutionStage(tree *mongoStage, actual object, path string, topLevel bool) {
	ref := plan.NodeRef(tree.id)
	if topLevel {
		b.mongoStats(ref, actual, path, "execution", "total")
	} else {
		// Cursor totals are already attached to this node. Keep the root
		// iterator counters in native form to preserve their separate scope.
		b.extra(ref, path, actual, "inputStage", "inputStages")
	}
	b.metric(ref, field(path, "docsExamined"), actual["docsExamined"], "examined", "documents", "execution", "observed", "total", "count")
	b.metric(ref, field(path, "keysExamined"), actual["keysExamined"], "examined", "keys", "execution", "observed", "total", "count")
	if topLevel {
		b.extra(ref, path, actual, "nReturned", "totalDocsExamined", "totalKeysExamined", "executionTimeMillis",
			"executionTimeMillisEstimate", "docsExamined", "keysExamined", "inputStage", "inputStages")
	}
	for i, child := range mongoExecutionChildren(actual, path) {
		b.mongoExecutionStage(tree.children[i], child.native, child.path, true)
	}
}

func (b *builder) mongoStats(ref plan.Ref, o object, path, phase, accounting string) {
	b.metric(ref, field(path, "nReturned"), o["nReturned"], "output", "documents", phase, "observed", accounting, "count")
	b.metric(ref, field(path, "totalDocsExamined"), o["totalDocsExamined"], "examined", "documents", phase, "observed", accounting, "count")
	b.metric(ref, field(path, "totalKeysExamined"), o["totalKeysExamined"], "examined", "keys", phase, "observed", accounting, "count")
	b.metric(ref, field(path, "executionTimeMillis"), o["executionTimeMillis"], "duration", "execution", phase, "observed", accounting, "ms")
	b.metric(ref, field(path, "executionTimeMillisEstimate"), o["executionTimeMillisEstimate"], "duration", "elapsed_estimate", phase, "estimated", accounting, "ms")
}

func (b *builder) mongoSort(value any, path string) []plan.SortKey {
	o, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	var keys []plan.SortKey
	for _, key := range b.keys[path] {
		k := plan.SortKey{Expression: key}
		if dir := number(o[key]); dir != nil {
			switch dir.String() {
			case "1":
				k.Direction = "asc"
			case "-1":
				k.Direction = "desc"
			}
		}
		keys = append(keys, k)
	}
	return keys
}

func (b *builder) mongoPipeline(stages []any) string {
	root := ""
	for i, value := range stages {
		path := item("$/stages", i)
		o := b.obj(value, path)
		var name string
		for _, key := range b.keys[path] {
			if strings.HasPrefix(key, "$") {
				if name != "" {
					b.fail(path, "expected exactly one pipeline operation")
					return ""
				}
				name = key
			}
		}
		if name == "" {
			b.fail(path, "missing pipeline operation")
			return ""
		}
		if name == "$cursor" {
			if i != 0 {
				b.fail(path, "expected cursor first in the supported pipeline format")
				return ""
			}
			cursorPath := field(path, name)
			cursor := b.obj(o[name], cursorPath)
			plannerPath := field(cursorPath, "queryPlanner")
			stats, _ := cursor["executionStats"].(map[string]any)
			root = b.mongoQuery(b.obj(cursor["queryPlanner"], plannerPath), plannerPath, stats, field(cursorPath, "executionStats"), false)
			b.extra(plan.NodeRef(root), cursorPath, cursor, "queryPlanner", "executionStats")
			b.extra(plan.NodeRef(root), path, o, name)
			continue
		}
		n := plan.Node{Path: path, NativeName: name}
		details, _ := o[name].(map[string]any)
		switch name {
		case "$sort":
			n.Kind = plan.Sort
			if details["sortKey"] != nil {
				n.OrderBy = b.mongoSort(details["sortKey"], field(field(path, name), "sortKey"))
			} else {
				n.OrderBy = b.mongoSort(o[name], field(path, name))
			}
		case "$project", "$set", "$unset", "$addFields":
			n.Kind = plan.Project
		case "$group", "$count":
			n.Kind = plan.Aggregate
		case "$match":
			n.Kind = plan.Filter
			predicate(&n, "filter", "mongodb", o[name])
		case "$lookup":
			n.Kind = plan.Lookup
			n.Access = &plan.Access{SourceKind: "collection", Source: str(details["from"])}
			indexes := stringsOf(o["indexesUsed"])
			if len(indexes) == 1 {
				n.Access.Index = indexes[0]
			}
			if details["pipeline"] != nil {
				b.warn("lookup_pipeline_definition", field(field(path, name), "pipeline"), "Nested pipeline is a definition, retained without creating execution nodes or loops.")
			}
		case "$unwind":
			n.Kind = plan.Unnest
		case "$limit":
			n.Kind = plan.Limit
			n.Limit = number(o[name])
		}
		id := b.node(n)
		if root != "" {
			b.edge(id, root, plan.Input, 0, "", nil)
		}
		root = id
		ref := plan.NodeRef(id)
		b.mongoStats(ref, o, path, "execution", "total")
		b.extra(ref, path, o, "nReturned", "totalDocsExamined", "totalKeysExamined", "executionTimeMillis", "executionTimeMillisEstimate")
	}
	if root == "" {
		b.fail("$/stages", fmt.Sprintf("expected a pipeline root in %d stages", len(stages)))
	}
	return root
}
