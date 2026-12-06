package convert_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"plan-unifier/convert"
	"plan-unifier/plan"
)

func loadPlan(t *testing.T, db, file string) plan.Result {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "testdata", db, file))
	if err != nil {
		t.Fatal(err)
	}
	source := plan.Source{DBMS: db}
	if filepath.Ext(file) == ".tree" {
		source.Format = "tree"
	}
	r, err := convert.Convert(context.Background(), source, data)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestCorpus(t *testing.T) {
	for _, db := range []string{"postgresql", "mysql", "mongodb"} {
		files, err := os.ReadDir(filepath.Join("..", "testdata", db))
		if err != nil || len(files) == 0 {
			t.Fatalf("%s corpus: %v", db, err)
		}
		for _, file := range files {
			t.Run(db+"/"+file.Name(), func(t *testing.T) {
				r := loadPlan(t, db, file.Name())
				data, err := json.Marshal(r)
				if err != nil {
					t.Fatal(err)
				}
				var restored plan.Result
				if err := json.Unmarshal(data, &restored); err != nil {
					t.Fatal(err)
				}
				var out bytes.Buffer
				if err := plan.WriteTree(&out, restored.Plan, true); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(out.String(), "selected v1\n") || len(restored.Plan.Nodes) == 0 {
					t.Fatalf("no selected tree: %s", out.String())
				}
			})
		}
	}
}

func findNode(t *testing.T, p plan.Plan, name string) plan.Node {
	t.Helper()
	for _, n := range p.Nodes {
		if strings.HasPrefix(n.NativeName, name) {
			return n
		}
	}
	t.Fatalf("missing node %q", name)
	return plan.Node{}
}

func hasMetric(p plan.Plan, ref plan.Ref, kind, object, value, phase, accounting string) bool {
	for _, m := range p.Metrics {
		if m.Target == ref && m.Kind == kind && m.Object == object && m.Value.String() == value &&
			m.Phase == phase && m.Accounting == accounting {
			return true
		}
	}
	return false
}

func nativeValue(p plan.Plan, ref plan.Ref, field, value string) bool {
	for _, x := range p.Extensions {
		if x.Target != ref || x.Kind != "native_properties" {
			continue
		}
		var native map[string]json.RawMessage
		if json.Unmarshal(x.Data, &native) == nil && string(native[field]) == value {
			return true
		}
	}
	return false
}

func TestBaseAccess(t *testing.T) {
	for _, tc := range []struct {
		db, before, after, beforeMethod, afterMethod string
	}{
		{"postgresql", "Seq Scan", "Bitmap Index Scan", "full_scan", "bitmap_access"},
		{"mysql", "ALL", "ref", "full_scan", "index_lookup"},
		{"mongodb", "COLLSCAN", "IXSCAN", "full_scan", "index_access"},
	} {
		t.Run(tc.db, func(t *testing.T) {
			before := findNode(t, loadPlan(t, tc.db, "b01.json").Plan, tc.before)
			after := findNode(t, loadPlan(t, tc.db, "b02.json").Plan, tc.after)
			if before.Access == nil || after.Access == nil ||
				before.Access.Method != tc.beforeMethod || after.Access.Method != tc.afterMethod || after.Access.Index == "" {
				t.Fatalf("unexpected access change: %+v -> %+v", before, after)
			}
		})
	}
}

func TestPostgresBitmapAndSubquery(t *testing.T) {
	p := loadPlan(t, "postgresql", "pg01.json").Plan
	bitmap := findNode(t, p, "BitmapOr")
	children := 0
	for _, e := range p.Edges {
		if e.From == bitmap.ID {
			children++
		}
	}
	if children != 2 || !nativeValue(p, plan.NodeRef(bitmap.ID), "Actual Rows", "0.0") {
		t.Fatalf("expected two bitmap branches and native zero for BitmapOr")
	}
	for _, m := range p.Metrics {
		if m.Target == plan.NodeRef(bitmap.ID) && m.Kind == "output" {
			t.Fatal("bitmap was treated as row output")
		}
	}
	if heap := findNode(t, p, "Bitmap Heap Scan"); !hasMetric(p, plan.NodeRef(heap.ID), "output", "rows", "150.0", "execution", "per_loop_mean") {
		t.Fatal("missing row output of bitmap heap scan")
	}
	p = loadPlan(t, "postgresql", "s08.json").Plan
	for _, e := range p.Edges {
		if e.Kind == plan.Subquery && e.Role == "subplan" {
			inner := findNode(t, p, "Bitmap Heap Scan")
			ref := plan.NodeRef(inner.ID)
			if hasMetric(p, ref, "output", "rows", "10.0", "execution", "per_loop_mean") &&
				hasMetric(p, ref, "loops", "invocations", "20", "execution", "total") {
				return
			}
		}
	}
	t.Fatal("SubPlan or its per-loop metrics were lost")
}

func TestMySQLFormats(t *testing.T) {
	legacy := loadPlan(t, "mysql", "b01.json").Plan
	n := findNode(t, legacy, "ALL")
	ref := plan.NodeRef(n.ID)
	if !hasMetric(legacy, ref, "examined", "rows", "10000", "planning", "per_scan") ||
		!hasMetric(legacy, ref, "output", "rows", "1000", "planning", "join_prefix") {
		t.Fatal("legacy estimates were conflated or lost")
	}
	for _, file := range []string{"my01.json", "my01.tree"} {
		p := loadPlan(t, "mysql", file).Plan
		materialize := findNode(t, p, "Materialize")
		var consumer string
		for _, e := range p.Edges {
			if e.To == materialize.ID && e.Kind == plan.MaterializedResult {
				consumer = e.From
			}
		}
		if consumer == "" {
			t.Fatalf("%s: missing materialized result edge", file)
		}
		if file == "my01.tree" &&
			(!hasMetric(p, plan.NodeRef(materialize.ID), "loops", "invocations", "1", "execution", "total") ||
				!hasMetric(p, plan.NodeRef(consumer), "loops", "invocations", "10", "execution", "total")) {
			t.Fatal("materialization and index lookups have different loop counts")
		}
	}
	for _, file := range []string{"s08.json", "s08.tree"} {
		p := loadPlan(t, "mysql", file).Plan
		count := 0
		for _, e := range p.Edges {
			if e.Kind == plan.Subquery && e.Correlated != nil && *e.Correlated {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("%s: expected one correlated subquery", file)
		}
	}
}

func TestMongoPipelineAndAlternatives(t *testing.T) {
	covered := loadPlan(t, "mongodb", "s04.json").Plan
	project := findNode(t, covered, "PROJECTION_COVERED")
	if project.Access == nil || project.Access.Covering == nil || !*project.Access.Covering ||
		!hasMetric(covered, plan.PlanRef(), "examined", "documents", "0", "execution", "total") {
		t.Fatal("covered plan must retain the actual zero examined documents")
	}
	sorted := loadPlan(t, "mongodb", "s05.json").Plan
	n := findNode(t, sorted, "SORT")
	if n.Limit == nil || n.Limit.String() != "10" || len(n.OrderBy) != 2 ||
		n.OrderBy[0].Expression != "amount" || n.OrderBy[0].Direction != "desc" || n.OrderBy[1].Expression != "_id" {
		t.Fatalf("sort key order or embedded limit lost: %+v", n)
	}
	lookup := loadPlan(t, "mongodb", "s08.json").Plan
	ref := plan.NodeRef(findNode(t, lookup, "$lookup").ID)
	if !hasMetric(lookup, ref, "examined", "documents", "200", "execution", "total") ||
		!hasMetric(lookup, ref, "examined", "keys", "200", "execution", "total") {
		t.Fatal("missing lookup counters")
	}
	for _, m := range lookup.Metrics {
		if m.Target == ref && m.Kind == "loops" {
			t.Fatal("lookup loops inferred from scan counters")
		}
	}
	mg02 := loadPlan(t, "mongodb", "mg02.json").Plan
	if len(mg02.Variants) != 3 || mg02.Variants[1].Role != "rejected" || mg02.Variants[2].Role != "rejected" ||
		!hasMetric(mg02, plan.PlanRef(), "output", "documents", "81", "execution", "total") {
		t.Fatalf("incorrect variants or winner totals: %+v", mg02.Variants)
	}
	count := 0
	for _, m := range mg02.Metrics {
		if m.Kind == "output" && m.Phase == "trial" && m.Target.Kind == "variant" {
			count++
		}
	}
	if count != 3 {
		t.Fatalf("expected three paired candidate observations, got %d", count)
	}
}

func TestUnknownAndInvalidInputs(t *testing.T) {
	source := plan.Source{DBMS: "postgresql"}
	r, err := convert.Convert(context.Background(), source, []byte(`[{"Plan":{
		"Node Type":"Future Scan","Future Attribute":17,"Plans":[{"Node Type":"Seq Scan"}]
	}}]`))
	if err != nil || r.Plan.Nodes[0].Kind != plan.Unknown || len(r.Plan.Edges) != 1 ||
		len(r.Diagnostics) != 1 || r.Diagnostics[0].Code != "unknown_operator" ||
		!nativeValue(r.Plan, plan.NodeRef("n1"), "Future Attribute", "17") {
		t.Fatalf("unknown node lost: %+v, %v", r, err)
	}
	for _, input := range []string{`[]`, `[{"Plan":null}]`, `[{"Plan":{"Node Type":"Sort","Plans":true}}]`,
		`[{"Plan":{"Node Type":"Sort","Node Type":"Seq Scan"}}]`, `[] []`, `[{"Plan":}`} {
		if _, err := convert.Convert(context.Background(), source, []byte(input)); err == nil {
			t.Fatalf("invalid input accepted: %s", input)
		}
	}
}
