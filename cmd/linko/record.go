package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/monsterxx03/linko/pkg/record"
	"github.com/spf13/cobra"
)

var (
	recordServerURL string
	recordOutput    string
	recordRaw       bool
)

var recordCmd = &cobra.Command{
	Use:   "record",
	Short: "Record MITM traffic and LLM conversations from a running linko server",
	Long:  `Connect to a running linko Admin API and save live MITM traffic and LLM conversation events into a single replayable .linko.jsonl file. Press Ctrl+C to stop and finish saving.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		outPath := recordOutput
		if outPath == "" {
			outPath = fmt.Sprintf("linko-recording-%s.linko.jsonl", time.Now().Format("20060102-150405"))
		}

		writer, err := record.NewFileWriter(outPath, !recordRaw)
		if err != nil {
			return err
		}
		defer writer.Close()

		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()

		fmt.Fprintf(os.Stderr, "Recording from %s -> %s (masked=%v). Press Ctrl+C to stop...\n", recordServerURL, outPath, !recordRaw)
		if err := record.RecordSSEStreams(ctx, recordServerURL, writer); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "Saved %d events to %s\n", writer.EventCount(), outPath)
		return nil
	},
}

func bindRecordFlags(cmd *cobra.Command, outPath *string, raw *bool) {
	cmd.Flags().StringVar(outPath, "record", "", "Write MITM traffic and LLM events to a single .linko.jsonl recording file")
	cmd.Flags().BoolVar(raw, "record-raw", false, "Keep sensitive request/response headers unmasked in recordings")
}

func init() {
	recordCmd.Flags().StringVarP(&recordServerURL, "server", "s", "http://localhost:9810", "Linko Admin API base URL")
	recordCmd.Flags().StringVarP(&recordOutput, "output", "o", "", "Output recording file path (default: linko-recording-<timestamp>.linko.jsonl)")
	recordCmd.Flags().BoolVar(&recordRaw, "raw", false, "Keep sensitive request/response headers unmasked in the recording")
}
