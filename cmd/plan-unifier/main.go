package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"plan-unifier/convert"
	"plan-unifier/plan"
)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("plan-unifier", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var source plan.Source
	flags.StringVar(&source.DBMS, "db", "", "postgresql, mysql or mongodb")
	flags.StringVar(&source.Format, "format", "", "json, extended-json or tree (MySQL)")
	flags.StringVar(&source.ServerVersion, "server-version", "", "native server version, if known")
	flags.StringVar(&source.FormatVersion, "format-version", "", "native schema version, if known")
	flags.StringVar(&source.Mode, "mode", "", "native EXPLAIN mode, if known")
	file := flags.String("input", "-", "one EXPLAIN file, or - for stdin")
	output := flags.String("output", "json", "json or tree")
	outputFile := flags.String("output-file", "", "save the result to this file (default: stdout)")
	rejected := flags.Bool("all-variants", false, "show rejected variants in tree output")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if source.DBMS == "" || flags.NArg() != 0 || (*output != "json" && *output != "tree") {
		return fmt.Errorf("provide -db, a valid -output and no positional arguments (see -help)")
	}
	if *file != "-" {
		input, err := os.Open(*file)
		if err != nil {
			return err
		}
		defer input.Close()
		stdin = input
	}
	data, err := io.ReadAll(stdin)
	if err != nil {
		return err
	}
	result, err := convert.Convert(context.Background(), source, data)
	if err != nil {
		return err
	}
	if *output == "tree" {
		for _, d := range result.Diagnostics {
			fmt.Fprintf(stderr, "%s %s: %s\n", d.Code, d.Path, d.Message)
		}
	}
	render := func(out io.Writer) error {
		if *output == "tree" {
			return plan.WriteTree(out, result.Plan, *rejected)
		}
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		encoder.SetEscapeHTML(false)
		return encoder.Encode(result)
	}
	if *outputFile == "" {
		return render(stdout)
	}
	if err := saveResult(*outputFile, stdin, render); err != nil {
		return fmt.Errorf("save result to %q: %w", *outputFile, err)
	}
	return nil
}

func saveResult(path string, input io.Reader, render func(io.Writer) error) error {
	if source, ok := input.(*os.File); ok {
		if destination, err := os.Stat(path); err == nil {
			if original, err := source.Stat(); err == nil && os.SameFile(original, destination) {
				return fmt.Errorf("output file is the same as the input file")
			}
		}
	}
	// Write beside the destination so an interrupted or failed write cannot
	// truncate an earlier result and the final rename stays on one volume.
	temp, err := os.CreateTemp(filepath.Dir(path), ".plan-unifier-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	writeErr := render(temp)
	closeErr := temp.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(temp.Name(), path)
}
