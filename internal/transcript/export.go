package transcript

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// Truncation limits for the markdown export
const (
	maxUserTextChars      = 2000
	maxAssistantTextChars = 4000
	maxToolInputChars     = 300
	maxToolResultChars    = 500
)

// Export writes the session's transcript to out in "jsonl" or "md" format
func Export(out io.Writer, dir, session, format string) error {
	path := filepath.Join(dir, SanitizeSession(session)+".jsonl")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrNoSession, path)
	}
	if err != nil {
		return fmt.Errorf("reading transcript: %w", err)
	}

	switch format {
	case "", "jsonl":
		_, err := out.Write(data)
		return err
	case "md", "markdown":
		entries, skipped := ParseEntries(data)
		return RenderMarkdown(out, SanitizeSession(session), entries, skipped)
	default:
		return fmt.Errorf("unknown format %q (want jsonl or md)", format)
	}
}

// ParseEntries decodes JSONL transcript data, returning entries and the
// number of malformed lines skipped.
func ParseEntries(data []byte) ([]Entry, int) {
	var entries []Entry
	skipped := 0
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 1024*1024), 256*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var e Entry
		if err := json.Unmarshal(line, &e); err != nil {
			skipped++
			continue
		}
		entries = append(entries, e)
	}
	return entries, skipped
}

// RenderMarkdown renders a reviewer-friendly conversation with totals.
// Each request shows the newest user turn (prompt or tool results) and the
// assistant's reply; earlier history is not repeated.
func RenderMarkdown(out io.Writer, session string, entries []Entry, skipped int) error {
	var b strings.Builder

	var (
		total                usageTotals
		cost                 float64
		errorsCount, retries int
		byEndpoint           = map[string]int{}
		models               = map[string]int{}
		toolCalls            = map[string]int{}
	)
	for _, e := range entries {
		byEndpoint[e.Endpoint]++
		if e.Model != "" {
			models[e.Model]++
		}
		if e.Usage != nil {
			total.add(e.Usage.InputTokens, e.Usage.OutputTokens, e.Usage.CacheCreationInputTokens, e.Usage.CacheReadInputTokens)
		}
		cost += e.CostUSD
		retries += e.Retries
		if e.Status >= 400 {
			errorsCount++
		}
		for _, tc := range responseBlocks(e) {
			if tc.kind == "tool_call" {
				toolCalls[tc.name]++
			}
		}
	}

	fmt.Fprintf(&b, "# Transcript: %s\n\n", session)
	fmt.Fprintf(&b, "- **Requests:** %d (%s)\n", len(entries), formatCounts(byEndpoint))
	if len(entries) > 0 {
		fmt.Fprintf(&b, "- **Period:** %s to %s\n",
			entries[0].Timestamp.Format("2006-01-02 15:04:05 MST"),
			entries[len(entries)-1].Timestamp.Format("2006-01-02 15:04:05 MST"))
	}
	if len(models) > 0 {
		fmt.Fprintf(&b, "- **Models:** %s\n", formatCounts(models))
	}
	fmt.Fprintf(&b, "- **Tokens:** %d input, %d output, %d cache write, %d cache read\n",
		total.input, total.output, total.cacheWrite, total.cacheRead)
	fmt.Fprintf(&b, "- **Total cost:** $%.4f\n", cost)
	if len(toolCalls) > 0 {
		fmt.Fprintf(&b, "- **Tool calls:** %s\n", formatCounts(toolCalls))
	}
	fmt.Fprintf(&b, "- **Errors:** %d, **retries:** %d\n", errorsCount, retries)
	if skipped > 0 {
		fmt.Fprintf(&b, "- **Malformed lines skipped:** %d\n", skipped)
	}

	turn := 0
	for _, e := range entries {
		if e.Endpoint == EndpointCountTokens {
			continue // counted in totals; not part of the conversation
		}
		turn++
		model := e.Model
		if e.ActualModel != "" && e.ActualModel != e.Model {
			model = e.Model + " -> " + e.ActualModel
		}
		fmt.Fprintf(&b, "\n---\n\n## Turn %d - %s - %s - `%s`\n\n",
			turn, e.Timestamp.Format("15:04:05"), e.Endpoint, model)

		for _, blk := range lastUserBlocks(e.Request) {
			writeBlock(&b, blk)
		}

		if e.Status >= 400 {
			fmt.Fprintf(&b, "**Error (HTTP %d):** %s\n\n", e.Status, errorMessage(e.Response))
		} else {
			blocks := responseBlocks(e)
			if len(blocks) > 0 {
				b.WriteString("**Assistant:**\n\n")
			}
			for _, blk := range blocks {
				writeBlock(&b, blk)
			}
		}

		fmt.Fprintf(&b, "_status %d - %d ms - retries %d", e.Status, e.LatencyMs, e.Retries)
		if e.Usage != nil {
			fmt.Fprintf(&b, " - tokens in %d / out %d", e.Usage.InputTokens, e.Usage.OutputTokens)
			if e.Usage.CacheReadInputTokens > 0 || e.Usage.CacheCreationInputTokens > 0 {
				fmt.Fprintf(&b, " (cache write %d, read %d)", e.Usage.CacheCreationInputTokens, e.Usage.CacheReadInputTokens)
			}
		}
		fmt.Fprintf(&b, " - $%.4f_\n", e.CostUSD)
	}

	_, err := io.WriteString(out, b.String())
	return err
}

type usageTotals struct {
	input, output, cacheWrite, cacheRead int
}

func (u *usageTotals) add(in, out, cw, cr int) {
	u.input += in
	u.output += out
	u.cacheWrite += cw
	u.cacheRead += cr
}

// mdBlock is a rendered conversation element
type mdBlock struct {
	kind string // user_text, tool_result, assistant_text, thinking, tool_call, attachment
	name string
	text string
	err  bool
}

func writeBlock(b *strings.Builder, blk mdBlock) {
	switch blk.kind {
	case "user_text":
		b.WriteString("**User:**\n\n")
		b.WriteString(quote(truncate(blk.text, maxUserTextChars)))
		b.WriteString("\n\n")
	case "system_reminder":
		b.WriteString("_[system reminder omitted]_\n\n")
	case "tool_result":
		label := "Tool result"
		if blk.err {
			label = "Tool result (error)"
		}
		fmt.Fprintf(b, "**%s** `%s`:\n\n```\n%s\n```\n\n", label, blk.name, truncate(blk.text, maxToolResultChars))
	case "assistant_text":
		b.WriteString(truncate(blk.text, maxAssistantTextChars))
		b.WriteString("\n\n")
	case "thinking":
		fmt.Fprintf(b, "_[thinking: %d chars]_\n\n", utf8.RuneCountInString(blk.text))
	case "tool_call":
		fmt.Fprintf(b, "- **Tool call** `%s`: `%s`\n\n", blk.name, strings.ReplaceAll(truncate(blk.text, maxToolInputChars), "`", "'"))
	case "attachment":
		fmt.Fprintf(b, "_[%s]_\n\n", blk.name)
	}
}

// lastUserBlocks returns the final user message of a messages/chat request
func lastUserBlocks(request json.RawMessage) []mdBlock {
	var req struct {
		Messages []struct {
			Role       string          `json:"role"`
			Content    json.RawMessage `json:"content"`
			ToolCallID string          `json:"tool_call_id"`
		} `json:"messages"`
		Prompt json.RawMessage `json:"prompt"`
	}
	if json.Unmarshal(request, &req) != nil {
		return nil
	}
	if len(req.Messages) == 0 {
		if len(req.Prompt) > 0 {
			return []mdBlock{{kind: "user_text", text: contentText(req.Prompt)}}
		}
		return nil
	}

	last := req.Messages[len(req.Messages)-1]
	switch last.Role {
	case "user":
	case "tool": // OpenAI tool result
		return []mdBlock{{kind: "tool_result", name: last.ToolCallID, text: contentText(last.Content)}}
	default:
		return nil
	}

	var s string
	if json.Unmarshal(last.Content, &s) == nil {
		return []mdBlock{userText(s)}
	}

	var blocks []struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		ToolUseID string          `json:"tool_use_id"`
		Content   json.RawMessage `json:"content"`
		IsError   bool            `json:"is_error"`
	}
	if json.Unmarshal(last.Content, &blocks) != nil {
		return nil
	}
	var out []mdBlock
	for _, blk := range blocks {
		switch blk.Type {
		case "text":
			out = append(out, userText(blk.Text))
		case "tool_result":
			out = append(out, mdBlock{kind: "tool_result", name: blk.ToolUseID, text: contentText(blk.Content), err: blk.IsError})
		case "image", "document", "image_url":
			out = append(out, mdBlock{kind: "attachment", name: blk.Type})
		}
	}
	return out
}

func userText(s string) mdBlock {
	if strings.HasPrefix(strings.TrimSpace(s), "<system-reminder>") {
		return mdBlock{kind: "system_reminder"}
	}
	return mdBlock{kind: "user_text", text: s}
}

// contentText flattens a string or a list of text blocks
func contentText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var parts []string
		for _, blk := range blocks {
			if blk.Type == "text" {
				parts = append(parts, blk.Text)
			} else if blk.Type != "" {
				parts = append(parts, "["+blk.Type+"]")
			}
		}
		return strings.Join(parts, "\n")
	}
	return string(raw)
}

// responseBlocks extracts assistant output from an Anthropic or OpenAI response
func responseBlocks(e Entry) []mdBlock {
	if e.Status >= 400 || len(e.Response) == 0 {
		return nil
	}
	var resp struct {
		Content []struct {
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			Thinking string          `json:"thinking"`
			Name     string          `json:"name"`
			Input    json.RawMessage `json:"input"`
			InputRaw string          `json:"input_raw"`
		} `json:"content"`
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(e.Response, &resp) != nil {
		return nil
	}

	var out []mdBlock
	for _, c := range resp.Content {
		switch c.Type {
		case "text":
			out = append(out, mdBlock{kind: "assistant_text", text: c.Text})
		case "thinking", "redacted_thinking":
			out = append(out, mdBlock{kind: "thinking", text: c.Thinking})
		case "tool_use", "server_tool_use", "mcp_tool_use":
			input := string(c.Input)
			if c.InputRaw != "" {
				input = c.InputRaw
			}
			out = append(out, mdBlock{kind: "tool_call", name: c.Name, text: input})
		}
	}
	if len(resp.Choices) > 0 {
		msg := resp.Choices[0].Message
		if msg.Content != "" {
			out = append(out, mdBlock{kind: "assistant_text", text: msg.Content})
		}
		for _, tc := range msg.ToolCalls {
			out = append(out, mdBlock{kind: "tool_call", name: tc.Function.Name, text: tc.Function.Arguments})
		}
	}
	return out
}

// errorMessage pulls error.message from an Anthropic or OpenAI error body
func errorMessage(raw json.RawMessage) string {
	var body struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &body) == nil && body.Error.Message != "" {
		if body.Error.Type != "" {
			return body.Error.Type + ": " + body.Error.Message
		}
		return body.Error.Message
	}
	return truncate(string(raw), maxToolResultChars)
}

func formatCounts(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s: %d", k, m[k]))
	}
	return strings.Join(parts, ", ")
}

func quote(s string) string {
	return "> " + strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n> ")
}

func truncate(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	return string(runes[:max]) + fmt.Sprintf("... [%d more chars]", len(runes)-max)
}

// ErrNoSession is returned when the session file does not exist
var ErrNoSession = errors.New("session not found")
