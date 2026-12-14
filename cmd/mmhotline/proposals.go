package main

import (
	"errors"
	"flag"
	"strings"

	"mmhotline/internal/app"
)

func proposalsFlags(flags *flag.FlagSet, action string, in *app.ProposalsCommandRequest) func() error {
	switch action {
	case "show", "approve":
		flags.StringVar(&in.ProposalID, "proposal-id", "", "proposal ID")
		return func() error {
			if strings.TrimSpace(in.ProposalID) == "" {
				return errors.New("--proposal-id is required")
			}
			return nil
		}
	case "dismiss":
		flags.StringVar(&in.ProposalID, "proposal-id", "", "proposal ID")
		flags.StringVar(&in.Reason, "reason", "", "optional reason for dismissing")
		return func() error {
			if strings.TrimSpace(in.ProposalID) == "" {
				return errors.New("--proposal-id is required")
			}
			return nil
		}
	default:
		return func() error { return nil }
	}
}
