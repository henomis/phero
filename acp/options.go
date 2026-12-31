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

import "github.com/henomis/phero/v2/tool/permission"

const (
	defaultName    = "phero"
	defaultVersion = "0.1.0"
)

// Option configures a Server.
type Option func(*Server)

// WithName sets the agent name reported to the client. Default "phero".
func WithName(name string) Option {
	return func(s *Server) { s.name = name }
}

// WithVersion sets the agent version reported to the client. Default "0.1.0".
func WithVersion(version string) Option {
	return func(s *Server) { s.version = version }
}

// WithPermissions configures the permission policy of every session
// (SessionConfig.Policy), for example with permission.WithDeny or
// permission.WithDefault. The server sets the working directory and the asker
// itself, over permission.WithWorkingDir and permission.WithAsker given here.
func WithPermissions(opts ...permission.Option) Option {
	return func(s *Server) { s.permissions = append(s.permissions, opts...) }
}

// WithContextWindow sets the size of the model's context window in tokens.
// With it, the client is told after each model call how much of the window is
// in use, when the provider reports the call's token usage.
func WithContextWindow(tokens int) Option {
	return func(s *Server) { s.contextWindow = tokens }
}

// WithStore saves the sessions in dir, one file each, and lets the client load
// them again (session/load), also after a restart. New creates dir when it does
// not exist, readable by the user only, as the session files are. A session is
// saved when its first turn ends; what the user always allowed is not saved.
//
// A file keeps the whole conversation, also the messages that the agent has
// compacted and the model no longer sees, and nothing deletes the files.
//
// One connection at a time, in any process, should have a session open: two of
// them overwrite each other's turns.
func WithStore(dir string) Option {
	return func(s *Server) { s.store = &dir }
}
