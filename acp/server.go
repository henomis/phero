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
	"io"
	"os"
	"sync"

	sdkacp "github.com/coder/acp-go-sdk"

	"github.com/henomis/phero/v2/agent"
	"github.com/henomis/phero/v2/tool/permission"
)

// SessionConfig is what the client asked for when it opened a session.
type SessionConfig struct {
	// Cwd is the session's working directory: the absolute path of an
	// existing directory.
	Cwd string
	// Policy asks the client's user before a tool call runs, unless a rule
	// decides it. It applies only to the tools it is installed on, with
	// Policy.Apply; the factory can add allow rules with Policy.Allow, and
	// WithPermissions sets the other rules. What the user allows for good is
	// allowed until the session ends.
	Policy *permission.Policy
	// MCPServers are the stdio MCP servers the client configured. They are for
	// information: the server itself starts them after the factory returned,
	// in Cwd, and adds their tools to the agent under Policy, so the factory
	// must not. Their tools are named mcp_<server>__<tool>.
	MCPServers []sdkacp.McpServerStdio
}

// Factory builds the agent of a new or loaded session. It must return a new
// agent on every call: the server replaces the agent's memory, including one
// that the factory set, with the memory of the session.
//
// ctx outlives the call. It ends with the session, after its running turn: when
// Run returns, when the client loads the session again, or when opening the
// session fails after the factory returned. So a factory can release what it
// opened for the agent with context.AfterFunc. Run does not wait for those
// functions.
//
// An error is reported to the client as it is when it is a RequestError of
// github.com/coder/acp-go-sdk, and as an internal error otherwise.
type Factory func(ctx context.Context, cfg SessionConfig) (*agent.Agent, error)

// Server serves agents over the Agent Client Protocol. It holds no state of
// its connections, so Run can be called more than once, also concurrently.
type Server struct {
	factory       Factory
	name          string
	version       string
	permissions   []permission.Option
	contextWindow int
	store         *string // the directory of the session files; nil for none
}

// New creates a Server that gets the agent of each session from factory. It
// returns the error of permission.New for invalid options in WithPermissions,
// and an error when the directory of WithStore cannot be created.
func New(factory Factory, opts ...Option) (*Server, error) {
	if factory == nil {
		return nil, ErrFactoryRequired
	}

	s := &Server{factory: factory, name: defaultName, version: defaultVersion}
	for _, opt := range opts {
		opt(s)
	}

	if _, err := permission.New(s.permissions...); err != nil {
		return nil, err
	}

	if s.store != nil {
		if err := os.MkdirAll(*s.store, storeMode); err != nil {
			return nil, err
		}
	}

	return s, nil
}

// Run serves one client, reading its messages from r and writing to w, usually
// os.Stdin and os.Stdout. It blocks until the client disconnects (r ends) and
// then returns nil, or until ctx is cancelled and then returns ctx.Err().
// Either way it first cancels the running turns and waits for them, so a tool
// that ignores its context delays it, and so does a write to w that blocks
// because the client does not read: close w to end it.
//
// Run does not close r or w. After ctx is cancelled, a read of r can still be
// in progress: close r to end it, unless the process exits anyway. The
// response to a prompt that was running can be written after Run returned.
func (s *Server) Run(ctx context.Context, r io.Reader, w io.Writer) error {
	turnCtx, cancelTurns := context.WithCancel(ctx)
	defer cancelTurns()

	c := &connection{server: s, turnCtx: turnCtx, sessions: map[sdkacp.SessionId]*session{}}

	ready := make(chan struct{})
	c.conn = sdkacp.NewAgentSideConnection(c, w, &gatedReader{Reader: r, ready: ready})
	close(ready)

	select {
	case <-c.conn.Done():
	case <-ctx.Done():
	}

	// Under the lock, so no work starts after the wait below.
	c.mu.Lock()
	cancelTurns()
	c.mu.Unlock()

	c.work.Wait()
	c.closeSessions()

	return ctx.Err()
}

// gatedReader holds back reads until ready is closed. The SDK handles messages
// before NewAgentSideConnection has returned, and even before it has set up
// the connection that its own handlers use.
type gatedReader struct {
	io.Reader

	ready <-chan struct{}
}

func (g *gatedReader) Read(p []byte) (int, error) {
	<-g.ready

	return g.Reader.Read(p)
}

// connection implements the SDK's Agent for one client.
type connection struct {
	server *Server
	conn   *sdkacp.AgentSideConnection

	turnCtx context.Context //nolint:containedctx // the connection's lifetime, which outlives each request

	work   sync.WaitGroup // running turns, and sessions being opened
	loadMu sync.Mutex     // held for a whole session/load, so no file is opened twice

	mu       sync.Mutex // guards sessions and the state of each session
	sessions map[sdkacp.SessionId]*session
}

var (
	_ sdkacp.Agent       = (*connection)(nil)
	_ sdkacp.AgentLoader = (*connection)(nil)
)

// Initialize implements the ACP method initialize.
func (c *connection) Initialize(context.Context, sdkacp.InitializeRequest) (sdkacp.InitializeResponse, error) {
	return sdkacp.InitializeResponse{
		ProtocolVersion: sdkacp.ProtocolVersionNumber,
		AgentInfo:       &sdkacp.Implementation{Name: c.server.name, Version: c.server.version},
		AuthMethods:     []sdkacp.AuthMethod{},
		// No McpCapabilities: only stdio servers, which ACP takes for granted.
		AgentCapabilities: sdkacp.AgentCapabilities{LoadSession: c.server.store != nil},
	}, nil
}

// Authenticate has nothing to do: Initialize offers no authentication method.
func (c *connection) Authenticate(
	context.Context, sdkacp.AuthenticateRequest,
) (sdkacp.AuthenticateResponse, error) {
	return sdkacp.AuthenticateResponse{}, nil
}

// The methods below are optional in ACP, and Initialize does not offer them.

func (c *connection) Logout(context.Context, sdkacp.LogoutRequest) (sdkacp.LogoutResponse, error) {
	return sdkacp.LogoutResponse{}, sdkacp.NewMethodNotFound(sdkacp.AgentMethodLogout)
}

func (c *connection) CloseSession(
	context.Context, sdkacp.CloseSessionRequest,
) (sdkacp.CloseSessionResponse, error) {
	return sdkacp.CloseSessionResponse{}, sdkacp.NewMethodNotFound(sdkacp.AgentMethodSessionClose)
}

func (c *connection) DeleteSession(
	context.Context, sdkacp.DeleteSessionRequest,
) (sdkacp.DeleteSessionResponse, error) {
	return sdkacp.DeleteSessionResponse{}, sdkacp.NewMethodNotFound(sdkacp.AgentMethodSessionDelete)
}

func (c *connection) ListSessions(
	context.Context, sdkacp.ListSessionsRequest,
) (sdkacp.ListSessionsResponse, error) {
	return sdkacp.ListSessionsResponse{}, sdkacp.NewMethodNotFound(sdkacp.AgentMethodSessionList)
}

func (c *connection) ResumeSession(
	context.Context, sdkacp.ResumeSessionRequest,
) (sdkacp.ResumeSessionResponse, error) {
	return sdkacp.ResumeSessionResponse{}, sdkacp.NewMethodNotFound(sdkacp.AgentMethodSessionResume)
}

func (c *connection) SetSessionConfigOption(
	context.Context, sdkacp.SetSessionConfigOptionRequest,
) (sdkacp.SetSessionConfigOptionResponse, error) {
	return sdkacp.SetSessionConfigOptionResponse{},
		sdkacp.NewMethodNotFound(sdkacp.AgentMethodSessionSetConfigOption)
}

func (c *connection) SetSessionMode(
	context.Context, sdkacp.SetSessionModeRequest,
) (sdkacp.SetSessionModeResponse, error) {
	return sdkacp.SetSessionModeResponse{}, sdkacp.NewMethodNotFound(sdkacp.AgentMethodSessionSetMode)
}
