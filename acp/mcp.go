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
	"fmt"
	"os"
	"time"

	sdkacp "github.com/coder/acp-go-sdk"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/henomis/phero/v2/llm"
	"github.com/henomis/phero/v2/mcp"
)

const (
	mcpConnectTimeout = 30 * time.Second
	// mcpStopTimeout is how long a server has to exit after its stdin closed,
	// and again after SIGTERM.
	mcpStopTimeout = 2 * time.Second
	// maxServerName leaves room for the tool's name in the 64 characters that
	// providers accept.
	maxServerName = 24
	// maxMCPOutput caps the text of one tool result, as the bash and file tools
	// do: a longer one would fill the context window for the rest of the session.
	maxMCPOutput = 30000
)

// connectMCP starts the client's MCP servers and adds their tools to the
// session's agent. The caller closes the session when it fails.
func (c *connection) connectMCP(s *session, servers []sdkacp.McpServerStdio) error {
	taken := map[string]bool{}

	for _, server := range servers {
		if err := c.connectServer(s, server, toolPrefix(server.Name, taken)); err != nil {
			return fmt.Errorf("MCP server %q: %w", server.Name, err)
		}
	}

	return nil
}

func (c *connection) connectServer(s *session, server sdkacp.McpServerStdio, prefix string) error {
	ctx, cancel := context.WithTimeout(c.turnCtx, mcpConnectTimeout)
	defer cancel()

	env := make(map[string]string, len(server.Env))
	for _, e := range server.Env {
		env[e.Name] = e.Value
	}

	transport := mcp.StdioTransport(server.Command, server.Args, env)
	transport.Command.Dir = s.cwd
	transport.Command.Stderr = os.Stderr
	transport.TerminateDuration = mcpStopTimeout

	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: c.server.name, Version: c.server.version}, nil)

	conn, err := client.Connect(ctx, transport, nil)
	if err != nil {
		// The SDK leaves the process running on a protocol version it does not know.
		if transport.Command.Process != nil {
			_ = transport.Command.Process.Kill()
		}

		return err
	}

	s.mcp = append(s.mcp, conn)

	tools, err := mcp.New(conn, mcp.WithToolPrefix(prefix), mcp.WithMaxOutputChars(maxMCPOutput)).AsTools(ctx, nil)
	if err != nil {
		return err
	}

	s.policy.Apply(tools...)

	for _, tool := range tools {
		if err = s.agent.AddTool(tool); err != nil {
			return err
		}
	}

	return nil
}

// toolPrefix returns the prefix of a server's tools and adds it to taken. It
// starts with "mcp_", so no tool gets the name of a built-in one, by which the
// policy and the client's view know what a call does: a server "web" with a
// tool "fetch" must not make a web_fetch.
func toolPrefix(server string, taken map[string]bool) string {
	name := llm.SanitizeToolName(server)
	name = "mcp_" + name[:min(len(name), maxServerName)]

	prefix := name + "__"
	for n := 2; taken[prefix]; n++ {
		prefix = fmt.Sprintf("%s_%d__", name, n)
	}

	taken[prefix] = true

	return prefix
}
