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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	sdkacp "github.com/coder/acp-go-sdk"

	"github.com/henomis/phero/v2/acp"
	"github.com/henomis/phero/v2/agent"
	"github.com/henomis/phero/v2/llm"
	"github.com/henomis/phero/v2/tool/file"
	"github.com/henomis/phero/v2/tool/permission"
)

// guarded returns a factory whose agent has a fake bash tool and the write
// tool, both under the session's policy. ran counts the bash calls.
func guarded(client llm.LLM) (f acp.Factory, ran *atomic.Int32) {
	ran = &atomic.Int32{}

	return func(_ context.Context, cfg acp.SessionConfig) (*agent.Agent, error) {
		a, err := agent.New(client, "test", "a test agent")
		if err != nil {
			return nil, err
		}

		bash, err := fakeBash(ran)
		if err != nil {
			return nil, err
		}

		write, err := file.NewWriteTool(file.WithWorkingDirectory(cfg.Cwd))
		if err != nil {
			return nil, err
		}

		cfg.Policy.Apply(bash, write.Tool())

		return a, errors.Join(a.AddTool(bash), a.AddTool(write.Tool()))
	}, ran
}

func fakeBash(ran *atomic.Int32) (*llm.Tool, error) {
	type args struct {
		Command string `json:"command"`
	}

	return llm.NewTool("bash", "a fake shell", func(_ context.Context, in args) (string, error) {
		ran.Add(1)
		return "ran " + in.Command, nil
	})
}

func bash(id, command string) llm.ToolCall {
	return call(id, "bash", toJSON(map[string]any{"command": command}))
}

func toJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}

	return string(b)
}

func optionNames(p sdkacp.RequestPermissionRequest) string {
	names := make([]string, 0, len(p.Options))
	for _, o := range p.Options {
		names = append(names, o.Name)
	}

	return strings.Join(names, "|")
}

func TestPermissionAnswers(t *testing.T) {
	const denied = "Error executing tool 'bash': error executing tool bash: permission denied for bash(ls -l): "

	for name, tt := range map[string]struct {
		answer string
		asked  int
		ran    int32
		log    string // of the first call
	}{
		"once":      {"allow_once", 2, 2, "update #1 in_progress\nupdate #1 completed ran ls -l\n"},
		"always":    {"allow_always", 1, 2, "update #1 in_progress\nupdate #1 completed ran ls -l\n"},
		"reject":    {"reject_once", 2, 0, "update #1 failed " + denied + "denied by the user\n"},
		"unknown":   {"whatever", 2, 0, "update #1 failed " + denied + "denied by the user\n"},
		"dismissed": {"", 2, 0, "update #1 failed " + denied + "the user did not answer the permission request\n"},
	} {
		t.Run(name, func(t *testing.T) {
			f, ran := guarded(&script{results: []llm.Result{
				calls(bash("1", "ls -l")), calls(bash("2", "ls -l")), answer("done", llm.FinishStop),
			}})
			c := connect(t, f)
			c.answer = func(sdkacp.RequestPermissionRequest) string { return tt.answer }
			c.mustPrompt(t, c.open(t), "go", sdkacp.StopReasonEndTurn)

			if len(c.asked) != tt.asked || ran.Load() != tt.ran {
				t.Fatalf("asked %d and ran %d times, want %d and %d", len(c.asked), ran.Load(), tt.asked, tt.ran)
			}

			want := "call #1 ls -l pending {\"command\":\"ls -l\"}\n" + tt.log
			if log := c.log(t); !strings.HasPrefix(log, want) {
				t.Fatalf("got:\n%s\nwant it to start with:\n%s", log, want)
			}

			if got := optionNames(c.asked[0]); got != "Allow once|Always allow in this session: bash(ls -l)|Reject" {
				t.Fatalf("got options %q", got)
			}

			if title, _ := c.asked[0].ToolCall.Title.Value(); title != "ls -l" ||
				c.asked[0].ToolCall.ToolCallId != c.updates[0].ToolCall.ToolCallId {
				t.Fatalf("the request does not match the call: %+v", c.asked[0].ToolCall)
			}
		})
	}
}

func TestAlwaysIsNotOfferedForOpaqueCommands(t *testing.T) {
	f, _ := guarded(&script{results: []llm.Result{calls(bash("1", "echo $(id)")), answer("done", llm.FinishStop)}})
	c := connect(t, f)
	// Choosing the option that was not offered allows nothing.
	c.answer = func(sdkacp.RequestPermissionRequest) string { return "allow_always" }
	c.mustPrompt(t, c.open(t), "go", sdkacp.StopReasonEndTurn)

	if got := optionNames(c.asked[0]); got != "Allow once|Reject" {
		t.Fatalf("got options %q", got)
	}

	if log := c.log(t); !strings.Contains(log, "update #1 failed") {
		t.Fatalf("got:\n%s", log)
	}
}

func TestPermissionRules(t *testing.T) {
	f, ran := guarded(&script{results: []llm.Result{
		calls(bash("1", "rm x")), calls(bash("2", "ls")), answer("done", llm.FinishStop),
	}})
	// The server's asker wins over the one given here.
	c := connect(t, f, acp.WithPermissions(permission.WithDeny("bash(rm *)"), permission.WithAllow("bash(ls)"),
		permission.WithAsker(func(context.Context, permission.Request) (permission.Answer, error) {
			t.Error("the wrong asker was called")
			return permission.Reject, nil
		})))
	c.mustPrompt(t, c.open(t), "go", sdkacp.StopReasonEndTurn)

	if len(c.asked) != 0 || ran.Load() != 1 {
		t.Fatalf("asked %d and ran %d times", len(c.asked), ran.Load())
	}

	log := c.log(t)
	if !strings.Contains(log, "update #1 failed") || !strings.Contains(log, "denied by a rule") ||
		!strings.Contains(log, "update #2 in_progress\nupdate #2 completed ran ls\n") {
		t.Fatalf("got:\n%s", log)
	}

	f, _ = guarded(&script{results: []llm.Result{calls(bash("1", "pwd")), answer("done", llm.FinishStop)}})
	c = connect(t, f, acp.WithPermissions(permission.WithAsker(nil)))
	c.mustPrompt(t, c.open(t), "go", sdkacp.StopReasonEndTurn)

	if len(c.asked) != 1 {
		t.Fatalf("asked %d times", len(c.asked))
	}

	if _, err := acp.New(f, acp.WithPermissions(permission.WithDeny("bash("))); !errors.Is(err, permission.ErrInvalidRule) {
		t.Fatalf("got %v", err)
	}
}

// TestCancelJustBeforeTheAnswer allows a write right after cancelling the turn.
func TestCancelJustBeforeTheAnswer(t *testing.T) {
	for range 50 {
		cwd := t.TempDir()
		path := filepath.Join(cwd, "f")
		f, _ := guarded(&script{results: []llm.Result{
			calls(call("1", "write", toJSON(map[string]string{"file_path": path, "content": "x"}))),
		}})
		c := connect(t, f)
		c.answer = func(p sdkacp.RequestPermissionRequest) string {
			if err := c.Cancel(context.Background(), sdkacp.CancelNotification{SessionId: p.SessionId}); err != nil {
				t.Error(err)
			}

			return "allow_once"
		}
		c.mustPrompt(t, c.openIn(t, cwd), "go", sdkacp.StopReasonCancelled)

		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the file was written after the cancel: %v", err)
		}
	}
}

func TestFences(t *testing.T) {
	command := "cat <<EOF\n```\n# not a heading\n````\nEOF"
	f, _ := guarded(&script{results: []llm.Result{calls(bash("1", command)), answer("done", llm.FinishStop)}})
	c := connect(t, f)
	c.answer = func(sdkacp.RequestPermissionRequest) string { return "allow_once" }
	c.mustPrompt(t, c.open(t), "go", sdkacp.StopReasonEndTurn)

	content, _ := c.asked[0].ToolCall.Content.Value()
	if want := "text `````\n" + command + "\n`````"; render(content) != want {
		t.Errorf("the question shows:\n%s\nwant:\n%s", render(content), want)
	}

	if got := optionNames(c.asked[0]); got != "Allow once|Reject" {
		t.Errorf("got options %q for a heredoc", got)
	}

	last, _ := c.updates[2].ToolCallUpdate.Content.Value()
	if want := "text `````\nran " + command + "\n`````"; render(last) != want {
		t.Errorf("the result shows:\n%s\nwant:\n%s", render(last), want)
	}
}

func TestOptionLabelIsEscaped(t *testing.T) {
	f, _ := guarded(&script{results: []llm.Result{
		calls(bash("1", "echo a\u202eb |\ncat")), answer("done", llm.FinishStop),
	}})
	c := connect(t, f)
	c.mustPrompt(t, c.open(t), "go", sdkacp.StopReasonEndTurn)

	if got := optionNames(c.asked[0]); !strings.Contains(got, `session: bash(echo a\u202eb |\ncat)|`) {
		t.Fatalf("got options %q", got)
	}
}

func TestCancelWhileAsking(t *testing.T) {
	f, ran := guarded(&script{results: []llm.Result{
		calls(bash("1", "a"), bash("2", "b")), answer("again", llm.FinishStop),
	}})
	c := connect(t, f)
	id := c.open(t)
	release := make(chan struct{})
	c.answer = func(sdkacp.RequestPermissionRequest) string {
		if err := c.Cancel(context.Background(), sdkacp.CancelNotification{SessionId: id}); err != nil {
			t.Error(err)
		}

		<-release // the user never answers

		return "allow_once"
	}

	c.mustPrompt(t, id, "go", sdkacp.StopReasonCancelled)
	close(release)

	log := c.log(t)
	if len(c.asked) != 1 || ran.Load() != 0 ||
		!strings.Contains(log, "update #1 failed") || !strings.Contains(log, "update #2 failed") {
		t.Fatalf("asked %d and ran %d times:\n%s", len(c.asked), ran.Load(), log)
	}

	c.mustPrompt(t, id, "go on", sdkacp.StopReasonEndTurn)
}

func TestParallelAsks(t *testing.T) {
	// The provider gives every call the same ID.
	f, ran := guarded(&script{results: []llm.Result{
		calls(bash("0", "a"), bash("0", "b"), bash("0", "c")), answer("done", llm.FinishStop),
	}})
	c := connect(t, f)
	c.answer = func(p sdkacp.RequestPermissionRequest) string {
		if title, _ := p.ToolCall.Title.Value(); title == "b" {
			return "reject_once"
		}

		return "allow_once"
	}
	c.mustPrompt(t, c.open(t), "go", sdkacp.StopReasonEndTurn)

	if len(c.asked) != 3 || ran.Load() != 2 {
		t.Fatalf("asked %d and ran %d times", len(c.asked), ran.Load())
	}

	ids := map[string]sdkacp.ToolCallId{}

	for _, u := range c.updates {
		if u.ToolCall != nil {
			ids[u.ToolCall.Title] = u.ToolCall.ToolCallId
		}
	}

	for _, p := range c.asked {
		if title, _ := p.ToolCall.Title.Value(); ids[title] != p.ToolCall.ToolCallId {
			t.Errorf("the question about %q has another call's ID", title)
		}
	}
}

func TestSubAgentAsks(t *testing.T) {
	for _, option := range []string{"allow_once", "reject_once"} {
		t.Run(option, func(t *testing.T) {
			var ran atomic.Int32

			c := connect(t, func(_ context.Context, cfg acp.SessionConfig) (*agent.Agent, error) {
				shell, err := fakeBash(&ran)
				if err != nil {
					return nil, err
				}

				cfg.Policy.Apply(shell)

				sub, err := agent.New(&script{results: []llm.Result{
					calls(bash("1", "ls")), answer("sub done", llm.FinishStop),
				}}, "sub", "a sub-agent")
				if err != nil {
					return nil, err
				}

				tool, err := sub.AsTool("helper", "helps")
				if err != nil {
					return nil, err
				}

				a, err := agent.New(&script{results: []llm.Result{
					calls(call("1", "helper", `{"input":"x"}`)), answer("done", llm.FinishStop),
				}}, "main", "a main agent")
				if err != nil {
					return nil, err
				}

				return a, errors.Join(sub.AddTool(shell), a.AddTool(tool))
			})
			c.answer = func(sdkacp.RequestPermissionRequest) string { return option }
			c.mustPrompt(t, c.open(t), "go", sdkacp.StopReasonEndTurn)

			want := "call #2 ls pending {\"command\":\"ls\"}\nupdate #2 in_progress\n" +
				"update #1 completed {\"output\":\"sub done\"}\ntext done\nupdate #2 completed\n"
			if option == "reject_once" {
				want = "call #2 ls pending {\"command\":\"ls\"}\nupdate #2 failed\n" +
					"update #1 completed {\"output\":\"sub done\"}\ntext done\n"
			}

			if log := c.log(t); !strings.HasSuffix(log, want) {
				t.Fatalf("got:\n%s\nwant it to end with:\n%s", log, want)
			}

			if len(c.asked) != 1 || c.asked[0].ToolCall.ToolCallId != c.updates[1].ToolCall.ToolCallId {
				t.Fatalf("got %+v", c.asked)
			}
		})
	}
}

func TestToolCallDescriptions(t *testing.T) {
	long := "echo " + strings.Repeat("a", 200) + " && rm -rf x"

	for name, tt := range map[string]struct {
		tool, args string // CWD in args stands for the session's directory
		kind       sdkacp.ToolKind
		title      string
		location   string
		line       int64
		content    string
	}{
		"read":        {"read", `{"file_path":"CWD/a/b.go"}`, sdkacp.ToolKindRead, "read a/b.go", "CWD/a/b.go", 0, ""},
		"read offset": {"read", `{"file_path":"CWD/b.go","offset":41}`, sdkacp.ToolKindRead, "read b.go", "CWD/b.go", 42, ""},
		"outside":     {"read", `{"file_path":"/no/hosts"}`, sdkacp.ToolKindRead, "read /no/hosts", "/no/hosts", 0, ""},
		"read path":   {"read", `{"path":"CWD/x"}`, sdkacp.ToolKindRead, "read", "", 0, ""},
		"glob":        {"glob", `{"pattern":"*.go"}`, sdkacp.ToolKindSearch, "glob *.go", "", 0, ""},
		"grep": {
			"grep", `{"pattern":"foo","path":"sub","file_path":"other"}`, sdkacp.ToolKindSearch, "grep foo in sub", "CWD/sub", 0, "",
		},
		"bash":      {"bash", `{"command":"go test\n  ./..."}`, sdkacp.ToolKindExecute, "go test ./...", "", 0, "text go test\n  ./..."},
		"bash long": {"bash", toJSON(map[string]string{"command": long}), sdkacp.ToolKindExecute, long[:120] + "…", "", 0, "text " + long},
		"bash hidden": {
			"bash", toJSON(map[string]string{"command": "a \u202eb\u202c \x1b[8mc"}), sdkacp.ToolKindExecute,
			`a \u202eb\u202c \x1b[8mc`, "", 0, `text a \u202eb\u202c \x1b[8mc`,
		},
		"web_fetch":  {"web_fetch", `{"url":"https://x.org"}`, sdkacp.ToolKindFetch, "web_fetch https://x.org", "", 0, ""},
		"other path": {"mine", `{"path":"x/../y"}`, sdkacp.ToolKindOther, "mine y", "CWD/y", 0, `text {"path":"x/../y"}`},
		"other type": {"mine", `{"path":["x"]}`, sdkacp.ToolKindOther, "mine", "", 0, `text {"path":["x"]}`},
		"invalid":    {"read", `{"file_pa`, sdkacp.ToolKindRead, "read", "", 0, ""},
	} {
		t.Run(name, func(t *testing.T) {
			cwd := t.TempDir()
			args := strings.ReplaceAll(tt.args, "CWD", cwd)
			c := connect(t, factory(&script{results: []llm.Result{
				calls(call("1", tt.tool, args)), answer("done", llm.FinishStop),
			}}))
			c.mustPrompt(t, c.openIn(t, cwd), "go", sdkacp.StopReasonEndTurn)

			got := c.updates[0].ToolCall
			if got.Kind != tt.kind || got.Title != tt.title {
				t.Errorf("got %q, %q, want %q, %q", got.Kind, got.Title, tt.kind, tt.title)
			}

			if json.Valid([]byte(args)) && string(got.RawInput) != args {
				t.Errorf("got raw input %s, want %s", got.RawInput, args)
			}

			var location string

			var line int64

			if len(got.Locations) > 0 {
				location = got.Locations[0].Path
				if got.Locations[0].Line != nil {
					line = *got.Locations[0].Line
				}
			}

			if want := strings.ReplaceAll(tt.location, "CWD", cwd); location != want || line != tt.line {
				t.Errorf("got %s:%d, want %s:%d", location, line, want, tt.line)
			}

			if content := strings.ReplaceAll(tt.content, "CWD", cwd); unfence(render(got.Content)) != content {
				t.Errorf("got content %s, want %s", render(got.Content), content)
			}
		})
	}
}

// render writes content as "diff PATH: OLD -> NEW" or "text TEXT" lines.
func render(content []sdkacp.ToolCallContent) string {
	lines := make([]string, 0, len(content))

	for _, item := range content {
		switch {
		case item.Diff != nil && item.Diff.OldText != nil:
			lines = append(lines, fmt.Sprintf("diff %s: %q -> %q", item.Diff.Path, *item.Diff.OldText, item.Diff.NewText))
		case item.Diff != nil:
			lines = append(lines, fmt.Sprintf("diff %s: new %q", item.Diff.Path, item.Diff.NewText))
		case item.Content != nil:
			lines = append(lines, "text "+item.Content.Content.Text.Text)
		}
	}

	return strings.Join(lines, "\n")
}

func TestDiffs(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	edits := []map[string]any{
		{"old_string": "a", "new_string": "b"}, {"old_string": "c", "new_string": "d", "replace_all": true},
	}

	const unseen = "text Writes ` PATH `; its current content is not shown.\ntext x"

	for name, tt := range map[string]struct {
		tool, path string
		args       map[string]any
		want       string // PATH stands for the file's path
	}{
		"new file":  {"write", "new", map[string]any{"content": "x"}, `diff PATH: new "x"`},
		"overwrite": {"write", "old", map[string]any{"content": "x"}, `diff PATH: "before" -> "x"`},
		"empty":     {"write", "empty", map[string]any{"content": "x"}, `diff PATH: "" -> "x"`},
		"junk":      {"write", "old", map[string]any{"content": "x", "offset": "y"}, `diff PATH: "before" -> "x"`},
		"outside":   {"write", outside, map[string]any{"content": "x"}, unseen},
		"directory": {"write", "", map[string]any{"content": "x"}, unseen},
		"large":     {"write", "large", map[string]any{"content": "x"}, unseen},
		"binary":    {"write", "binary", map[string]any{"content": "x"}, unseen},
		"link in": {
			"write", "in", map[string]any{"content": "x"}, "text Real file: ` CWD/old `\ndiff PATH: \"before\" -> \"x\"",
		},
		"link out": {
			"write", "out",
			map[string]any{"content": "x"},
			"text Real file: ` " + outside + " `\n\nWrites ` PATH `; its current content is not shown.\ntext x",
		},
		"edit": {
			"edit", "old", map[string]any{"old_string": "bef", "new_string": "aft"}, `diff PATH: "bef" -> "aft"`,
		},
		"edit all": {
			"edit", "old",
			map[string]any{"old_string": "e", "new_string": "a", "replace_all": true},
			"text Edit 1 of 1 replaces every occurrence of its old text.\ndiff PATH: \"e\" -> \"a\"",
		},
		"multi_edit": {
			"multi_edit", "old",
			map[string]any{"edits": edits},
			"text Edit 2 of 2 replaces every occurrence of its old text.\n" +
				"diff PATH: \"a\" -> \"b\"\ndiff PATH: \"c\" -> \"d\"",
		},
	} {
		t.Run(name, func(t *testing.T) {
			cwd := t.TempDir()
			for file, data := range map[string]string{
				"old": "before", "empty": "", "large": strings.Repeat("a", 1<<20+1), "binary": "\xff\x00",
			} {
				if err := os.WriteFile(filepath.Join(cwd, file), []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			if err := errors.Join(os.Symlink(outside, filepath.Join(cwd, "out")),
				os.Symlink("old", filepath.Join(cwd, "in"))); err != nil {
				t.Fatal(err)
			}

			path := tt.path
			if !filepath.IsAbs(path) {
				path = filepath.Join(cwd, path)
			}

			tt.args["file_path"] = path

			f, _ := guarded(&script{results: []llm.Result{
				calls(call("1", tt.tool, toJSON(tt.args))), answer("done", llm.FinishStop),
			}})
			c := connect(t, f)
			c.mustPrompt(t, c.openIn(t, cwd), "go", sdkacp.StopReasonEndTurn)

			want := strings.NewReplacer("PATH", path, "CWD", cwd).Replace(tt.want)
			if got := unfence(render(c.updates[0].ToolCall.Content)); got != want {
				t.Errorf("the call shows:\n%s\nwant:\n%s", got, want)
			}

			if tt.tool != "write" {
				return // not a tool of this agent, so it is not asked
			}

			if content, _ := c.asked[0].ToolCall.Content.Value(); unfence(render(content)) != want {
				t.Errorf("the question shows:\n%s\nwant:\n%s", render(content), want)
			}
		})
	}
}

// TestDiffIsKept checks the content of the last update: unset, which keeps the
// diff, for a write that worked, and the error for one that did not.
func TestDiffIsKept(t *testing.T) {
	cwd := t.TempDir()
	write := func(content string) llm.Result {
		return calls(call(content, "write", toJSON(map[string]string{"file_path": filepath.Join(cwd, "f"), "content": content})))
	}
	f, _ := guarded(&script{results: []llm.Result{write("one"), write("two"), answer("done", llm.FinishStop)}})
	c := connect(t, f)
	c.answer = func(p sdkacp.RequestPermissionRequest) string {
		if content, _ := p.ToolCall.Content.Value(); content[0].Diff.NewText == "one" {
			return "allow_once"
		}

		return "reject_once"
	}
	c.mustPrompt(t, c.openIn(t, cwd), "go", sdkacp.StopReasonEndTurn)

	i := slices.IndexFunc(c.updates, func(u sdkacp.SessionUpdate) bool {
		if u.ToolCallUpdate == nil {
			return false
		}

		status, _ := u.ToolCallUpdate.Status.Value()

		return status == sdkacp.ToolCallStatusCompleted
	})
	if i < 0 || !c.updates[i].ToolCallUpdate.Content.IsUnset() {
		t.Fatalf("the diff was replaced:\n%s", c.log(t))
	}

	if log := c.log(t); !strings.Contains(log, "update #2 failed Error executing tool 'write'") {
		t.Fatalf("got:\n%s", log)
	}

	if data, err := os.ReadFile(filepath.Join(cwd, "f")); err != nil || string(data) != "one" {
		t.Fatalf("got %q, %v", data, err)
	}
}

func TestDeniedWriteDoesNotShowTheFile(t *testing.T) {
	cwd := t.TempDir()
	path := filepath.Join(cwd, ".env")

	if err := os.WriteFile(path, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	f, _ := guarded(&script{results: []llm.Result{
		calls(call("1", "write", toJSON(map[string]string{"file_path": path, "content": "x"}))), answer("done", llm.FinishStop),
	}})
	c := connect(t, f, acp.WithPermissions(permission.WithDeny("write(*/.env)")))
	c.mustPrompt(t, c.openIn(t, cwd), "go", sdkacp.StopReasonEndTurn)

	if got := c.updates[0].ToolCall.Content; len(got) != 0 {
		t.Fatalf("got %s", render(got))
	}
}

func TestUsage(t *testing.T) {
	result := answer("done", llm.FinishStop)
	result.Usage = &llm.Usage{InputTokens: 1, OutputTokens: 20, CacheReadTokens: 300, CacheWriteTokens: 4000, ReasoningTokens: 7}

	for name, opts := range map[string][]acp.Option{"with window": {acp.WithContextWindow(100_000)}, "without": nil} {
		t.Run(name, func(t *testing.T) {
			c := connect(t, factory(&script{results: []llm.Result{result}}), opts...)
			c.mustPrompt(t, c.open(t), "go", sdkacp.StopReasonEndTurn)

			var got []sdkacp.SessionUsageUpdate

			for _, u := range c.updates {
				if u.UsageUpdate != nil {
					got = append(got, *u.UsageUpdate)
				}
			}

			if opts == nil && len(got) == 0 {
				return
			}

			if len(got) != 1 || got[0].Used != 4321 || got[0].Size != 100_000 {
				t.Fatalf("got %+v", got)
			}
		})
	}
}
