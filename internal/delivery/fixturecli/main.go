// Command fixturecli is an offline fixture-only entry point for exercising
// internal/delivery against temporary local bare repositories. It is NOT a
// user-facing corex verb and must not be registered in cmd/corex.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/loaful/corex/internal/delivery"
	"github.com/loaful/corex/internal/out"
)

func main() {
	os.Exit(run(context.Background(), os.Args[1:], out.OS().Stdout))
}

func run(ctx context.Context, args []string, stdout io.Writer) int {
	fs := flag.NewFlagSet("fixturecli", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		repo          string
		remote        string
		allowancePath string
		reviewed      string
		targetRef     string
		opID          string
		receiptsPath  string
	)
	fs.StringVar(&repo, "repo", "", "local repository path")
	fs.StringVar(&remote, "remote", "", "target local bare repository path or remote name")
	fs.StringVar(&allowancePath, "allowance", "", "allowance JSON file path")
	fs.StringVar(&reviewed, "reviewed", "", "exact reviewed commit OID")
	fs.StringVar(&targetRef, "ref", "", "target full ref")
	fs.StringVar(&opID, "op-id", "", "idempotency operation ID")
	fs.StringVar(&receiptsPath, "receipts", "", "receipts JSONL file path")

	if err := fs.Parse(args); err != nil {
		return emitResult(stdout, delivery.Result{
			Status: delivery.StatusFailed,
			Reason: fmt.Sprintf("parse flags: %v", err),
		})
	}
	if fs.NArg() > 0 {
		return emitResult(stdout, delivery.Result{
			Status: delivery.StatusFailed,
			Reason: fmt.Sprintf("unexpected positional arguments: %s", strings.Join(fs.Args(), " ")),
		})
	}
	if strings.TrimSpace(allowancePath) == "" {
		return emitResult(stdout, delivery.Result{
			Status: delivery.StatusFailed,
			OpID:   opID,
			Ref:    targetRef,
			New:    reviewed,
			Reason: "missing --allowance path",
		})
	}

	allowance, err := delivery.LoadAllowance(allowancePath)
	if err != nil {
		return emitResult(stdout, delivery.Result{
			Status: delivery.StatusFailed,
			OpID:   opID,
			Ref:    targetRef,
			New:    reviewed,
			Reason: err.Error(),
		})
	}

	pub := delivery.NewPublisher()
	res := pub.Publish(ctx, delivery.Request{
		Repo:         repo,
		Remote:       remote,
		Allowance:    allowance,
		Reviewed:     reviewed,
		TargetRef:    targetRef,
		OpID:         opID,
		ReceiptsPath: receiptsPath,
	})
	return emitResult(stdout, res)
}

func emitResult(w io.Writer, res delivery.Result) int {
	b, err := json.Marshal(res)
	if err != nil {
		_, _ = fmt.Fprintf(w, "{\"status\":\"failed\",\"reason\":\"marshal result error\"}\n")
		return 1
	}
	if _, err := w.Write(append(b, '\n')); err != nil {
		return 1
	}
	return res.ExitCode()
}
