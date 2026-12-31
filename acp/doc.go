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

// Package acp serves phero agents over the Agent Client Protocol (ACP), so
// editors and other ACP clients can drive them, usually over the process's
// stdin and stdout.
//
// A [Server] calls its [Factory] once per ACP session, because every session
// has its own working directory. Each prompt of a session is one run of that
// session's agent: text, reasoning and tool calls are streamed to the client
// while the run goes on, and the turns of a session share a conversation. The
// server keeps it in memory until the connection ends, or saves it to a file
// with [WithStore].
//
// Quick start:
//
//	srv, _ := acp.New(func(ctx context.Context, cfg acp.SessionConfig) (*agent.Agent, error) {
//		return agent.New(llmClient, "coder", "You are a coding agent. You work in "+cfg.Cwd)
//	})
//	err := srv.Run(ctx, os.Stdin, os.Stdout) // serves until the client disconnects
//
// When serving on stdout, nothing else may write to it: it carries the
// protocol. The server logs to slog.Default(), which writes to stderr unless
// the program changed it.
//
// Prompts can hold text and resource links; a link is given to the model as
// its name and URI. Images, audio and embedded resources are rejected with an
// error, and a session runs one prompt at a time.
//
// # Saved sessions
//
// With [WithStore] the client can load a session again. The server then opens
// it as a new one, with a new agent from the factory, sends the client the
// conversation, and goes on from there. When the agent compacted the
// conversation, the client gets what the model sees: the summary, as a thought,
// and the messages after it. The answers to permission questions are not saved.
//
// # MCP servers
//
// The server starts the stdio MCP servers that the client configures for a
// session, in the session's directory and with a minimal environment (see
// mcp.StdioTransport), and stops them with the session. Their tools are added
// to the agent as mcp_<server>__<tool>, under the session's policy, so a rule
// such as mcp_github__* covers a server. The text of a result is cut at 30,000
// bytes. Their stderr is the process's. Other transports are rejected.
//
// # Tools and permissions
//
// The agent's tools run in this process, with its rights, and not through the
// client's file system and terminal methods. The client's user is asked before
// a call runs only for the tools that the session's policy is installed on, so
// a factory should apply it to every tool that can do harm:
//
//	func(ctx context.Context, cfg acp.SessionConfig) (*agent.Agent, error) {
//		write, err := file.NewWriteTool(file.WithWorkingDirectory(cfg.Cwd))
//		...
//		cfg.Policy.Apply(write.Tool(), shell.Tool())
//		a, err := agent.New(llmClient, "coder", "You are a coding agent. You work in "+cfg.Cwd)
//		...
//	}
//
// The policy asks about every call that no rule decides. [WithPermissions] sets
// deny, ask and allow rules, and the default; the factory can add allow rules
// with cfg.Policy.Allow. See the tool/permission package for the rules and
// their limits: they are no sandbox. An answer of "always" holds until the
// session ends, and is not saved with it.
//
// The client is shown the kind, the files and, for the built-in write, edit
// and multi_edit tools, the diff of a call before it runs. This goes by the
// built-in tools' names, and for other tools by an argument named file_path or
// path.
package acp
