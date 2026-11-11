package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"text/tabwriter"

	"gopkg.in/yaml.v3"
)

// Format is an output format selected with -o, kubectl-style.
type Format string

const (
	FormatTabular Format = "tabular"
	FormatJSON    Format = "json"
	FormatYAML    Format = "yaml"
)

func parseFormat(s string) (Format, error) {
	switch Format(s) {
	case FormatTabular, FormatJSON, FormatYAML:
		return Format(s), nil
	default:
		return "", fmt.Errorf("unknown output format %q (supported: tabular, json, yaml)", s)
	}
}

// printResult renders a command result. headers/rows feed the tabular
// view; v is the structured value marshalled for json/yaml.
func printResult(w io.Writer, f Format, headers []string, rows [][]string, v any) error {
	switch f {
	case FormatJSON:
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	case FormatYAML:
		enc := yaml.NewEncoder(w)
		defer enc.Close()
		return enc.Encode(v)
	default:
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		writeRow(tw, headers)
		for _, row := range rows {
			writeRow(tw, row)
		}
		return tw.Flush()
	}
}

func writeRow(w io.Writer, cells []string) {
	for i, c := range cells {
		if i > 0 {
			fmt.Fprint(w, "\t")
		}
		fmt.Fprint(w, c)
	}
	fmt.Fprintln(w)
}
