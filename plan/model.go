// Package plan defines the DBMS-independent diagnostic plan model.
package plan

import (
	"encoding/json"
	"fmt"
)

const SchemaVersion = "1.0"

type Source struct {
	DBMS          string `json:"dbms"`
	ServerVersion string `json:"server_version,omitempty"`
	Format        string `json:"format,omitempty"`
	FormatVersion string `json:"format_version,omitempty"`
	Mode          string `json:"mode,omitempty"`
}

type Result struct {
	Plan        Plan         `json:"plan"`
	Diagnostics []Diagnostic `json:"diagnostics,omitempty"`
}

type Plan struct {
	SchemaVersion string      `json:"schema_version"`
	Source        Source      `json:"source"`
	Variants      []Variant   `json:"variants"`
	Nodes         []Node      `json:"nodes"`
	Edges         []Edge      `json:"edges,omitempty"`
	Metrics       []Metric    `json:"metrics,omitempty"`
	Extensions    []Extension `json:"extensions,omitempty"`
}

type Variant struct {
	ID    string   `json:"id"`
	Role  string   `json:"role"`
	Roots []string `json:"roots"`
	Path  string   `json:"source_path"`
}

type Kind string

const (
	Unknown     Kind = "unknown"
	Scan        Kind = "scan"
	Fetch       Kind = "fetch"
	Filter      Kind = "filter"
	Project     Kind = "project"
	Sort        Kind = "sort"
	Limit       Kind = "limit"
	Aggregate   Kind = "aggregate"
	Join        Kind = "join"
	Lookup      Kind = "lookup"
	Materialize Kind = "materialize"
	Unnest      Kind = "unnest"
	Combine     Kind = "combine"
	Transfer    Kind = "transfer"
)

type Node struct {
	ID          string       `json:"id"`
	Kind        Kind         `json:"kind"`
	NativeName  string       `json:"native_name"`
	Path        string       `json:"source_path"`
	Access      *Access      `json:"access,omitempty"`
	Predicates  []Predicate  `json:"predicates,omitempty"`
	OrderBy     []SortKey    `json:"order_by,omitempty"`
	Limit       *json.Number `json:"limit,omitempty"`
	Aggregation *Aggregation `json:"aggregation,omitempty"`
	Join        *JoinInfo    `json:"join,omitempty"`
}

type Access struct {
	SourceKind string   `json:"source_kind,omitempty"`
	Source     string   `json:"source,omitempty"`
	Alias      string   `json:"alias,omitempty"`
	Method     string   `json:"method,omitempty"`
	Index      string   `json:"index,omitempty"`
	IndexKeys  []string `json:"index_keys,omitempty"`
	Covering   *bool    `json:"covering,omitempty"`
}

type Predicate struct {
	Role   string          `json:"role"`
	Syntax string          `json:"syntax"`
	Value  json.RawMessage `json:"value"`
}

type SortKey struct {
	Expression string `json:"expression"`
	Direction  string `json:"direction,omitempty"`
}

type Aggregation struct {
	Keys      []string `json:"keys,omitempty"`
	Functions []string `json:"functions,omitempty"`
	Strategy  string   `json:"strategy,omitempty"`
}

type JoinInfo struct {
	Type      string `json:"type,omitempty"`
	Algorithm string `json:"algorithm,omitempty"`
}

type EdgeKind string

const (
	Input              EdgeKind = "input"
	Subquery           EdgeKind = "subquery"
	MaterializedResult EdgeKind = "materialized_result"
)

type Edge struct {
	ID         string   `json:"id"`
	From       string   `json:"from"`
	To         string   `json:"to"`
	Kind       EdgeKind `json:"kind"`
	Position   int      `json:"position"`
	Role       string   `json:"role,omitempty"`
	Correlated *bool    `json:"correlated,omitempty"`
}

type Ref struct {
	Kind string `json:"kind"`
	ID   string `json:"id,omitempty"`
}

func NodeRef(id string) Ref    { return Ref{Kind: "node", ID: id} }
func VariantRef(id string) Ref { return Ref{Kind: "variant", ID: id} }
func PlanRef() Ref             { return Ref{Kind: "plan"} }

type Metric struct {
	Target     Ref         `json:"target"`
	Scope      string      `json:"scope"`
	Kind       string      `json:"kind"`
	Object     string      `json:"object"`
	Phase      string      `json:"phase"`
	ValueKind  string      `json:"value_kind"`
	Accounting string      `json:"accounting"`
	Unit       string      `json:"unit"`
	Value      json.Number `json:"value"`
	Path       string      `json:"source_path"`
}

type Extension struct {
	Namespace string          `json:"namespace"`
	Kind      string          `json:"kind"`
	Version   int             `json:"version"`
	Target    Ref             `json:"target"`
	Path      string          `json:"source_path"`
	Data      json.RawMessage `json:"data"`
}

type Diagnostic struct {
	Code    string `json:"code"`
	Path    string `json:"source_path"`
	Message string `json:"message"`
}

// Validate checks references, graph structure and metadata required by consumers.
func (p Plan) Validate() error {
	if p.SchemaVersion != SchemaVersion || p.Source.DBMS == "" || p.Source.Format == "" {
		return fmt.Errorf("invalid schema version or missing source metadata")
	}
	nodes := make(map[string]bool)
	for _, n := range p.Nodes {
		if n.ID == "" || nodes[n.ID] || n.Kind == "" || n.NativeName == "" || n.Path == "" {
			return fmt.Errorf("invalid or duplicate node %q", n.ID)
		}
		nodes[n.ID] = true
	}
	variants := make(map[string]bool)
	selected := 0
	for _, v := range p.Variants {
		if v.ID == "" || variants[v.ID] || len(v.Roots) == 0 || (v.Role != "selected" && v.Role != "rejected") {
			return fmt.Errorf("invalid variant %q", v.ID)
		}
		if v.Role == "selected" {
			selected++
		}
		variants[v.ID] = true
		for _, root := range v.Roots {
			if !nodes[root] {
				return fmt.Errorf("variant %s has missing root %s", v.ID, root)
			}
		}
	}
	if selected != 1 {
		return fmt.Errorf("expected one selected variant, got %d", selected)
	}

	edges := make(map[string]bool)
	children := make(map[string][]string)
	for _, e := range p.Edges {
		if e.ID == "" || edges[e.ID] || !nodes[e.From] || !nodes[e.To] || e.Position < 0 {
			return fmt.Errorf("invalid edge %q from %q to %q", e.ID, e.From, e.To)
		}
		switch e.Kind {
		case Input, Subquery, MaterializedResult:
		default:
			return fmt.Errorf("invalid edge kind %q", e.Kind)
		}
		edges[e.ID] = true
		children[e.From] = append(children[e.From], e.To)
	}
	// A node belongs to one variant. Shared inputs within a variant are valid.
	owner := make(map[string]string)
	active := make(map[string]bool)
	var visit func(string, string) error
	visit = func(id, variant string) error {
		if active[id] {
			return fmt.Errorf("cycle through node %s", id)
		}
		if previous := owner[id]; previous != "" {
			if previous != variant {
				return fmt.Errorf("node %s belongs to multiple variants", id)
			}
			return nil
		}
		owner[id], active[id] = variant, true
		for _, child := range children[id] {
			if err := visit(child, variant); err != nil {
				return err
			}
		}
		delete(active, id)
		return nil
	}
	for _, v := range p.Variants {
		for _, root := range v.Roots {
			if err := visit(root, v.ID); err != nil {
				return err
			}
		}
	}
	if len(owner) != len(nodes) {
		return fmt.Errorf("plan has unreachable nodes")
	}
	hasRef := func(ref Ref) bool {
		switch ref.Kind {
		case "plan":
			return ref.ID == ""
		case "variant":
			return variants[ref.ID]
		case "node":
			return nodes[ref.ID]
		case "edge":
			return edges[ref.ID]
		}
		return false
	}
	for _, m := range p.Metrics {
		if !hasRef(m.Target) || m.Scope == "" || m.Kind == "" || m.Object == "" || m.Unit == "" || m.Path == "" {
			return fmt.Errorf("invalid metric at %s", m.Path)
		}
		if (m.Phase != "planning" && m.Phase != "execution" && m.Phase != "trial") ||
			(m.ValueKind != "observed" && m.ValueKind != "estimated") ||
			(m.Accounting != "total" && m.Accounting != "per_loop_mean" && m.Accounting != "per_scan" &&
				m.Accounting != "join_prefix" && m.Accounting != "per_invocation" && m.Accounting != "unknown") {
			return fmt.Errorf("invalid metric context at %s", m.Path)
		}
		if m.Value == "" {
			return fmt.Errorf("metric without a value at %s", m.Path)
		}
		if _, err := json.Marshal(m.Value); err != nil {
			return fmt.Errorf("invalid metric number at %s: %w", m.Path, err)
		}
	}
	for _, x := range p.Extensions {
		if !hasRef(x.Target) || x.Namespace == "" || x.Kind == "" || x.Path == "" || x.Version < 1 || !json.Valid(x.Data) {
			return fmt.Errorf("invalid extension %s/%s", x.Namespace, x.Kind)
		}
	}
	return nil
}
