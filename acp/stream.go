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
	"errors"
	"log/slog"
	"os"
	"strings"

	sdkacp "github.com/coder/acp-go-sdk"

	"github.com/henomis/phero/v2/agent"
	"github.com/henomis/phero/v2/llm"
	"github.com/henomis/phero/v2/tool/file"
)

const fileMode = 0o600 // as memory/jsonfile's

// turn runs the agent on one prompt and returns why it stopped.
func (c *connection) turn(ctx context.Context, s *session, text string) (sdkacp.StopReason, error) {
	restore, err := c.backup(ctx, s)
	if err != nil {
		return "", err
	}

	result, err := c.stream(ctx, s, text)

	reason, err := stopReason(ctx, result, err)
	if reason != sdkacp.StopReasonRefusal {
		return reason, err
	}

	// ACP leaves a refused prompt and what followed it out of the next one.
	return reason, restore()
}

// backup returns the function that puts the session's memory back as it is now.
func (c *connection) backup(ctx context.Context, s *session) (restore func() error, err error) {
	if c.server.store == nil {
		history, retrieveErr := s.memory.Retrieve(ctx, "")

		return func() error {
			return errors.Join(s.memory.Clear(ctx), s.memory.Save(ctx, history))
		}, retrieveErr
	}

	// The file is put back in one step, with its snapshot: clearing and saving
	// would lose the conversation if the process died in between.
	path := c.server.sessionFile(s.id)

	saved, err := os.ReadFile(path) //nolint:gosec // the server's own session file
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	existed := err == nil

	return func() error {
		if existed {
			if writeErr := file.WriteFileAtomic(path, saved, fileMode); writeErr != nil {
				return writeErr
			}
		} else if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return removeErr
		}

		mem, openErr := c.server.openMemory(s.id)
		if openErr != nil {
			return openErr
		}

		s.memory = mem
		s.agent.SetMemory(mem)

		return nil
	}, nil
}

const incompleteNote = "\n\n[This answer may be incomplete: the model stopped with an error or an unknown reason.]"

func stopReason(ctx context.Context, result *agent.Result, err error) (sdkacp.StopReason, error) {
	switch {
	case ctx.Err() != nil:
		return sdkacp.StopReasonCancelled, nil
	case errors.Is(err, agent.ErrStopRun):
		return sdkacp.StopReasonEndTurn, nil
	case errors.Is(err, agent.ErrMaxIterationsReached):
		return sdkacp.StopReasonMaxTurnRequests, nil
	case errors.Is(err, llm.ErrGuardrailBlocked):
		return sdkacp.StopReasonRefusal, nil
	case err != nil:
		return "", err
	case result.FinishReason == llm.FinishContentFilter:
		return sdkacp.StopReasonRefusal, nil
	case result.FinishReason == llm.FinishLength:
		return sdkacp.StopReasonMaxTokens, nil
	}

	return sdkacp.StopReasonEndTurn, nil
}

// stream runs the agent and sends its events to the client.
func (c *connection) stream(ctx context.Context, s *session, text string) (*agent.Result, error) {
	defer c.closeCalls(ctx, s)

	var result *agent.Result

	for ev, err := range s.agent.RunStream(ctx, llm.Text(text)) {
		if err != nil {
			return ev.Result, err
		}

		switch ev.Type {
		case agent.EventTextDelta:
			c.update(ctx, s, sdkacp.UpdateAgentMessageText(ev.TextDelta))
		case agent.EventReasoningDelta:
			c.update(ctx, s, sdkacp.UpdateAgentThoughtText(ev.ReasoningDelta))
		case agent.EventToolCall:
			c.startCall(ctx, s, openCall{providerID: ev.ToolCallID, tool: ev.ToolName, args: ev.ToolArgs})
		case agent.EventToolResult:
			c.endCall(ctx, s, ev)
		case agent.EventUsage:
			c.sendUsage(ctx, s, ev.Usage)
		case agent.EventCompactionStart:
			c.update(ctx, s, sdkacp.UpdateAgentThoughtText("\nCompacting the conversation.\n"))
		case agent.EventDone:
			result = ev.Result
		case agent.EventCompactionEnd:
		}
	}

	// The client cannot run handoff targets: without text, name them.
	if len(result.Handoffs) > 0 && strings.TrimSpace(result.TextContent()) == "" {
		c.update(ctx, s, sdkacp.UpdateAgentMessageText(result.ReplyText()))
	}

	// Not a failed turn: a provider's unknown stop reason is a FinishError too.
	if result.FinishReason == llm.FinishError {
		c.update(ctx, s, sdkacp.UpdateAgentMessageText(incompleteNote))
	}

	return result, nil
}

// sendUsage tells the client how full the context window is: the call's whole
// prompt, cached or not, and its answer, which is part of the next prompt.
func (c *connection) sendUsage(ctx context.Context, s *session, u *llm.Usage) {
	if c.server.contextWindow <= 0 {
		return // ACP requires the size
	}

	c.update(ctx, s, sdkacp.SessionUpdate{UsageUpdate: &sdkacp.SessionUsageUpdate{
		Used: int64(u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens + u.OutputTokens),
		Size: int64(c.server.contextWindow),
	}})
}

// update sends a session update, also in a cancelled turn, whose last updates
// must still reach the client.
func (c *connection) update(ctx context.Context, s *session, u sdkacp.SessionUpdate) {
	ctx = context.WithoutCancel(ctx)

	if err := c.conn.SessionUpdate(ctx, sdkacp.SessionNotification{SessionId: s.id, Update: u}); err != nil {
		slog.ErrorContext(ctx, "acp: session update", "session", s.id, "err", err)
	}
}
