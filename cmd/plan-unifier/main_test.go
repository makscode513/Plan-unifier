package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"plan-unifier/plan"
)

func TestOutputFile(t *testing.T) {
	const native = `[{"Plan":{"Node Type":"New Scan"}}]`
	target := filepath.Join(t.TempDir(), "converted plan")
	for _, format := range []string{"json", "tree"} {
		t.Run(format, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			args := []string{"-db", "postgresql", "-output", format, "-output-file", target}
			if err := run(args, strings.NewReader(native), &stdout, &stderr); err != nil {
				t.Fatal(err)
			}
			if stdout.Len() != 0 {
				t.Fatalf("file output also went to stdout: %s", &stdout)
			}
			data, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			if format == "json" {
				var result plan.Result
				if err := json.Unmarshal(data, &result); err != nil {
					t.Fatal(err)
				}
				if len(result.Plan.Nodes) != 1 || len(result.Diagnostics) != 1 || stderr.Len() != 0 {
					t.Fatalf("expected the plan and diagnostic in the JSON file: %s", data)
				}
			} else if !bytes.Contains(data, []byte("selected v1")) ||
				bytes.Contains(data, []byte("unknown_operator")) ||
				!strings.Contains(stderr.String(), "unknown_operator") {
				t.Fatalf("expected tree in file and diagnostic on stderr: file=%s stderr=%s", data, &stderr)
			}
		})
	}
}

func TestOutputFileProtectsExistingData(t *testing.T) {
	const native = `[{"Plan":{"Node Type":"Seq Scan"}}]`
	target := filepath.Join(t.TempDir(), "original.json")
	if err := os.WriteFile(target, []byte(native), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"-db", "postgresql", "-input", target, "-output-file", target}
	if err := run(args, strings.NewReader(""), io.Discard, io.Discard); err == nil ||
		!strings.Contains(err.Error(), "same as the input") {
		t.Fatalf("expected protection against overwriting the input, got %v", err)
	}
	if err := run([]string{"-db", "postgresql", "-output-file", target},
		strings.NewReader("invalid JSON"), io.Discard, io.Discard); err == nil {
		t.Fatal("expected invalid input to fail")
	}
	renderErr := errors.New("interrupted render")
	if err := saveResult(target, strings.NewReader(native), func(w io.Writer) error {
		if _, err := io.WriteString(w, "partial output"); err != nil {
			return err
		}
		return renderErr
	}); !errors.Is(err, renderErr) {
		t.Fatalf("expected render error, got %v", err)
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != native {
		t.Fatalf("original file changed: %q, %v", data, err)
	}
}
