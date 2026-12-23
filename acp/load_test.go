// Copyright 2026 Simone Vellei
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package acp_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	sdkacp "github.com/coder/acp-go-sdk"

	"github.com/henomis/phero/v2/acp"
	"github.com/henomis/phero/v2/agent"
	"github.com/henomis/phero/v2/llm"
	"github.com/henomis/phero/v2/memory"
	"github.com/henomis/phero/v2/memory/jsonfile"
)

func (c *client) load(t *testing.T, id sdkacp.SessionId, cwd string, servers ...sdkacp.McpServer) error {
	t.Helper()

	_, err := c.LoadSession(t.Context(), sdkacp.LoadSessionRequest{
		SessionId: id, Cwd: cwd, McpServers: append([]sdkacp.McpServer{}, servers...),
	})

	return err
}

// lastPrompt renders the messages of the latest model call, without the
// system prompt.
func (s *script) lastPrompt() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	prompt := s.prompts[len(s.prompts)-1][1:]
	texts := make([]string, 0, len(prompt))

	for _, m := range prompt {
		texts = append(texts, m.Role+":"+m.TextContent())
	}

	return strings.Join(texts, "|")
}

func files(t *testing.T, dir string) string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	var b strings.Builder

	for _, e := range entries {
		data, readErr := os.ReadFile(filepath.Join(dir, e.Name()))
		if readErr != nil {
			t.Fatal(readErr)
		}

		b.WriteString(e.Name() + "\n" + string(data) + "\n")
	}

	return b.String()
}

func TestLoadAfterRestart(t *testing.T) {
	dir, cwd := filepath.Join(t.TempDir(), "a", "sessions"), t.TempDir()
	path := filepath.Join(cwd, "f")
	thinking := answer("one", llm.FinishStop)
	thinking.Message.Parts = append([]llm.ContentPart{{Type: llm.ContentTypeReasoning, Text: "hmm"}}, thinking.Message.Parts...)

	s := &script{results: []llm.Result{
		calls(bash("0", "ls"), bash("0", "pwd")),
		calls(call("1", "write", toJSON(map[string]string{"file_path": path, "content": "x"}))),
		calls(call("2", "nope", `{}`)),
		thinking,
	}}
	f, _ := guarded(s)
	c := connect(t, f, acp.WithStore(dir))
	c.answer = func(sdkacp.RequestPermissionRequest) string { return "allow_once" }
	id := c.openIn(t, cwd)
	c.mustPrompt(t, id, "p1", sdkacp.StopReasonEndTurn)
	c.disconnect()

	if err := c.wait(t); err != nil {
		t.Fatal(err)
	}

	for p, want := range map[string]os.FileMode{dir: 0o700, filepath.Join(dir, string(id)+".json"): 0o600} {
		if info, err := os.Stat(p); err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: got %v, %v, want mode %o", p, info.Mode(), err, want)
		}
	}

	// The file has changed since: the replay must not show it.
	if err := os.WriteFile(path, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}

	s = &script{results: []llm.Result{answer("two", llm.FinishStop)}}
	f, _ = guarded(s)
	c = connect(t, f, acp.WithStore(dir))

	r, err := c.Initialize(t.Context(), sdkacp.InitializeRequest{ProtocolVersion: sdkacp.ProtocolVersionNumber})
	if err != nil || !r.AgentCapabilities.LoadSession {
		t.Fatalf("got %+v, %v", r, err)
	}

	if err = c.load(t, id, cwd); err != nil {
		t.Fatal(err)
	}

	var got []string

	for _, u := range c.updates {
		switch {
		case u.UserMessageChunk != nil:
			got = append(got, "user "+u.UserMessageChunk.Content.Text.Text)
		case u.AgentThoughtChunk != nil:
			got = append(got, "thought "+u.AgentThoughtChunk.Content.Text.Text)
		case u.AgentMessageChunk != nil:
			got = append(got, "text "+u.AgentMessageChunk.Content.Text.Text)
		case u.ToolCall != nil:
			got = append(got, u.ToolCall.Title+" "+string(u.ToolCall.Status)+" "+unfence(render(u.ToolCall.Content)))
		default:
			t.Errorf("unexpected update %+v", u)
		}
	}

	want := []string{
		"user p1", "ls completed text ran ls", "pwd completed text ran pwd",
		"write f completed text Writes ` " + path + " `; its current content is not shown.\ntext x",
		`nope failed text Error executing tool 'nope': tool with name "nope" not found`,
		"thought hmm", "text one",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	if len(c.asked) != 0 {
		t.Fatal("the replay asked for permission")
	}

	c.mustPrompt(t, id, "p2", sdkacp.StopReasonEndTurn)

	if got := s.lastPrompt(); !strings.HasPrefix(got, "user:p1|") || !strings.HasSuffix(got, "assistant:one|user:p2") {
		t.Fatalf("the model saw %q", got)
	}
}

func TestLoadErrors(t *testing.T) {
	dir := t.TempDir()
	corrupt := sdkacp.SessionId("sess_" + strings.Repeat("A", 26))
	unknown := sdkacp.SessionId("sess_" + strings.Repeat("B", 26))

	for name, data := range map[string]string{string(corrupt): "{broken", "other": "[]"} {
		if err := os.WriteFile(filepath.Join(dir, name+".json"), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	before := files(t, dir)
	f, _ := guarded(&script{})
	c := connect(t, f, acp.WithStore(dir))

	for id, code := range map[sdkacp.SessionId]int{
		"": -32002, "other": -32002, "../x": -32002, "/etc/passwd": -32002, unknown: -32002,
		"sess_/../" + corrupt: -32002, corrupt + "\n": -32002, corrupt: -32603,
	} {
		wantCode(t, c.load(t, id, t.TempDir()), code)
	}

	if after := files(t, dir); after != before {
		t.Fatalf("the store changed:\n%s", after)
	}

	c = connect(t, f)
	wantCode(t, c.load(t, corrupt, t.TempDir()), -32601)

	if _, err := acp.New(f, acp.WithStore("")); err == nil {
		t.Fatal("an empty store directory was accepted")
	}

	if _, err := acp.New(f, acp.WithStore(filepath.Join(dir, "other.json"))); err == nil {
		t.Fatal("a file was accepted as the store directory")
	}
}

func TestLoadOpenSession(t *testing.T) {
	agents := 0

	blocked, started, release := blocking()
	c := connect(t, func(ctx context.Context, cfg acp.SessionConfig) (*agent.Agent, error) {
		if agents == 2 {
			return nil, errors.New("no more agents")
		}

		agents++

		return factory(blocked)(ctx, cfg)
	}, acp.WithStore(t.TempDir()))
	id := c.open(t)
	first := make(chan error, 1)

	go func() {
		_, err := c.prompt(t, id, "p1")
		first <- err
	}()

	<-started
	wantCode(t, c.load(t, id, t.TempDir()), -32602) // a turn is running
	close(release)

	if err := <-first; err != nil {
		t.Fatal(err)
	}

	if err := c.load(t, id, t.TempDir()); err != nil {
		t.Fatal(err)
	}

	// A load that fails keeps the session.
	wantCode(t, c.load(t, id, t.TempDir()), -32603)
	c.mustPrompt(t, id, "p2", sdkacp.StopReasonEndTurn)

	if log := c.log(t); log != "text released\nuser p1\ntext released\ntext released\n" {
		t.Fatalf("got:\n%s", log)
	}
}

func TestRefusalWithStore(t *testing.T) {
	dir := t.TempDir()
	s := &script{results: []llm.Result{
		answer("no", llm.FinishContentFilter), answer("one", llm.FinishStop),
		answer("no", llm.FinishContentFilter), answer("two", llm.FinishStop),
	}}
	c := connect(t, factory(s), acp.WithStore(dir))
	id := c.open(t)

	c.mustPrompt(t, id, "bad", sdkacp.StopReasonRefusal)

	if got := files(t, dir); got != "" {
		t.Fatalf("a refused first prompt was saved:\n%s", got)
	}

	c.mustPrompt(t, id, "p1", sdkacp.StopReasonEndTurn)

	before := files(t, dir)
	c.mustPrompt(t, id, "bad", sdkacp.StopReasonRefusal)

	if after := files(t, dir); after != before {
		t.Fatalf("got:\n%s\nwant:\n%s", after, before)
	}

	c.mustPrompt(t, id, "p2", sdkacp.StopReasonEndTurn)

	if got := s.lastPrompt(); got != "user:p1|assistant:one|user:p2" {
		t.Fatalf("the model saw %q", got)
	}
}

// TestReplayAfterCompaction loads a file with a snapshot and a call without a
// result.
func TestReplayAfterCompaction(t *testing.T) {
	dir := t.TempDir()
	id := "sess_" + strings.Repeat("A", 26)

	mem, err := jsonfile.New(filepath.Join(dir, id+".json"))
	if err != nil {
		t.Fatal(err)
	}

	lost := calls(bash("9", "ls"))

	err = mem.Save(t.Context(), []llm.Message{
		llm.UserMessage(llm.Text("old")), llm.UserMessage(llm.Text("new")), *lost.Message,
	})
	if err != nil {
		t.Fatal(err)
	}

	_, tail, err := mem.LoadSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if err = mem.SaveSnapshot(t.Context(), memory.Snapshot{Summary: "sum"}, tail[0].Cursor, nil); err != nil {
		t.Fatal(err)
	}

	before := files(t, dir)
	c := connect(t, factory(&script{results: []llm.Result{answer("no", llm.FinishContentFilter)}}), acp.WithStore(dir))

	if err = c.load(t, sdkacp.SessionId(id), t.TempDir()); err != nil {
		t.Fatal(err)
	}

	want := "thought " + memory.SummarySystemMessagePrefix + "sum\nuser new\ncall #1 ls failed " + `{"command":"ls"}` + "\n"
	if log := c.log(t); log != want {
		t.Fatalf("got:\n%s\nwant:\n%s", log, want)
	}

	if got := render(c.updates[2].ToolCall.Content); !strings.Contains(got, "was not saved") {
		t.Fatalf("got %s", got)
	}

	// A refusal puts the file back with its snapshot.
	c.mustPrompt(t, sdkacp.SessionId(id), "bad", sdkacp.StopReasonRefusal)

	if after := files(t, dir); after != before || !json.Valid([]byte(strings.SplitN(after, "\n", 2)[1])) {
		t.Fatalf("got:\n%s\nwant:\n%s", after, before)
	}
}

// TestReplayStopsWithRun ends Run while a long session is being replayed.
func TestReplayStopsWithRun(t *testing.T) {
	const messages = 2000

	dir := t.TempDir()
	id := "sess_" + strings.Repeat("A", 26)

	mem, err := jsonfile.New(filepath.Join(dir, id+".json"))
	if err != nil {
		t.Fatal(err)
	}

	if err = mem.Save(t.Context(), slices.Repeat([]llm.Message{llm.UserMessage(llm.Text("p"))}, messages)); err != nil {
		t.Fatal(err)
	}

	srv, err := acp.New(factory(&script{}), acp.WithStore(dir))
	if err != nil {
		t.Fatal(err)
	}

	// The pipe holds nothing, so the server waits for each read.
	clientIn, out := io.Pipe()
	ctx, cancel := context.WithCancel(t.Context())
	line := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"session/load","params":{"sessionId":%q,"cwd":%q,"mcpServers":[]}}`,
		id, dir)

	in, clientOut := io.Pipe()
	defer clientOut.Close()

	go func() {
		_ = srv.Run(ctx, in, out)
		out.Close()
	}()

	if _, err = io.WriteString(clientOut, line+"\n"); err != nil {
		t.Fatal(err)
	}

	lines := bufio.NewScanner(clientIn)
	lines.Scan()
	cancel()

	got := 1
	for lines.Scan() {
		got++
	}

	if got >= messages {
		t.Fatalf("the client got all of the %d messages", got)
	}
}
