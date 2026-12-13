package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"

	"mmhotline/internal/app"
)

func systemSummaryFlags(flags *flag.FlagSet, action string, in *app.SystemSummaryCommandRequest) func() error {
	switch action {
	case "record":
		fromStdin := flags.Bool("stdin", false, "read one JSON object with check_id, label, status, summary, and optional expected_every_days from standard input")
		flags.StringVar(&in.CheckID, "check-id", "", "check identifier (lower-case letters, digits, hyphens, underscores)")
		flags.StringVar(&in.Label, "label", "", "plain-English check label shown in the system summary")
		flags.StringVar(&in.Status, "status", "", "ok, warn, failed, or skipped")
		flags.StringVar(&in.Summary, "summary", "", "short one-line summary of the latest outcome")
		flags.Func("expected-every-days", "days before the check counts as overdue (0 turns overdue checking off; default 8)", func(value string) error {
			n, err := strconv.Atoi(value)
			if err != nil {
				return errors.New("must be a whole number")
			}
			in.ExpectedEveryDays = &n
			return nil
		})
		return func() error {
			if *fromStdin {
				if in.CheckID != "" || in.Label != "" || in.Status != "" || in.Summary != "" || in.ExpectedEveryDays != nil {
					return errors.New("use either --stdin or --check-id/--label/--status/--summary, not both")
				}
				decoder := json.NewDecoder(io.LimitReader(os.Stdin, 64*1024))
				decoder.DisallowUnknownFields()
				if err := decoder.Decode(in); err != nil {
					return fmt.Errorf("read system summary check JSON from standard input: %w", err)
				}
				if err := decoder.Decode(new(any)); err != io.EOF {
					return errors.New("standard input must hold exactly one JSON object")
				}
			}
			if in.CheckID == "" {
				return errors.New("--check-id is required")
			}
			if in.Label == "" {
				return errors.New("--label is required")
			}
			if in.Status == "" {
				return errors.New("--status is required")
			}
			if in.Summary == "" {
				return errors.New("--summary is required")
			}
			return nil
		}
	case "remove-check":
		flags.StringVar(&in.CheckID, "check-id", "", "check identifier to remove")
		return func() error {
			if in.CheckID == "" {
				return errors.New("--check-id is required")
			}
			return nil
		}
	case "preview", "send-now":
		flags.BoolVar(&in.FactsOnly, "facts-only", false, "write the deterministic facts summary directly without calling the triage agent")
		return func() error { return nil }
	default:
		return func() error { return nil }
	}
}
