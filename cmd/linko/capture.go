package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/monsterxx03/linko/pkg/config"
	"github.com/monsterxx03/linko/pkg/proxy"
	"github.com/monsterxx03/linko/pkg/record"
	"github.com/spf13/cobra"
)

var (
	captureFor      time.Duration
	captureHosts    string
	captureOutput   string
	captureRaw      bool
	captureServer   string
	captureJSON     bool
	captureLogLevel string
)

var captureCmd = &cobra.Command{
	Use:   "capture",
	Short: "Run a bounded capture session and save a .linko.jsonl recording",
	Long: `Capture runs a bounded MITM capture session and writes everything it sees to a
single .linko.jsonl recording, then prints a summary.

By default it starts a temporary MITM proxy (requires sudo for firewall rules),
waits until it is ready, captures until --for elapses (or Ctrl+C), restores the
firewall rules and prints the summary. The admin server is not started.

With --server it attaches to an already running linko admin API instead of
starting a proxy (the old "record" behavior, no sudo needed).`,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE:          runCapture,
}

func init() {
	captureCmd.Flags().DurationVar(&captureFor, "for", 0, "Capture duration (e.g. 10s); 0 = until Ctrl+C")
	captureCmd.Flags().StringVar(&captureHosts, "host", "", "Comma-separated domains to MITM (supports *.example.com); empty = all HTTPS traffic")
	captureCmd.Flags().StringVarP(&captureOutput, "output", "o", "", "Recording output path (default linko-capture-<timestamp>.linko.jsonl)")
	captureCmd.Flags().BoolVar(&captureRaw, "raw", false, "Keep sensitive request/response headers unmasked in the recording")
	captureCmd.Flags().StringVar(&captureServer, "server", "", "Attach to a running linko admin API (e.g. http://localhost:9810) instead of starting a proxy")
	captureCmd.Flags().BoolVar(&captureJSON, "json", false, "Print the capture summary as JSON")
	captureCmd.Flags().StringVar(&captureLogLevel, "log-level", "warn", "Log level on stderr (debug, info, warn, error)")
}

// bindRecordFlags keeps the mitm/serve --record flags available; capture is the
// standalone bounded-session command.
func bindRecordFlags(cmd *cobra.Command, outPath *string, raw *bool) {
	cmd.Flags().StringVar(outPath, "record", "", "Write MITM traffic and LLM events to a single .linko.jsonl recording file")
	cmd.Flags().BoolVar(raw, "record-raw", false, "Keep sensitive request/response headers unmasked in recordings")
}

func runCapture(cmd *cobra.Command, args []string) error {
	if captureFor < 0 {
		return errors.New("--for must be >= 0")
	}
	outPath := captureOutput
	if outPath == "" {
		outPath = fmt.Sprintf("linko-capture-%s.linko.jsonl", time.Now().Format("20060102-150405"))
	}
	if captureServer != "" {
		return captureFromServer(outPath)
	}
	return captureLocally(outPath)
}

// captureFromServer records from an already running linko admin API.
func captureFromServer(outPath string) error {
	writer, err := record.NewFileWriter(outPath, !captureRaw)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if captureFor > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, captureFor)
		defer cancel()
	}

	if captureFor > 0 {
		fmt.Fprintf(os.Stderr, "capturing from %s for %s -> %s (masked=%v)\n", captureServer, captureFor, outPath, !captureRaw)
	} else {
		fmt.Fprintf(os.Stderr, "capturing from %s -> %s (masked=%v), press Ctrl+C to stop\n", captureServer, outPath, !captureRaw)
	}

	start := time.Now()
	if err := record.RecordSSEStreams(ctx, captureServer, writer); err != nil {
		_ = writer.Close()
		if writer.EventCount() == 0 {
			_ = os.Remove(outPath)
		}
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	return printCaptureSummary(outPath, time.Since(start))
}

// captureLocally starts a temporary MITM proxy, captures for the configured
// window, restores firewall rules, and prints the summary.
func captureLocally(outPath string) error {
	if os.Geteuid() != 0 {
		return errors.New("capture needs root for firewall rules; run it with sudo (or use --server to attach to a running linko)")
	}

	cfg := config.DefaultConfig()
	if systemDNS := getSystemDNS(); len(systemDNS) > 0 {
		cfg.DNS.DomesticDNS = systemDNS
	}
	cfg.Admin.Enable = false
	cfg.Upstream.Enable = false
	cfg.Server.LogLevel = captureLogLevel
	if captureHosts != "" {
		hosts := splitCSV(captureHosts)
		cfg.MITM.Whitelist = hosts
		cfg.Firewall.ForceProxyHosts = hosts
	}

	if err := syscall.Setgid(cfg.MITM.GID); err != nil {
		return fmt.Errorf("failed to set gid %d (run with sudo): %w", cfg.MITM.GID, err)
	}

	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{
		Level: parseLogLevel(captureLogLevel),
	}))
	slog.SetDefault(logger)

	var readyAt time.Time
	sc := &ServerConfig{
		ForceMITM:  true,
		EnableDNS:  false,
		RecordPath: outPath,
		RecordRaw:  captureRaw,
		RedirectOption: proxy.RedirectOption{
			RedirectHTTPS: true,
			ForceIPv4:     true,
		},
		StopAfter: captureFor,
		OnReady: func() {
			readyAt = time.Now()
			if captureFor > 0 {
				fmt.Fprintf(os.Stderr, "capture ready: proxy on 127.0.0.1:%s, window %s, Ctrl+C to stop early\n", cfg.ProxyPort(), captureFor)
			} else {
				fmt.Fprintf(os.Stderr, "capture ready: proxy on 127.0.0.1:%s, Ctrl+C to stop\n", cfg.ProxyPort())
			}
		},
	}

	if err := RunServer(cfg, sc, logger); err != nil {
		return err
	}
	if readyAt.IsZero() {
		readyAt = time.Now()
	}
	return printCaptureSummary(outPath, time.Since(readyAt))
}

type captureSummary struct {
	File          string                        `json:"file"`
	Masked        bool                          `json:"masked"`
	DurationMs    int64                         `json:"duration_ms"`
	EventsTotal   int                           `json:"events_total"`
	Requests      int                           `json:"requests"`
	Hosts         []record.HostStat             `json:"hosts,omitempty"`
	StatusCodes   map[string]int                `json:"status_codes,omitempty"`
	Conversations []record.ConversationOverview `json:"conversations,omitempty"`
}

func printCaptureSummary(path string, elapsed time.Duration) error {
	rec, err := record.LoadRecording(path)
	if err != nil {
		return fmt.Errorf("failed to read recording %s: %w", path, err)
	}
	st := rec.Stats(nil)
	sum := captureSummary{
		File:        path,
		Masked:      st.Masked,
		DurationMs:  elapsed.Milliseconds(),
		EventsTotal: st.EventsTotal,
		Requests:    st.Requests,
		Hosts:       st.Hosts,
		StatusCodes: st.StatusCodes,
	}
	for _, c := range rec.Conversations() {
		sum.Conversations = append(sum.Conversations, c.Overview())
	}

	if captureJSON {
		enc := json.NewEncoder(os.Stdout)
		return enc.Encode(sum)
	}

	fmt.Printf("captured %s -> %s (masked=%v, %d events)\n", elapsed.Round(10*time.Millisecond), path, sum.Masked, sum.EventsTotal)
	if sum.Requests == 0 && len(sum.Conversations) == 0 {
		fmt.Println("no traffic captured")
		return nil
	}
	fmt.Printf("requests: %d\n", sum.Requests)
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	for _, h := range sum.Hosts {
		fmt.Fprintf(tw, "  %s\t%d\n", h.Host, h.Requests)
	}
	_ = tw.Flush()
	if len(sum.StatusCodes) > 0 {
		parts := make([]string, 0, len(sum.StatusCodes))
		for _, code := range sortedStatusKeys(sum.StatusCodes) {
			parts = append(parts, fmt.Sprintf("%s=%d", code, sum.StatusCodes[code]))
		}
		fmt.Printf("status: %s\n", strings.Join(parts, ", "))
	}
	if len(sum.Conversations) > 0 {
		fmt.Printf("conversations: %d\n", len(sum.Conversations))
		for _, c := range sum.Conversations {
			model := c.Model
			if model == "" {
				model = "-"
			}
			status := c.Status
			if status == "" {
				status = "-"
			}
			fmt.Printf("  %s\t%s\t%s\tmessages=%d\ttokens=%d\n", c.ID, model, status, c.MessageCount, c.TotalTokens)
		}
	}
	return nil
}

// splitCSV splits a comma-separated flag value, trimming blanks.
func splitCSV(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}
