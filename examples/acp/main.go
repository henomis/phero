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

// Command acp is a small coding agent for editors: it speaks the Agent Client
// Protocol on stdin and stdout, and asks the editor's user before it changes a
// file or runs a command.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/henomis/phero/v2/acp"
	"github.com/henomis/phero/v2/agent"
	"github.com/henomis/phero/v2/llm"
	"github.com/henomis/phero/v2/llm/openai"
	"github.com/henomis/phero/v2/tool/bash"
	"github.com/henomis/phero/v2/tool/file"
	"github.com/henomis/phero/v2/tool/permission"
)

const systemPrompt = `You are a coding agent working in the directory %s.
Read code before you change it, make small focused edits, and run the tests after a change.
When you are done, say briefly what you changed.`

// maxIterations is enough for a long coding task, and still ends a loop.
const maxIterations = 200

func main() {
	contextSize := flag.Int("context", 100_000, "model context window, in tokens")

	flag.Parse()

	// Stdout carries the protocol: everything else goes to stderr.
	if err := run(*contextSize); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(contextSize int) error {
	cache, err := os.UserCacheDir()
	if err != nil {
		return err
	}

	client, info := buildLLMFromEnv()
	f := &factory{client: client, contextSize: contextSize}

	srv, err := acp.New(f.newAgent,
		acp.WithName("phero-acp"),
		acp.WithContextWindow(contextSize),
		acp.WithStore(filepath.Join(cache, "phero-acp", "sessions")),
		// These only read, inside the session's directory, or handle a command
		// that was allowed before. Every other call is asked.
		acp.WithPermissions(permission.WithAllow("read", "glob", "grep", "bash_output", "kill_shell")),
	)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// A second signal ends the program at once, if the clean stop hangs.
	context.AfterFunc(ctx, stop)

	// Without this, a write after the client died would kill the program
	// before it closes the shells.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)

	slog.Info("serving ACP on stdin and stdout", "llm", info)

	err = srv.Run(ctx, os.Stdin, os.Stdout)

	f.shells.Wait()

	if errors.Is(err, context.Canceled) {
		return nil // Ctrl-C
	}

	return err
}

// factory makes the agent of each session.
type factory struct {
	client      llm.LLM
	contextSize int
	shells      sync.WaitGroup // the bash tools still to close
}

func (f *factory) newAgent(ctx context.Context, cfg acp.SessionConfig) (*agent.Agent, error) {
	shell, err := bash.New(
		bash.WithWorkingDirectory(cfg.Cwd),
		// Keep secrets such as OPENAI_API_KEY out of the commands' environment.
		bash.WithEnvAllowlist(bash.DefaultEnvAllowlist()...),
	)
	if err != nil {
		return nil, err
	}

	// Kill the background commands when the session ends.
	f.shells.Add(1)
	context.AfterFunc(ctx, func() {
		defer f.shells.Done()

		if closeErr := shell.Close(); closeErr != nil {
			slog.Error("closing the shell", "err", closeErr)
		}
	})

	tools, err := fileTools(cfg.Cwd)
	if err != nil {
		return nil, err
	}

	tools = append(tools, shell.Tool(), shell.OutputTool(), shell.KillTool())
	cfg.Policy.Apply(tools...)

	a, err := agent.New(f.client, "coder", fmt.Sprintf(systemPrompt, cfg.Cwd))
	if err != nil {
		return nil, err
	}

	for _, t := range tools {
		if err = a.AddTool(t); err != nil {
			return nil, err
		}
	}

	a.SetMaxIterations(maxIterations)
	a.SetCheckpoint(true) // save after every tool round, not only at the end of a turn
	a.SetCompaction(agent.NewSummaryCompactor(f.client), f.contextSize*8/10)

	return a, nil
}

func fileTools(dir string) ([]*llm.Tool, error) {
	// The tracker makes edit and write refuse a file the model has not read, or
	// that changed since, for example in the editor.
	opts := []file.Option{file.WithWorkingDirectory(dir), file.WithReadTracker(file.NewReadTracker())}

	read, readErr := file.NewReadTool(opts...)
	write, writeErr := file.NewWriteTool(opts...)
	edit, editErr := file.NewEditTool(opts...)
	glob, globErr := file.NewGlobTool(opts...)
	grep, grepErr := file.NewGrepTool(opts...)

	if err := errors.Join(readErr, writeErr, editErr, globErr, grepErr); err != nil {
		return nil, err
	}

	return []*llm.Tool{read.Tool(), write.Tool(), edit.Tool(), glob.Tool(), grep.Tool()}, nil
}

func buildLLMFromEnv() (llm.LLM, string) {
	apiKey := strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	baseURL := strings.TrimSpace(os.Getenv("OPENAI_BASE_URL"))
	model := strings.TrimSpace(os.Getenv("OPENAI_MODEL"))

	// If no key and no base URL are set, assume a local OpenAI-compatible server (e.g. Ollama).
	if apiKey == "" && baseURL == "" {
		baseURL = openai.OllamaBaseURL
	}

	if model == "" {
		if baseURL == openai.OllamaBaseURL && apiKey == "" {
			model = "gpt-oss:20b-cloud"
		} else {
			model = openai.DefaultModel
		}
	}

	opts := []openai.Option{openai.WithModel(model)}
	if baseURL != "" {
		opts = append(opts, openai.WithBaseURL(baseURL))
	}

	client := openai.New(apiKey, opts...)

	info := fmt.Sprintf("model=%s base_url=%s", model, baseURL)
	if baseURL == "" {
		info = fmt.Sprintf("model=%s", model)
	}

	return client, info
}
