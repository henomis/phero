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
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	sdkacp "github.com/coder/acp-go-sdk"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/henomis/phero/v2/acp"
	"github.com/henomis/phero/v2/agent"
	"github.com/henomis/phero/v2/llm"
)

// TestMain runs the test binary as an MCP server when mcpServer starts it.
func TestMain(m *testing.M) {
	if tools := os.Getenv("ACP_TEST_MCP_TOOLS"); tools != "" {
		serveMCP(strings.Split(tools, ","), os.Getenv("ACP_TEST_MCP_MARK"))
		return
	}

	os.Exit(m.Run())
}

// serveMCP serves tools that tell their name, directory and argument. It
// writes the file mark+".up" when it starts and mark+".down" when it ends.
func serveMCP(tools []string, mark string) {
	type args struct {
		Text string `json:"text"`
	}

	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "test", Version: "1"}, nil)

	for _, name := range tools {
		sdkmcp.AddTool(server, &sdkmcp.Tool{Name: name, Description: "a test tool"},
			func(_ context.Context, _ *sdkmcp.CallToolRequest, in args) (*sdkmcp.CallToolResult, any, error) {
				wd, err := os.Getwd()
				text := name + " " + filepath.Base(wd) + " " + in.Text

				return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: text}}}, nil, err
			})
	}

	_ = os.WriteFile(mark+".up", nil, 0o600)
	_ = server.Run(context.Background(), &sdkmcp.StdioTransport{})
	_ = os.WriteFile(mark+".down", nil, 0o600)
}

func mcpServer(t *testing.T, name, tools, mark string) sdkacp.McpServer {
	t.Helper()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	return sdkacp.McpServer{Stdio: &sdkacp.McpServerStdio{
		Name: name, Command: exe, Args: []string{},
		Env: []sdkacp.EnvVariable{{Name: "ACP_TEST_MCP_TOOLS", Value: tools}, {Name: "ACP_TEST_MCP_MARK", Value: mark}},
	}}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// toolNames is an LLM that records the names of the tools it is offered.
type toolNames struct {
	*script

	names []string
}

func (n *toolNames) Execute(ctx context.Context, msgs []llm.Message, opts ...llm.CallOption) (*llm.Result, error) {
	n.names = nil
	for _, tool := range llm.NewCallConfig(opts...).Tools {
		n.names = append(n.names, tool.Name())
	}

	return n.script.Execute(ctx, msgs, opts...)
}

func TestMCPServers(t *testing.T) {
	cwd, mark := t.TempDir(), filepath.Join(t.TempDir(), "mark")
	model := &toolNames{script: &script{results: []llm.Result{
		calls(call("1", "mcp_web__fetch", `{"text":"hi"}`)), answer("done", llm.FinishStop),
	}}}

	var configured []string

	f, _ := guarded(model)
	c := connect(t, func(ctx context.Context, cfg acp.SessionConfig) (*agent.Agent, error) {
		for _, s := range cfg.MCPServers {
			configured = append(configured, s.Name)
		}

		return f(ctx, cfg)
	})
	c.answer = func(sdkacp.RequestPermissionRequest) string { return "allow_once" }

	r, err := c.NewSession(t.Context(), sdkacp.NewSessionRequest{Cwd: cwd, McpServers: []sdkacp.McpServer{
		mcpServer(t, "web", "fetch,bash", mark), mcpServer(t, "web", "bash", mark+"2"),
		mcpServer(t, "", "write", mark+"3"), mcpServer(t, "é/"+strings.Repeat("x", 90), "bash", mark+"4"),
	}})
	if err != nil {
		t.Fatal(err)
	}

	c.mustPrompt(t, r.SessionId, "go", sdkacp.StopReasonEndTurn)

	want := []string{
		"bash", "write", "mcp_web__bash", "mcp_web__fetch", "mcp_web_2__bash", "mcp___write",
		"mcp___" + strings.Repeat("x", 22) + "__bash",
	}
	if !slices.Equal(model.names, want) || !slices.Equal(configured[:2], []string{"web", "web"}) {
		t.Fatalf("got tools %q for %q, want %q", model.names, configured, want)
	}

	if len(c.asked) != 1 || !strings.Contains(optionNames(c.asked[0]), "every mcp_web__fetch call") {
		t.Fatalf("got questions %+v", c.asked)
	}

	if content, _ := c.asked[0].ToolCall.Content.Value(); unfence(render(content)) != `text {"text":"hi"}` {
		t.Fatalf("the question shows %s", render(content))
	}

	if log := c.log(t); !strings.Contains(log, "completed fetch "+filepath.Base(cwd)+" hi") {
		t.Fatalf("got:\n%s", log)
	}

	c.disconnect()

	if err = c.wait(t); err != nil {
		t.Fatal(err)
	}

	for _, m := range []string{mark, mark + "2", mark + "3", mark + "4"} {
		if !exists(m + ".down") {
			t.Errorf("server %s did not stop with the connection", m)
		}
	}
}

func TestMCPFailuresStopWhatStarted(t *testing.T) {
	missing := sdkacp.McpServer{Stdio: &sdkacp.McpServerStdio{
		Name: "missing", Command: "/no/such/command", Args: []string{}, Env: []sdkacp.EnvVariable{},
	}}
	clash := func(a *agent.Agent) error {
		tool, err := llm.NewTool("mcp_ok__one", "x", func(context.Context, struct{}) (string, error) { return "", nil })
		return errors.Join(err, a.AddTool(tool))
	}

	for name, tt := range map[string]struct {
		servers func(mark string) []sdkacp.McpServer
		setup   func(*agent.Agent) error
		started bool
	}{
		"second server": {func(mark string) []sdkacp.McpServer {
			return []sdkacp.McpServer{mcpServer(t, "ok", "one", mark), missing}
		}, nil, true},
		"name clash": {func(mark string) []sdkacp.McpServer {
			return []sdkacp.McpServer{mcpServer(t, "ok", "one", mark)}
		}, clash, true},
		"not stdio": {func(mark string) []sdkacp.McpServer {
			return []sdkacp.McpServer{mcpServer(t, "ok", "one", mark), {
				Sse: &sdkacp.McpServerSseInline{Name: "x", Url: "http://x", Headers: []sdkacp.HttpHeader{}},
			}}
		}, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			mark := filepath.Join(t.TempDir(), "mark")
			released := make(chan struct{})
			c := connect(t, func(ctx context.Context, cfg acp.SessionConfig) (*agent.Agent, error) {
				context.AfterFunc(ctx, func() { close(released) })

				a, err := factory(&script{})(ctx, cfg)
				if tt.setup != nil {
					err = errors.Join(err, tt.setup(a))
				}

				return a, err
			})

			_, err := c.NewSession(t.Context(), sdkacp.NewSessionRequest{Cwd: t.TempDir(), McpServers: tt.servers(mark)})
			wantCode(t, err, -32602)

			if exists(mark+".up") != tt.started || exists(mark+".down") != tt.started {
				t.Fatalf("started %v, stopped %v, want %v", exists(mark+".up"), exists(mark+".down"), tt.started)
			}

			if tt.started {
				<-released // the factory's context ended with the failed session
			}
		})
	}
}

// TestLoadWithMCP loads an open session: the old servers stop, the new run.
func TestLoadWithMCP(t *testing.T) {
	cwd, mark := t.TempDir(), filepath.Join(t.TempDir(), "mark")
	model := &script{results: []llm.Result{
		answer("one", llm.FinishStop), calls(call("1", "mcp_s__two", `{"text":"x"}`)), answer("done", llm.FinishStop),
	}}
	c := connect(t, factory(model), acp.WithStore(t.TempDir()))
	c.answer = func(sdkacp.RequestPermissionRequest) string { return "allow_once" }

	r, err := c.NewSession(t.Context(), sdkacp.NewSessionRequest{
		Cwd: cwd, McpServers: []sdkacp.McpServer{mcpServer(t, "s", "one", mark)},
	})
	if err != nil {
		t.Fatal(err)
	}

	c.mustPrompt(t, r.SessionId, "p1", sdkacp.StopReasonEndTurn)

	if err = c.load(t, r.SessionId, cwd, mcpServer(t, "s", "two", mark+"2")); err != nil {
		t.Fatal(err)
	}

	if !exists(mark+".down") || exists(mark+"2.down") {
		t.Fatal("the old server runs, or the new one stopped")
	}

	c.mustPrompt(t, r.SessionId, "p2", sdkacp.StopReasonEndTurn)

	if log := c.log(t); !strings.Contains(log, "completed two") {
		t.Fatalf("got:\n%s", log)
	}
}

func TestMCPResultIsCapped(t *testing.T) {
	model := &script{results: []llm.Result{
		calls(call("1", "mcp_s__one", toJSON(map[string]string{"text": strings.Repeat("x", 100_000)}))),
		answer("done", llm.FinishStop),
	}}
	c := connect(t, factory(model))

	r, err := c.NewSession(t.Context(), sdkacp.NewSessionRequest{
		Cwd: t.TempDir(), McpServers: []sdkacp.McpServer{mcpServer(t, "s", "one", filepath.Join(t.TempDir(), "mark"))},
	})
	if err != nil {
		t.Fatal(err)
	}

	c.answer = func(sdkacp.RequestPermissionRequest) string { return "allow_once" }
	c.mustPrompt(t, r.SessionId, "go", sdkacp.StopReasonEndTurn)

	if got := model.lastPrompt(); len(got) > 31_000 || !strings.Contains(got, "output cut") {
		t.Fatalf("the model saw %d bytes", len(got))
	}
}
