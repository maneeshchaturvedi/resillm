package main

import (
	"flag"
	"fmt"
	"io"

	"github.com/resillm/resillm/internal/transcript"
)

const transcriptUsage = `Usage: resillm transcript export --dir <dir> --session <session> [--format jsonl|md]

Prints a recorded session. "jsonl" prints the raw transcript lines;
"md" renders a readable conversation with token and cost totals.
`

// runTranscriptCommand implements "resillm transcript ..." and returns an exit code
func runTranscriptCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "export" {
		_, _ = fmt.Fprint(stderr, transcriptUsage)
		return 2
	}

	fs := flag.NewFlagSet("transcript export", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", "transcripts", "Transcript directory (transcripts.dir in config)")
	session := fs.String("session", transcript.DefaultSession, "Session id (X-Resillm-Session value)")
	format := fs.String("format", "jsonl", "Output format: jsonl or md")
	fs.Usage = func() {
		_, _ = fmt.Fprint(stderr, transcriptUsage)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}

	if err := transcript.Export(stdout, *dir, *session, *format); err != nil {
		_, _ = fmt.Fprintf(stderr, "transcript export failed: %v\n", err)
		return 1
	}
	return 0
}
