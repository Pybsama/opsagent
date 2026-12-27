// Command crirequests summarizes one bounded, synthetic CRI export from stdin.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/sky-bai/opsagent/pkg/outcomes"
)

func run(ctx context.Context, in io.Reader, out io.Writer) error {
	r, err := outcomes.ReadCRI(ctx, in, outcomes.CRIOptions{
		Options: outcomes.Options{
			Service:  "orders-api",
			End:      time.Date(2026, 1, 8, 1, 35, 0, 0, time.UTC),
			Duration: 5 * time.Minute,
		},
		Route:          "/checkout",
		Method:         "POST",
		RequestMessage: "request.done",
	})
	if err != nil {
		return err
	}

	// Write only after the entire input has been validated.
	rate := "unavailable"
	if r.FailureRate != nil {
		rate = fmt.Sprintf("%.2f%%", *r.FailureRate*100)
	}
	_, err = fmt.Fprintf(out, "%d lines\n%d matched\n%d filtered\nP95 %dms\n%d unknown business outcomes\nfailure rate %s\n",
		r.Lines, r.Matched, r.Filtered, r.P95MS, r.Unknown, rate)
	return err
}

func main() {
	if err := run(context.Background(), os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
