package releasebot

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Output kinds classify one visible line of release agent work. The dashboard
// uses them only for styling; the text is always plain.
const (
	OutputMessage = "message"
	OutputTool    = "tool"
	OutputError   = "error"
	OutputStatus  = "status"
)

// Output is one displayable item from the newest release agent session. It is
// deliberately limited to what the agent chose to say and the tools it ran:
// private reasoning (agent_thought_chunk) and raw tool output are not exposed.
type Output struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

const (
	// outputTailBytes bounds how much of a transcript is read. A long release
	// can append for hours; the dashboard only needs the recent end.
	outputTailBytes = 256 << 10
	// outputItemChars bounds one item, so a single pasted diff cannot dominate
	// the status response.
	outputItemChars = 4000
	// outputTotalChars bounds every item together.
	outputTotalChars = 48 << 10
	// DefaultOutputLimit is how many items ReadOutput keeps when the caller
	// does not ask for a smaller number.
	DefaultOutputLimit = 80
)

// ReadOutput returns the visible output of the newest release agent session in
// cfg's state directory, oldest first, and when that transcript last changed.
// It returns nil when no session transcript exists. A partially written or
// unreadable transcript yields the records that parsed rather than an error:
// this is a display aid, and it must never take the dashboard down.
func ReadOutput(cfg Config, limit int) ([]Output, time.Time) {
	if limit <= 0 || limit > DefaultOutputLimit {
		limit = DefaultOutputLimit
	}
	path, updated := newestSession(filepath.Join(cfg.StateDirectory, "sessions"))
	if path == "" {
		return nil, time.Time{}
	}
	data, err := readTail(path, outputTailBytes)
	if err != nil {
		return nil, updated
	}
	items := parseOutput(data)
	if len(items) > limit {
		items = items[len(items)-limit:]
	}
	items = trimOutput(items, outputTotalChars)
	if len(items) == 0 {
		return nil, updated
	}
	return items, updated
}

// newestSession picks the transcript a running release is appending to. The
// runner names each session with a random suffix, so modification time is the
// only reliable ordering.
func newestSession(dir string) (string, time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", time.Time{}
	}
	type candidate struct {
		path string
		mod  time.Time
	}
	var sessions []candidate
	for _, entry := range entries {
		// A directory entry reports a symlink as its own type, so this also
		// refuses to follow one out of the state directory.
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		sessions = append(sessions, candidate{filepath.Join(dir, entry.Name()), info.ModTime().UTC()})
	}
	if len(sessions) == 0 {
		return "", time.Time{}
	}
	sort.Slice(sessions, func(i, j int) bool {
		if !sessions[i].mod.Equal(sessions[j].mod) {
			return sessions[i].mod.Before(sessions[j].mod)
		}
		return sessions[i].path < sessions[j].path
	})
	last := sessions[len(sessions)-1]
	return last.path, last.mod
}

// readTail returns at most limit bytes from the end of path and drops a partial
// first line when the read started in the middle of one.
func readTail(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	start := info.Size() - limit
	if start < 0 {
		start = 0
	}
	if start > 0 {
		if _, err := f.Seek(start, io.SeekStart); err != nil {
			return nil, err
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return nil, err
	}
	if start > 0 {
		newline := bytes.IndexByte(data, '\n')
		if newline < 0 {
			return nil, nil
		}
		data = data[newline+1:]
	}
	return data, nil
}

// sessionRecord is the subset of an ACP session transcript record the
// dashboard can display. The runner records session updates as
// {"sessionId":…,"update":…} and its own lifecycle events as objects with
// "event", so unknown fields are simply ignored.
type sessionRecord struct {
	Prompt json.RawMessage `json:"prompt"`
	Update *struct {
		SessionUpdate string          `json:"sessionUpdate"`
		ToolCallID    string          `json:"toolCallId"`
		Title         string          `json:"title"`
		Status        string          `json:"status"`
		Content       json.RawMessage `json:"content"`
	} `json:"update"`
	Event   string `json:"event"`
	Source  string `json:"source"`
	Text    string `json:"text"`
	Stderr  string `json:"stderr"`
	Error   string `json:"error"`
	Phase   string `json:"phase"`
	Elapsed string `json:"elapsed"`
}

func parseOutput(data []byte) []Output {
	var (
		items   []Output
		message strings.Builder
		tools   = map[string]string{}
	)
	flush := func() {
		if message.Len() == 0 {
			return
		}
		text := strings.TrimSpace(message.String())
		message.Reset()
		if text != "" {
			items = append(items, Output{Kind: OutputMessage, Text: clip(text, outputItemChars)})
		}
	}
	add := func(kind, text string) {
		text = strings.TrimSpace(text)
		if text == "" {
			return
		}
		items = append(items, Output{Kind: kind, Text: clip(text, outputItemChars)})
	}
	readPrompt := func(raw json.RawMessage) string {
		var prompt string
		if len(raw) == 0 || json.Unmarshal(raw, &prompt) != nil {
			return ""
		}
		return prompt
	}

	for _, line := range bytes.Split(data, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var record sessionRecord
		if err := json.Unmarshal(line, &record); err != nil {
			// The runner can still be encoding the last line; the next
			// snapshot will include it.
			continue
		}
		switch {
		case record.Prompt != nil:
			flush()
			if prompt := readPrompt(record.Prompt); prompt != "" {
				add(OutputStatus, promptLabel(prompt))
			}
		case record.Update != nil:
			update := record.Update
			switch update.SessionUpdate {
			case "agent_message_chunk":
				// Consecutive chunks are one message; joining them keeps the
				// dashboard from showing a line per token. Content is an
				// object for a message chunk but an array for tool calls, so
				// it is decoded only here.
				var content struct {
					Text string `json:"text"`
				}
				if len(update.Content) > 0 && json.Unmarshal(update.Content, &content) == nil && content.Text != "" {
					message.WriteString(content.Text)
				}
			case "agent_thought_chunk":
				// Private reasoning stays out of the read-only dashboard.
			case "tool_call":
				flush()
				title := strings.TrimSpace(update.Title)
				if title == "" {
					title = update.ToolCallID
				}
				if update.ToolCallID != "" {
					tools[update.ToolCallID] = title
				}
				if title != "" {
					add(OutputTool, title)
				}
			case "tool_call_update":
				if update.Title != "" && update.ToolCallID != "" {
					previous := tools[update.ToolCallID]
					tools[update.ToolCallID] = strings.TrimSpace(update.Title)
					// Some agents announce a call through an update without a
					// preceding tool_call. Show it once, but do not repeat a
					// call that was already displayed.
					if previous == "" && update.Status != "failed" {
						flush()
						add(OutputTool, update.Title)
					}
				}
				// A completion is noise after the call line; a failure is the
				// thing a person watching the dashboard needs to see.
				if update.Status == "failed" {
					title := tools[update.ToolCallID]
					if title == "" {
						title = update.ToolCallID
					}
					flush()
					if title != "" {
						add(OutputError, title+" failed")
					}
				}
			}
		case record.Event == "process_output":
			if record.Source == "Agent stderr" && record.Text != "" {
				flush()
				add(OutputError, record.Text)
			}
		case record.Event == "session_end":
			flush()
			switch {
			case record.Error != "":
				add(OutputError, record.Error)
			case record.Stderr != "":
				add(OutputError, record.Stderr)
			default:
				add(OutputStatus, sessionEndLabel(record.Phase, record.Elapsed))
			}
		case record.Stderr != "":
			flush()
			add(OutputError, record.Stderr)
		}
	}
	flush()
	return items
}

// promptLabel names which release phase started the session, without echoing
// the full prompt (which carries repository configuration).
func promptLabel(prompt string) string {
	switch {
	case strings.HasPrefix(prompt, "# Publishability"):
		return "Preparation prompt sent to the agent"
	case strings.HasPrefix(prompt, "# Release engineer"):
		return "Publication prompt sent to the agent"
	case strings.HasPrefix(prompt, "# Release triage"):
		return "Triage prompt sent to the agent"
	default:
		return "Prompt sent to the agent"
	}
}

func sessionEndLabel(phase, elapsed string) string {
	text := "Agent session ended"
	if phase != "" {
		text += " during " + phase
	}
	if elapsed != "" {
		text += " after " + elapsed
	}
	return text
}

// trimOutput keeps the newest items within limit characters.
func trimOutput(items []Output, limit int) []Output {
	total := 0
	for _, item := range items {
		total += len(item.Text)
	}
	for total > limit && len(items) > 1 {
		total -= len(items[0].Text)
		items = items[1:]
	}
	if total > limit && len(items) == 1 {
		items[0].Text = clip(items[0].Text, limit)
	}
	return items
}

// clip bounds text without splitting a UTF-8 rune.
func clip(text string, limit int) string {
	text = strings.ToValidUTF8(text, "\uFFFD")
	if len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "…"
}
