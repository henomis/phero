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
	"io"
	"iter"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkacp "github.com/coder/acp-go-sdk"

	"github.com/henomis/phero/v2/acp"
	"github.com/henomis/phero/v2/agent"
	"github.com/henomis/phero/v2/llm"
	bashtool "github.com/henomis/phero/v2/tool/bash"
	"github.com/henomis/phero/v2/tool/permission"
)

// recorder is an ACP client that keeps the updates it gets. Its other methods
// are never called.
type recorder struct {
	sdkacp.Client

	// answer answers a permission request; nil rejects it.
	answer func(sdkacp.RequestPermissionRequest) string

	mu      sync.Mutex
	updates []sdkacp.SessionUpdate
	asked   []sdkacp.RequestPermissionRequest
}

func (r *recorder) RequestPermission(
	_ context.Context, p sdkacp.RequestPermissionRequest,
) (sdkacp.RequestPermissionResponse, error) {
	r.mu.Lock()
	r.asked = append(r.asked, p)
	r.mu.Unlock()

	option := "reject_once"
	if r.answer != nil {
		option = r.answer(p)
	}

	if option == "" {
		return sdkacp.RequestPermissionResponse{Outcome: sdkacp.NewRequestPermissionOutcomeCancelled()}, nil
	}

	return sdkacp.RequestPermissionResponse{
		Outcome: sdkacp.NewRequestPermissionOutcomeSelected(sdkacp.PermissionOptionId(option)),
	}, nil
}

func (r *recorder) SessionUpdate(_ context.Context, n sdkacp.SessionNotification) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.updates = append(r.updates, n.Update)

	return nil
}

// log renders the updates one per line, with tool call IDs as #1, #2, ...
func (r *recorder) log(t *testing.T) string {
	t.Helper()

	r.mu.Lock()
	defer r.mu.Unlock()

	var b strings.Builder

	ids := map[sdkacp.ToolCallId]int{}

	for _, u := range r.updates {
		switch {
		case u.AgentMessageChunk != nil:
			fmt.Fprintf(&b, "text %s\n", u.AgentMessageChunk.Content.Text.Text)
		case u.UserMessageChunk != nil:
			fmt.Fprintf(&b, "user %s\n", u.UserMessageChunk.Content.Text.Text)
		case u.AgentThoughtChunk != nil:
			fmt.Fprintf(&b, "thought %s\n", u.AgentThoughtChunk.Content.Text.Text)
		case u.ToolCall != nil:
			if ids[u.ToolCall.ToolCallId] != 0 || u.ToolCall.ToolCallId == "" {
				t.Errorf("tool call ID %q is empty or not unique", u.ToolCall.ToolCallId)
			}

			ids[u.ToolCall.ToolCallId] = len(ids) + 1
			fmt.Fprintf(&b, "call #%d %s %s %s\n", len(ids), u.ToolCall.Title, u.ToolCall.Status, u.ToolCall.RawInput)
		case u.ToolCallUpdate != nil:
			status, _ := u.ToolCallUpdate.Status.Value()
			fmt.Fprintf(&b, "update #%d %s", ids[u.ToolCallUpdate.ToolCallId], status)

			content, _ := u.ToolCallUpdate.Content.Value()
			for _, item := range content {
				fmt.Fprintf(&b, " %s", item.Content.Content.Text.Text)
			}

			b.WriteString("\n")
		default:
			t.Errorf("unexpected update %+v", u)
		}
	}

	return unfence(b.String())
}

// unfence takes simple code fences out, which TestFences checks.
func unfence(s string) string {
	return strings.NewReplacer("```\n", "", "\n```", "").Replace(s)
}

// client is a client connected to a server that runs in the background.
type client struct {
	*sdkacp.ClientSideConnection
	*recorder

	disconnect func()
	stop       context.CancelFunc
	done       chan error
}

func connect(t *testing.T, factory acp.Factory, opts ...acp.Option) *client {
	t.Helper()

	srv, err := acp.New(factory, opts...)
	if err != nil {
		t.Fatal(err)
	}

	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	ctx, cancel := context.WithCancel(t.Context())
	c := &client{
		recorder:   &recorder{},
		disconnect: func() { clientOut.Close() },
		stop:       cancel,
		done:       make(chan error, 1),
	}

	ended := make(chan struct{})

	go func() {
		defer close(ended)

		c.done <- srv.Run(ctx, serverIn, serverOut)
	}()

	c.ClientSideConnection = sdkacp.NewClientSideConnection(c.recorder, clientOut, clientIn)

	t.Cleanup(func() {
		cancel()
		clientOut.Close()
		serverOut.Close()
		<-ended
	})

	return c
}

func (c *client) wait(t *testing.T) error {
	t.Helper()

	select {
	case err := <-c.done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
		return nil
	}
}

func (c *client) open(t *testing.T) sdkacp.SessionId {
	t.Helper()

	return c.openIn(t, t.TempDir())
}

func (c *client) openIn(t *testing.T, cwd string) sdkacp.SessionId {
	t.Helper()

	s, err := c.NewSession(t.Context(), sdkacp.NewSessionRequest{Cwd: cwd, McpServers: []sdkacp.McpServer{}})
	if err != nil {
		t.Fatal(err)
	}

	return s.SessionId
}

func (c *client) prompt(t *testing.T, id sdkacp.SessionId, text string) (sdkacp.StopReason, error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	r, err := c.Prompt(ctx, sdkacp.PromptRequest{SessionId: id, Prompt: []sdkacp.ContentBlock{sdkacp.TextBlock(text)}})

	return r.StopReason, err
}

func (c *client) mustPrompt(t *testing.T, id sdkacp.SessionId, text string, want sdkacp.StopReason) {
	t.Helper()

	got, err := c.prompt(t, id, text)
	if err != nil || got != want {
		t.Fatalf("prompt %q: got %q, %v, want %q", text, got, err, want)
	}
}

func wantCode(t *testing.T, err error, code int) {
	t.Helper()

	var reqErr *sdkacp.RequestError
	if !errors.As(err, &reqErr) || reqErr.Code != code {
		t.Fatalf("got error %v, want code %d", err, code)
	}
}

func factory(client llm.LLM, setup ...func(*agent.Agent)) acp.Factory {
	return func(context.Context, acp.SessionConfig) (*agent.Agent, error) {
		a, err := agent.New(client, "test", "a test agent")
		if err != nil {
			return nil, err
		}

		for _, f := range setup {
			f(a)
		}

		return a, nil
	}
}

// script answers each call with the next result, and records the prompts.
type script struct {
	mu      sync.Mutex
	results []llm.Result
	prompts [][]llm.Message
}

func (s *script) Execute(_ context.Context, msgs []llm.Message, _ ...llm.CallOption) (*llm.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.prompts = append(s.prompts, msgs)
	if len(s.results) == 0 {
		return nil, errors.New("script is over")
	}

	r := s.results[0]
	s.results = s.results[1:]

	return &r, nil
}

func answer(text string, finish llm.FinishReason) llm.Result {
	return llm.Result{
		Message:      &llm.Message{Role: llm.RoleAssistant, Parts: []llm.ContentPart{llm.Text(text)}},
		FinishReason: finish,
	}
}

func calls(calls ...llm.ToolCall) llm.Result {
	return llm.Result{
		Message:      &llm.Message{Role: llm.RoleAssistant, ToolCalls: calls},
		FinishReason: llm.FinishToolCalls,
	}
}

func call(id, name, args string) llm.ToolCall {
	tc := llm.ToolCall{ID: id}
	tc.Function.Name, tc.Function.Arguments = name, args

	return tc
}

type echoArgs struct {
	Text string `json:"text"`
}

func withTool(t *testing.T, name string, handler func(context.Context, echoArgs) (string, error)) func(*agent.Agent) {
	t.Helper()

	tool, err := llm.NewTool(name, "a test tool", handler)
	if err != nil {
		t.Fatal(err)
	}

	return func(a *agent.Agent) {
		if addErr := a.AddTool(tool); addErr != nil {
			t.Error(addErr)
		}
	}
}

// blocking returns an LLM whose calls signal started, then wait for release or
// the end of their context.
func blocking() (client llm.LLM, started, release chan struct{}) {
	started, release = make(chan struct{}, 1), make(chan struct{})

	return llm.Func(func(ctx context.Context, _ []llm.Message, _ ...llm.CallOption) (*llm.Result, error) {
		started <- struct{}{}

		select {
		case <-release:
			r := answer("released", llm.FinishStop)
			return &r, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}), started, release
}

type streaming struct{ llm.LLM }

func (streaming) ExecuteStream(context.Context, []llm.Message, ...llm.CallOption) iter.Seq2[llm.StreamChunk, error] {
	return func(yield func(llm.StreamChunk, error) bool) {
		msg := answer("Hello", llm.FinishStop).Message
		_ = yield(llm.StreamChunk{ReasoningDelta: "hmm"}, nil) &&
			yield(llm.StreamChunk{TextDelta: "Hel"}, nil) &&
			yield(llm.StreamChunk{TextDelta: "lo"}, nil) &&
			yield(llm.StreamChunk{Done: true, Message: msg, FinishReason: llm.FinishStop}, nil)
	}
}

func TestNewRequiresFactory(t *testing.T) {
	if _, err := acp.New(nil); !errors.Is(err, acp.ErrFactoryRequired) {
		t.Fatalf("got %v", err)
	}
}

func TestInitialize(t *testing.T) {
	c := connect(t, factory(&script{}), acp.WithName("coder"), acp.WithVersion("1.2.3"))

	r, err := c.Initialize(t.Context(), sdkacp.InitializeRequest{ProtocolVersion: sdkacp.ProtocolVersionNumber})
	if err != nil {
		t.Fatal(err)
	}

	if r.ProtocolVersion != sdkacp.ProtocolVersionNumber || r.AgentInfo.Name != "coder" || r.AgentInfo.Version != "1.2.3" {
		t.Fatalf("got %+v", r)
	}
}

func TestStreamsTextAndReasoning(t *testing.T) {
	c := connect(t, factory(streaming{}))
	c.mustPrompt(t, c.open(t), "hi", sdkacp.StopReasonEndTurn)

	if got, want := c.log(t), "thought hmm\ntext Hel\ntext lo\n"; got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestToolCalls(t *testing.T) {
	// The same provider ID in each round, invalid arguments, then no ID.
	s := &script{results: []llm.Result{
		calls(call("0", "echo", `{"text":"a"}`)),
		calls(call("0", "echo", `{"text`)),
		calls(call("", "echo", `{"text":"c"}`)),
		answer("done", llm.FinishStop),
	}}
	c := connect(t, factory(s, withTool(t, "echo", func(_ context.Context, in echoArgs) (string, error) {
		return "echo " + in.Text, nil
	})), acp.WithPermissions(permission.WithDefault(permission.Allow)))
	c.mustPrompt(t, c.open(t), "go", sdkacp.StopReasonEndTurn)

	log := c.log(t)
	for _, want := range []string{
		"call #1 echo pending {\"text\":\"a\"}\nupdate #1 in_progress\nupdate #1 completed echo a\n",
		"call #2 echo pending \"{\\\"text\"\nupdate #2 in_progress\nupdate #2 failed ",
		"call #3 echo pending {\"text\":\"c\"}\nupdate #3 in_progress\nupdate #3 completed echo c\ntext done\n",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("got:\n%s\nwant it to contain:\n%s", log, want)
		}
	}
}

func TestTurnsShareAConversationPerSession(t *testing.T) {
	s := &script{results: []llm.Result{
		answer("one", llm.FinishStop), answer("no", llm.FinishContentFilter),
		answer("two", llm.FinishStop), answer("three", llm.FinishStop),
	}}
	c := connect(t, factory(s))
	first := c.open(t)

	c.mustPrompt(t, first, "p1", sdkacp.StopReasonEndTurn)
	c.mustPrompt(t, first, "refused", sdkacp.StopReasonRefusal)
	c.mustPrompt(t, first, "p2", sdkacp.StopReasonEndTurn)
	c.mustPrompt(t, c.open(t), "p3", sdkacp.StopReasonEndTurn)

	got := make([]string, 0, len(s.prompts))

	for _, msgs := range s.prompts {
		texts := make([]string, 0, len(msgs))
		for _, m := range msgs[1:] { // without the system prompt
			texts = append(texts, m.TextContent())
		}

		got = append(got, strings.Join(texts, ","))
	}

	// The refused prompt is left out of the next one.
	if want := "p1|p1,one,refused|p1,one,p2|p3"; strings.Join(got, "|") != want {
		t.Fatalf("got %q, want %q", strings.Join(got, "|"), want)
	}
}

func TestResourceLinkAndUnsupportedContent(t *testing.T) {
	s := &script{results: []llm.Result{answer("ok", llm.FinishStop)}}
	c := connect(t, factory(s))
	id := c.open(t)

	for _, blocks := range [][]sdkacp.ContentBlock{
		{},
		{sdkacp.TextBlock(" ")},
		{sdkacp.TextBlock("see"), sdkacp.ImageBlock("AAAA", "image/png")},
	} {
		_, err := c.Prompt(t.Context(), sdkacp.PromptRequest{SessionId: id, Prompt: blocks})
		wantCode(t, err, -32602)
	}

	_, err := c.Prompt(t.Context(), sdkacp.PromptRequest{SessionId: id, Prompt: []sdkacp.ContentBlock{
		sdkacp.TextBlock("read"), sdkacp.ResourceLinkBlock("a.go", "file:///a.go"),
	}})
	if err != nil {
		t.Fatal(err)
	}

	if got, want := s.prompts[0][1].TextContent(), "read\n[a.go](file:///a.go)"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestNewSessionErrors(t *testing.T) {
	c := connect(t, factory(&script{}))

	server := sdkacp.McpServer{Http: &sdkacp.McpServerHttpInline{Name: "x", Url: "http://x", Headers: []sdkacp.HttpHeader{}}}

	for name, p := range map[string]sdkacp.NewSessionRequest{
		"relative": {Cwd: ".", McpServers: []sdkacp.McpServer{}},
		"missing":  {Cwd: filepath.Join(t.TempDir(), "none"), McpServers: []sdkacp.McpServer{}},
		"mcp":      {Cwd: t.TempDir(), McpServers: []sdkacp.McpServer{server}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := c.NewSession(t.Context(), p)
			wantCode(t, err, -32602)
		})
	}

	_, err := c.prompt(t, "nope", "hi")
	wantCode(t, err, -32002)
}

func TestFactoryErrors(t *testing.T) {
	for name, tt := range map[string]struct {
		err  error
		code int
	}{
		"plain":    {errors.New("no model"), -32603},
		"request":  {fmt.Errorf("wrapped: %w", sdkacp.NewAuthRequired("log in")), -32000},
		"no agent": {nil, -32603},
	} {
		t.Run(name, func(t *testing.T) {
			c := connect(t, func(context.Context, acp.SessionConfig) (*agent.Agent, error) { return nil, tt.err })
			_, err := c.NewSession(t.Context(), sdkacp.NewSessionRequest{Cwd: t.TempDir(), McpServers: []sdkacp.McpServer{}})
			wantCode(t, err, tt.code)
		})
	}
}

func TestCancelDuringToolCall(t *testing.T) {
	s := &script{results: []llm.Result{calls(call("1", "wait", `{"text":""}`)), answer("again", llm.FinishStop)}}

	var c *client

	var id sdkacp.SessionId

	c = connect(t, factory(s, withTool(t, "wait", func(ctx context.Context, _ echoArgs) (string, error) {
		if err := c.Cancel(context.Background(), sdkacp.CancelNotification{SessionId: id}); err != nil {
			t.Error(err)
		}

		<-ctx.Done()

		return "", ctx.Err()
	})))
	id = c.open(t)

	c.mustPrompt(t, id, "go", sdkacp.StopReasonCancelled)

	if log := c.log(t); !strings.Contains(log, "update #1 failed") {
		t.Fatalf("the tool call was left open:\n%s", log)
	}

	c.mustPrompt(t, id, "go on", sdkacp.StopReasonEndTurn)
}

// wire is a client that writes its messages by hand, so several can arrive
// together.
type wire struct {
	in        *io.PipeWriter
	out       *json.Decoder
	sessionID string
}

type wireMessage struct {
	ID     int
	Result struct{ SessionID, StopReason string }
	Error  struct{ Code int }
}

func dial(t *testing.T, f acp.Factory) *wire {
	t.Helper()

	srv, err := acp.New(f)
	if err != nil {
		t.Fatal(err)
	}

	in, clientOut := io.Pipe()
	clientIn, out := io.Pipe()

	go func() {
		_ = srv.Run(t.Context(), in, out)
		out.Close()
	}()

	w := &wire{in: clientOut, out: json.NewDecoder(clientIn)}

	t.Cleanup(func() {
		clientOut.Close()
		clientIn.Close()
	})

	w.send(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":%q,"mcpServers":[]}}`, t.TempDir()))
	w.sessionID = w.response(t).Result.SessionID

	return w
}

func (w *wire) send(t *testing.T, lines ...string) {
	t.Helper()

	if _, err := io.WriteString(w.in, strings.Join(lines, "\n")+"\n"); err != nil {
		t.Fatal(err)
	}
}

// response returns the next message that is not a notification.
func (w *wire) response(t *testing.T) wireMessage {
	t.Helper()

	for {
		var m wireMessage
		if err := w.out.Decode(&m); err != nil {
			t.Fatal(err)
		}

		if m.ID != 0 {
			return m
		}
	}
}

func (w *wire) promptLine(id int) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"session/prompt",`+
		`"params":{"sessionId":%q,"prompt":[{"type":"text","text":"go"}]}}`, id, w.sessionID)
}

func (w *wire) cancelLine() string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":%q}}`, w.sessionID)
}

func TestCancelRightAfterPrompt(t *testing.T) {
	client, started, release := blocking()
	w := dial(t, factory(client))

	for i := range 200 {
		w.send(t, w.promptLine(i+2), w.cancelLine())

		if m := w.response(t); m.Result.StopReason != string(sdkacp.StopReasonCancelled) {
			t.Fatalf("got %+v", m)
		}

		select {
		case <-started:
		default:
		}
	}

	// A cancel that came before a prompt does not cancel it.
	close(release)
	w.send(t, w.cancelLine(), w.promptLine(1000))

	if m := w.response(t); m.Result.StopReason != string(sdkacp.StopReasonEndTurn) {
		t.Fatalf("got %+v", m)
	}
}

// TestPromptAfterCancelWaits sends a prompt while the cancelled turn still
// winds down, alone and followed by its own cancel.
func TestPromptAfterCancelWaits(t *testing.T) {
	for name, tt := range map[string]struct {
		cancelled bool
		want      sdkacp.StopReason
	}{
		"runs":              {false, sdkacp.StopReasonEndTurn},
		"cancelled waiting": {true, sdkacp.StopReasonCancelled},
	} {
		t.Run(name, func(t *testing.T) {
			started, release := make(chan struct{}, 1), make(chan struct{})
			first := true
			w := dial(t, factory(llm.Func(func(ctx context.Context, _ []llm.Message, _ ...llm.CallOption) (*llm.Result, error) {
				r := answer("ok", llm.FinishStop)

				if first {
					first = false

					started <- struct{}{}

					<-release // ignores the cancel
				}

				return &r, ctx.Err()
			})))

			w.send(t, w.promptLine(2))
			<-started
			w.send(t, w.cancelLine(), w.promptLine(3))

			if tt.cancelled {
				w.send(t, w.cancelLine())
			}

			time.Sleep(20 * time.Millisecond) // let the second prompt wait
			close(release)

			for range 2 {
				m := w.response(t)

				want := sdkacp.StopReasonCancelled
				if m.ID == 3 {
					want = tt.want
				}

				if m.Result.StopReason != string(want) {
					t.Fatalf("got %+v, want %q", m, want)
				}
			}

			// The cancels are used up.
			w.send(t, w.promptLine(4))

			if m := w.response(t); m.Result.StopReason != string(sdkacp.StopReasonEndTurn) {
				t.Fatalf("got %+v", m)
			}
		})
	}
}

func TestPromptsSentTogether(t *testing.T) {
	client, _, release := blocking()
	w := dial(t, factory(client))

	w.send(t, w.promptLine(2), w.promptLine(3))

	if m := w.response(t); m.Error.Code != -32602 {
		t.Fatalf("got %+v", m)
	}

	close(release)

	if m := w.response(t); m.Result.StopReason != string(sdkacp.StopReasonEndTurn) {
		t.Fatalf("got %+v", m)
	}
}

func TestConcurrentPromptIsRejected(t *testing.T) {
	client, started, release := blocking()
	c := connect(t, factory(client))
	id := c.open(t)

	first := make(chan error, 1)

	go func() {
		reason, err := c.prompt(t, id, "first")
		if err == nil && reason != sdkacp.StopReasonEndTurn {
			err = fmt.Errorf("stop reason %q", reason)
		}

		first <- err
	}()

	<-started

	_, err := c.prompt(t, id, "second")
	wantCode(t, err, -32602)

	// The first still runs, and can still be cancelled or, as here, finish.
	select {
	case err = <-first:
		t.Fatalf("the first prompt ended: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(release)

	if err = <-first; err != nil {
		t.Fatal(err)
	}
}

func TestCancelAfterRejectedPrompt(t *testing.T) {
	client, started, _ := blocking()
	c := connect(t, factory(client))
	id := c.open(t)

	first := make(chan sdkacp.StopReason, 1)

	go func() {
		reason, _ := c.prompt(t, id, "first")
		first <- reason
	}()

	<-started

	_, err := c.prompt(t, id, "second")
	wantCode(t, err, -32602)

	if err = c.Cancel(t.Context(), sdkacp.CancelNotification{SessionId: id}); err != nil {
		t.Fatal(err)
	}

	if reason := <-first; reason != sdkacp.StopReasonCancelled {
		t.Fatalf("got %q", reason)
	}
}

func TestStopReasons(t *testing.T) {
	fails := func(err error) llm.LLM {
		return llm.Func(func(context.Context, []llm.Message, ...llm.CallOption) (*llm.Result, error) { return nil, err })
	}
	loop := &script{results: []llm.Result{calls(call("1", "stop", `{"text":""}`)), answer("unreached", llm.FinishStop)}}
	stopped := &script{results: []llm.Result{calls(call("1", "stop", `{"text":""}`)), answer("unreached", llm.FinishStop)}}

	for name, tt := range map[string]struct {
		factory acp.Factory
		want    sdkacp.StopReason
	}{
		"length":    {factory(&script{results: []llm.Result{answer("cut", llm.FinishLength)}}), sdkacp.StopReasonMaxTokens},
		"filter":    {factory(&script{results: []llm.Result{answer("", llm.FinishContentFilter)}}), sdkacp.StopReasonRefusal},
		"guardrail": {factory(fails(fmt.Errorf("x: %w", llm.ErrGuardrailBlocked))), sdkacp.StopReasonRefusal},
		"iterations": {factory(loop, func(a *agent.Agent) { a.SetMaxIterations(1) },
			withTool(t, "stop", func(context.Context, echoArgs) (string, error) { return "", nil })), sdkacp.StopReasonMaxTurnRequests},
		"stop run": {factory(stopped, withTool(t, "stop", func(context.Context, echoArgs) (string, error) {
			return "", agent.StopRun(errors.New("enough"))
		})), sdkacp.StopReasonEndTurn},
	} {
		t.Run(name, func(t *testing.T) {
			c := connect(t, tt.factory)
			c.mustPrompt(t, c.open(t), "go", tt.want)
		})
	}

	c := connect(t, factory(fails(errors.New("model is down"))))
	_, err := c.prompt(t, c.open(t), "go")
	wantCode(t, err, -32603)

	if !strings.Contains(err.Error(), "model is down") {
		t.Fatalf("the cause is lost: %v", err)
	}
}

func TestHandoffIsNamed(t *testing.T) {
	target, err := agent.New(&script{}, "billing", "handles invoices")
	if err != nil {
		t.Fatal(err)
	}

	var tool string

	client := llm.Func(func(context.Context, []llm.Message, ...llm.CallOption) (*llm.Result, error) {
		r := calls(call("1", tool, `{"context":"invoice 7"}`))
		return &r, nil
	})
	c := connect(t, factory(client, func(a *agent.Agent) {
		if addErr := a.AddHandoff(target); addErr != nil {
			t.Error(addErr)
		}
	}))
	tool = handoffToolName(t, target)

	c.mustPrompt(t, c.open(t), "go", sdkacp.StopReasonEndTurn)

	if log := c.log(t); !strings.HasSuffix(log, "text handed off to billing: invoice 7\n") {
		t.Fatalf("got:\n%s", log)
	}
}

// handoffToolName asks an agent for the name of its handoff tool.
func handoffToolName(t *testing.T, target *agent.Agent) string {
	t.Helper()

	var name string

	a, err := agent.New(llm.Func(func(_ context.Context, _ []llm.Message, opts ...llm.CallOption) (*llm.Result, error) {
		name = llm.NewCallConfig(opts...).Tools[0].Name()
		r := answer("ok", llm.FinishStop)

		return &r, nil
	}), "probe", "a probe")
	if err != nil {
		t.Fatal(err)
	}

	if err = a.AddHandoff(target); err != nil {
		t.Fatal(err)
	}

	if _, err = a.Run(t.Context(), llm.Text("hi")); err != nil {
		t.Fatal(err)
	}

	return name
}

func TestRunEndsWithTheConnection(t *testing.T) {
	for name, tt := range map[string]struct {
		end  func(*client)
		want error
	}{
		"disconnect": {func(c *client) { c.disconnect() }, nil},
		"cancel":     {func(c *client) { c.stop() }, context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			client, started, _ := blocking()

			var turnEnded atomic.Bool

			released := make(chan bool, 1)
			tracked := llm.Func(func(ctx context.Context, m []llm.Message, o ...llm.CallOption) (*llm.Result, error) {
				defer turnEnded.Store(true)
				return client.Execute(ctx, m, o...)
			})
			c := connect(t, func(ctx context.Context, cfg acp.SessionConfig) (*agent.Agent, error) {
				context.AfterFunc(ctx, func() { released <- turnEnded.Load() })
				return factory(tracked)(ctx, cfg)
			})
			id := c.open(t)

			go func() { _, _ = c.prompt(t, id, "go") }()

			<-started
			tt.end(c)

			if err := c.wait(t); !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}

			if !<-released {
				t.Fatal("the factory's context ended before the turn")
			}
		})
	}
}

func TestOnlyProtocolIsWritten(t *testing.T) {
	w := dial(t, factory(&script{}))
	w.send(t, "not json", `{"jsonrpc":"2.0","id":2,"method":"session/list","params":{}}`)

	if m := w.response(t); m.Error.Code != -32601 {
		t.Fatalf("got %+v", m)
	}

	w.in.Close()

	if err := w.out.Decode(&wireMessage{}); !errors.Is(err, io.EOF) {
		t.Fatalf("got %v, want no more output", err)
	}
}

func TestAnswerStoppedByAnError(t *testing.T) {
	c := connect(t, factory(&script{results: []llm.Result{answer("half", llm.FinishError)}}))
	c.mustPrompt(t, c.open(t), "go", sdkacp.StopReasonEndTurn)

	if log := c.log(t); !strings.Contains(log, "half") || !strings.Contains(log, "may be incomplete") {
		t.Fatalf("got:\n%s\nwant the text and a note", log)
	}
}

// Live and replayed: a command that failed is a failed call.
func TestFailedCommand(t *testing.T) {
	shell, err := bashtool.New()
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	withBash := func(a *agent.Agent) {
		if addErr := a.AddTool(shell.Tool()); addErr != nil {
			t.Error(addErr)
		}
	}
	allow := acp.WithPermissions(permission.WithDefault(permission.Allow))
	s := &script{results: []llm.Result{
		calls(bash("1", "exit 3"), bash("2", "true")), answer("done", llm.FinishStop),
	}}

	c := connect(t, factory(s, withBash), allow, acp.WithStore(dir))
	id := c.open(t)
	c.mustPrompt(t, id, "go", sdkacp.StopReasonEndTurn)

	replayed := connect(t, factory(s, withBash), allow, acp.WithStore(dir))
	if err = replayed.load(t, id, t.TempDir()); err != nil {
		t.Fatal(err)
	}

	for name, log := range map[string]string{"live": c.log(t), "replayed": replayed.log(t)} {
		if strings.Count(log, " failed ") != 1 || strings.Count(log, " completed ") != 1 {
			t.Errorf("%s: got:\n%s\nwant one failed and one completed call", name, log)
		}
	}
}
