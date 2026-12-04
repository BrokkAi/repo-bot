package releasebot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeSession(t *testing.T, dir, name string, records ...string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(strings.Join(records, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadOutputShowsVisibleAgentWork(t *testing.T) {
	cfg := DefaultConfig()
	cfg.StateDirectory = t.TempDir()
	writeSession(t, filepath.Join(cfg.StateDirectory, "sessions"), "session-current.jsonl",
		`{"prompt":"# Publishability preflight — no publication in this phase\nSECRET PROMPT BODY"}`,
		`{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Inspecting "}}}`,
		`{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"the build.\n"}}}`,
		`{"sessionId":"s","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"private reasoning"}}}`,
		`{"sessionId":"s","update":{"sessionUpdate":"tool_call","toolCallId":"build","title":"go test ./...","status":"in_progress","content":[{"type":"terminal","terminalId":"t"}]}}`,
		`{"sessionId":"s","update":{"sessionUpdate":"tool_call_update","toolCallId":"build","status":"failed"}}`,
		`{"event":"process_output","source":"Agent stderr","stream_id":"","text":"warning: credential missing\n"}`,
		`{"event":"session_end","phase":"session/prompt","elapsed":"1m2s"}`,
	)
	items, updated := ReadOutput(cfg, 0)
	if updated.IsZero() {
		t.Fatal("the transcript timestamp was not reported")
	}
	want := []Output{
		{Kind: OutputStatus, Text: "Preparation prompt sent to the agent"},
		{Kind: OutputMessage, Text: "Inspecting the build."},
		{Kind: OutputTool, Text: "go test ./..."},
		{Kind: OutputError, Text: "go test ./... failed"},
		{Kind: OutputError, Text: "warning: credential missing"},
		{Kind: OutputStatus, Text: "Agent session ended during session/prompt after 1m2s"},
	}
	if len(items) != len(want) {
		t.Fatalf("output = %+v", items)
	}
	for i := range want {
		if items[i] != want[i] {
			t.Fatalf("item %d = %+v, want %+v", i, items[i], want[i])
		}
	}
	for _, item := range items {
		if strings.Contains(item.Text, "private reasoning") || strings.Contains(item.Text, "SECRET PROMPT BODY") {
			t.Fatalf("private or prompt content leaked: %+v", item)
		}
	}
}

func TestReadOutputUsesTheNewestSessionAndDropsAPartialLine(t *testing.T) {
	cfg := DefaultConfig()
	cfg.StateDirectory = t.TempDir()
	dir := filepath.Join(cfg.StateDirectory, "sessions")
	older := writeSession(t, dir, "session-older.jsonl",
		`{"sessionId":"s","update":{"sessionUpdate":"tool_call","toolCallId":"old","title":"old work"}}`)
	newer := writeSession(t, dir, "session-newer.jsonl",
		strings.Repeat("x", outputTailBytes+1024),
		`{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"new work\n"}}}`)
	oldTime := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(older, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	items, updated := ReadOutput(cfg, 0)
	if len(items) != 1 || items[0].Kind != OutputMessage || items[0].Text != "new work" {
		t.Fatalf("output = %+v", items)
	}
	info, err := os.Stat(newer)
	if err != nil {
		t.Fatal(err)
	}
	if !updated.Equal(info.ModTime().UTC()) {
		t.Fatalf("updated = %v, want %v", updated, info.ModTime().UTC())
	}
}

func TestReadOutputReportsAFailedSession(t *testing.T) {
	cfg := DefaultConfig()
	cfg.StateDirectory = t.TempDir()
	writeSession(t, filepath.Join(cfg.StateDirectory, "sessions"), "session-failed.jsonl",
		`{"event":"session_end","phase":"session/prompt","elapsed":"3s","error":"publishability gate: missing signing key"}`,
		`{"stderr":"agent process exited with status 2"}`,
	)
	items, _ := ReadOutput(cfg, 0)
	if len(items) != 2 || items[0].Kind != OutputError || !strings.Contains(items[0].Text, "missing signing key") {
		t.Fatalf("output = %+v", items)
	}
	if items[1].Kind != OutputError || !strings.Contains(items[1].Text, "exited with status 2") {
		t.Fatalf("stderr = %+v", items[1])
	}
}

func TestReadOutputWithoutSessionsIsEmpty(t *testing.T) {
	cfg := DefaultConfig()
	cfg.StateDirectory = t.TempDir()
	items, updated := ReadOutput(cfg, 0)
	if len(items) != 0 || !updated.IsZero() {
		t.Fatalf("output = %+v, updated = %v", items, updated)
	}
}

func TestReadOutputKeepsTheMostRecentItems(t *testing.T) {
	cfg := DefaultConfig()
	cfg.StateDirectory = t.TempDir()
	writeSession(t, filepath.Join(cfg.StateDirectory, "sessions"), "session-many.jsonl",
		`{"sessionId":"s","update":{"sessionUpdate":"tool_call","toolCallId":"one","title":"one"}}`,
		`{"sessionId":"s","update":{"sessionUpdate":"tool_call","toolCallId":"two","title":"two"}}`,
		`{"sessionId":"s","update":{"sessionUpdate":"tool_call","toolCallId":"three","title":"three"}}`,
	)
	items, _ := ReadOutput(cfg, 2)
	if len(items) != 2 || items[0].Text != "two" || items[1].Text != "three" {
		t.Fatalf("output = %+v", items)
	}
}

func TestReadOutputIgnoresSymlinkedSessions(t *testing.T) {
	cfg := DefaultConfig()
	cfg.StateDirectory = t.TempDir()
	dir := filepath.Join(cfg.StateDirectory, "sessions")
	writeSession(t, dir, "session-real.jsonl",
		`{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"real work\n"}}}`)
	outside := filepath.Join(cfg.StateDirectory, "outside.jsonl")
	if err := os.WriteFile(outside, []byte(`{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"outside work\n"}}}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "session-link.jsonl")); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	items, _ := ReadOutput(cfg, 0)
	if len(items) != 1 || items[0].Text != "real work" {
		t.Fatalf("output = %+v", items)
	}
}

func TestPromptLabelNamesTheReleasePhase(t *testing.T) {
	for prompt, want := range map[string]string{
		"# Publishability preflight\n": "Preparation prompt sent to the agent",
		"# Release engineer\n":         "Publication prompt sent to the agent",
		"# Release triage\n":           "Triage prompt sent to the agent",
		"# Something else\n":           "Prompt sent to the agent",
	} {
		if got := promptLabel(prompt); got != want {
			t.Errorf("promptLabel(%q) = %q, want %q", prompt, got, want)
		}
	}
}

func TestReadOutputShowsAToolAnnouncedByAnUpdate(t *testing.T) {
	cfg := DefaultConfig()
	cfg.StateDirectory = t.TempDir()
	writeSession(t, filepath.Join(cfg.StateDirectory, "sessions"), "session-update.jsonl",
		`{"sessionId":"s","update":{"sessionUpdate":"tool_call_update","toolCallId":"probe","title":"probe the registry","status":"completed"}}`,
		`{"sessionId":"s","update":{"sessionUpdate":"tool_call_update","toolCallId":"probe","title":"probe the registry","status":"completed"}}`,
	)
	items, _ := ReadOutput(cfg, 0)
	if len(items) != 1 || items[0].Kind != OutputTool || items[0].Text != "probe the registry" {
		t.Fatalf("output = %+v", items)
	}
}
