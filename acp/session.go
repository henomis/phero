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

package acp

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	sdkacp "github.com/coder/acp-go-sdk"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/henomis/phero/v2/agent"
	"github.com/henomis/phero/v2/memory"
	"github.com/henomis/phero/v2/memory/jsonfile"
	"github.com/henomis/phero/v2/memory/simple"
	"github.com/henomis/phero/v2/tool/permission"
	"github.com/henomis/phero/v2/trace"
)

const (
	codeResourceNotFound = -32002
	codeInternalError    = -32603

	// maxMessages bounds the memory of a session, which allocates it up front.
	// shortcut: older messages are forgotten, use an unbounded store when
	// conversations without compaction get this long.
	maxMessages = 10_000

	storeMode = 0o700
)

// sessionID matches the session IDs that newSessionID makes. A client's ID
// must match it before it becomes part of a file name.
var sessionID = regexp.MustCompile(`^sess_[A-Z2-7]{26,64}$`)

func newSessionID() sdkacp.SessionId { return sdkacp.SessionId("sess_" + rand.Text()) }

// session is one conversation. connection.mu guards the fields after
// release; memory changes only while a turn or a load holds the session.
type session struct {
	id     sdkacp.SessionId
	cwd    string
	agent  *agent.Agent
	memory memory.Memory
	policy *permission.Policy
	mcp    []*mcp.ClientSession
	// release ends the factory's context.
	release context.CancelFunc

	// cancel ends the running turn and done is closed when it has ended;
	// cancel is nil when none runs.
	cancel context.CancelFunc
	done   chan struct{}
	// ending is set once the running turn is cancelled.
	ending bool
	// cancels counts the session/cancel notifications, and seen is its value
	// when the latest prompt came in.
	cancels, seen int
	// calls are the tool calls of the turn that have not ended.
	calls []openCall
}

// close stops the session's MCP servers and ends the factory's context.
func (s *session) close() {
	var wg sync.WaitGroup

	for _, server := range s.mcp {
		// The error is the server's exit status.
		wg.Go(func() { _ = server.Close() })
	}

	wg.Wait()
	s.release()
}

// closeSessions closes every session, once no work runs.
func (c *connection) closeSessions() {
	c.mu.Lock()
	defer c.mu.Unlock()

	var wg sync.WaitGroup
	for _, s := range c.sessions {
		wg.Go(s.close)
	}

	wg.Wait()
}

// NewSession implements the ACP method session/new.
func (c *connection) NewSession(
	_ context.Context, p sdkacp.NewSessionRequest,
) (sdkacp.NewSessionResponse, error) {
	var none sdkacp.NewSessionResponse

	if err := c.startWork(); err != nil {
		return none, err
	}
	defer c.work.Done()

	id := newSessionID()

	mem, err := c.server.openMemory(id)
	if err != nil {
		return none, internalError(err)
	}

	s, err := c.open(id, p.Cwd, p.McpServers, mem)
	if err != nil {
		return none, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.sessions[id] = s

	return sdkacp.NewSessionResponse{SessionId: id}, nil
}

// LoadSession implements the ACP method session/load. A session that this
// connection has open is opened again with the same memory, which stays the
// only one on its file; the old one is kept when that fails.
func (c *connection) LoadSession(
	ctx context.Context, p sdkacp.LoadSessionRequest,
) (sdkacp.LoadSessionResponse, error) {
	var none sdkacp.LoadSessionResponse

	if c.server.store == nil {
		return none, sdkacp.NewMethodNotFound(sdkacp.AgentMethodSessionLoad)
	}

	if err := c.startWork(); err != nil {
		return none, err
	}
	defer c.work.Done()

	c.loadMu.Lock()
	defer c.loadMu.Unlock()

	// The request's context does not end when the one of Run does.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(c.turnCtx, cancel)()

	mem, old, err := c.savedMemory(ctx, p.SessionId)
	if err != nil {
		return none, err
	}

	if old != nil {
		defer c.endTurn(old)
	}

	s, err := c.open(p.SessionId, p.Cwd, p.McpServers, mem)
	if err != nil {
		return none, err
	}

	history, err := mem.Retrieve(ctx, "")
	if err == nil {
		err = c.replay(ctx, s, history)
	}

	if err != nil {
		s.close()
		return none, internalError(err)
	}

	if old != nil {
		old.close()
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if old != nil {
		s.cancels, s.seen = old.cancels, old.seen
	}

	c.sessions[s.id] = s

	return none, nil
}

// savedMemory returns the memory of a saved session, and the session itself
// when it is open: no turn of it runs then until the caller calls endTurn.
func (c *connection) savedMemory(ctx context.Context, id sdkacp.SessionId) (memory.Memory, *session, error) {
	if !sessionID.MatchString(string(id)) {
		return nil, nil, errNotFound(id)
	}

	c.mu.Lock()
	_, isOpen := c.sessions[id]
	c.mu.Unlock()

	if isOpen {
		_, old, err := c.startTurn(ctx, id)
		if err != nil {
			return nil, nil, err
		}

		return old.memory, old, nil
	}

	if _, err := os.Stat(c.server.sessionFile(id)); errors.Is(err, os.ErrNotExist) {
		return nil, nil, errNotFound(id)
	}

	mem, err := c.server.openMemory(id)
	if err != nil {
		return nil, nil, internalError(fmt.Errorf("the saved session cannot be read: %w", err))
	}

	return mem, nil, nil
}

func (s *Server) sessionFile(id sdkacp.SessionId) string {
	return filepath.Join(*s.store, string(id)+".json")
}

// openMemory returns the memory of a session. It creates no file: the first
// save does.
func (s *Server) openMemory(id sdkacp.SessionId) (memory.Memory, error) {
	if s.store == nil {
		return simple.New(maxMessages, simple.WithPruneCompacted(true)), nil
	}

	return jsonfile.New(s.sessionFile(id))
}

// startWork counts work that Run waits for; the caller calls c.work.Done.
func (c *connection) startWork() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.turnCtx.Err() != nil {
		return errClosing()
	}

	c.work.Add(1)

	return nil
}

// open makes a session: its policy, its agent and its MCP servers. When it
// fails, it has closed what it opened. The caller adds it to c.sessions.
func (c *connection) open(
	id sdkacp.SessionId, cwd string, servers []sdkacp.McpServer, mem memory.Memory,
) (s *session, err error) {
	if info, statErr := os.Stat(cwd); !filepath.IsAbs(cwd) || statErr != nil || !info.IsDir() {
		return nil, sdkacp.NewInvalidParams("cwd must be the absolute path of an existing directory")
	}

	cfg := SessionConfig{Cwd: cwd}

	for _, server := range servers {
		if server.Stdio == nil {
			return nil, sdkacp.NewInvalidParams("only stdio MCP servers are supported")
		}

		cfg.MCPServers = append(cfg.MCPServers, *server.Stdio)
	}

	// The factory's context ends with the session, or with the connection
	// while the session opens.
	ctx, cancel := context.WithCancel(context.WithoutCancel(c.turnCtx))
	defer context.AfterFunc(c.turnCtx, cancel)()

	opened := &session{id: id, cwd: cwd, memory: mem, release: cancel}

	defer func() {
		if err != nil {
			opened.close()
		}
	}()

	cfg.Policy, err = permission.New(slices.Concat(c.server.permissions, []permission.Option{
		permission.WithWorkingDir(cwd),
		permission.WithAsker(func(ctx context.Context, req permission.Request) (permission.Answer, error) {
			return c.ask(ctx, opened, req)
		}),
	})...)
	if err != nil {
		return nil, internalError(err)
	}

	opened.policy = cfg.Policy

	opened.agent, err = c.server.factory(ctx, cfg)
	if err == nil && opened.agent == nil {
		err = ErrNoAgent
	}

	if err != nil {
		var reqErr *sdkacp.RequestError
		if errors.As(err, &reqErr) {
			return nil, reqErr
		}

		return nil, internalError(err)
	}

	opened.agent.SetMemory(mem)

	if err = c.connectMCP(opened, cfg.MCPServers); err != nil {
		return nil, sdkacp.NewInvalidParams(err.Error())
	}

	return opened, nil
}

// Prompt implements the ACP method session/prompt: it runs one turn.
func (c *connection) Prompt(ctx context.Context, p sdkacp.PromptRequest) (sdkacp.PromptResponse, error) {
	var none sdkacp.PromptResponse

	text, err := promptText(p.Prompt)
	if err != nil {
		return none, sdkacp.NewInvalidParams(err.Error())
	}

	turnCtx, s, err := c.startTurn(ctx, p.SessionId)
	if err != nil {
		return none, err
	}
	defer c.endTurn(s)

	reason, err := c.turn(turnCtx, s, text)
	if err != nil {
		return none, internalError(err)
	}

	return sdkacp.PromptResponse{StopReason: reason}, nil
}

// startTurn claims the session for one turn and returns the turn's context. It
// waits for a turn that was cancelled to end, and rejects the prompt when
// another turn is live.
//
// The turn's context does not derive from reqCtx, the prompt request's: the
// SDK cancels reqCtx also when another prompt of the session arrives, which
// must be rejected without disturbing this turn. So Cancel ends the turn
// itself, and a $/cancel_request for a running prompt, which looks the same
// here as another prompt, is ignored; ACP cancels turns with session/cancel.
func (c *connection) startTurn(
	reqCtx context.Context, id sdkacp.SessionId,
) (context.Context, *session, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	s := c.sessions[id]
	if s == nil {
		return nil, nil, errNotFound(id)
	}

	// The SDK can handle a session/cancel before the prompt it follows gets
	// here; it has then cancelled reqCtx. When another prompt cancelled reqCtx
	// and the session/cancel was for an earlier turn, this ends the older of
	// the two prompts as cancelled; the newer one runs.
	cancelled := s.cancels != s.seen && reqCtx.Err() != nil
	s.seen = s.cancels
	cancels := s.cancels

	for s.ending && c.turnCtx.Err() == nil {
		done := s.done

		c.mu.Unlock()

		select {
		case <-done:
		case <-c.turnCtx.Done():
		}

		c.mu.Lock()

		s = c.sessions[id] // a load may have replaced it
	}

	switch {
	case c.turnCtx.Err() != nil:
		return nil, nil, errClosing()
	case s.cancel != nil:
		return nil, nil, sdkacp.NewInvalidParams("a prompt is already running in this session")
	}

	ctx, cancel := context.WithCancel(trace.WithSession(c.turnCtx, string(id)))
	s.cancel, s.done = cancel, make(chan struct{})

	// A session/cancel that came during the wait is for this prompt too.
	if cancelled || s.cancels != cancels {
		s.ending = true

		cancel()
	}

	c.work.Add(1)

	return ctx, s, nil
}

func (c *connection) endTurn(s *session) {
	c.mu.Lock()
	defer c.mu.Unlock()

	s.cancel()
	s.cancel, s.ending = nil, false
	close(s.done)

	c.work.Done()
}

// Cancel implements the ACP notification session/cancel.
func (c *connection) Cancel(_ context.Context, p sdkacp.CancelNotification) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	s := c.sessions[p.SessionId]
	if s == nil {
		return nil
	}

	s.cancels++

	if s.cancel != nil {
		s.ending = true
		s.cancel()
	}

	return nil
}

func promptText(blocks []sdkacp.ContentBlock) (string, error) {
	parts := make([]string, 0, len(blocks))

	for _, b := range blocks {
		switch {
		case b.Text != nil:
			parts = append(parts, b.Text.Text)
		case b.ResourceLink != nil:
			parts = append(parts, fmt.Sprintf("[%s](%s)", b.ResourceLink.Name, b.ResourceLink.Uri))
		default:
			return "", errors.New("only text and resource_link prompt content is supported")
		}
	}

	text := strings.Join(parts, "\n")
	if strings.TrimSpace(text) == "" {
		// The agent would take it as a request to go on without input.
		return "", errors.New("the prompt is empty")
	}

	return text, nil
}

// internalError puts the cause in the message, which is what clients show.
func internalError(err error) error {
	return sdkacp.NewRequestError(codeInternalError, err.Error(), nil)
}

func errNotFound(id sdkacp.SessionId) error {
	return sdkacp.NewRequestError(codeResourceNotFound, "session not found", map[string]any{"sessionId": id})
}

func errClosing() error {
	return sdkacp.NewInternalError("the connection is closing")
}
