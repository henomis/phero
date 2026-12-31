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
	"slices"
	"strings"

	sdkacp "github.com/coder/acp-go-sdk"

	"github.com/henomis/phero/v2/llm"
	"github.com/henomis/phero/v2/memory"
)

// replay sends the messages of a loaded session to the client.
func (c *connection) replay(ctx context.Context, s *session, history []llm.Message) error {
	for i, msg := range history {
		if err := ctx.Err(); err != nil {
			return err
		}

		for _, part := range msg.Parts {
			c.replayPart(ctx, s, msg.Role, part)
		}

		if len(msg.ToolCalls) == 0 {
			continue
		}

		// The results follow the message that made the calls.
		end := i + 1
		for end < len(history) && history[end].Role == llm.RoleTool {
			end++
		}

		c.replayCalls(ctx, s, msg.ToolCalls, history[i+1:end])
	}

	return ctx.Err()
}

func (c *connection) replayPart(ctx context.Context, s *session, role string, part llm.ContentPart) {
	if strings.TrimSpace(part.Text) == "" {
		return
	}

	switch {
	case part.Type == llm.ContentTypeReasoning,
		role == llm.RoleUser && strings.HasPrefix(part.Text, memory.SummarySystemMessagePrefix):
		c.update(ctx, s, sdkacp.UpdateAgentThoughtText(part.Text))
	case part.Type != llm.ContentTypeText:
	case role == llm.RoleUser:
		c.update(ctx, s, sdkacp.UpdateUserMessageText(part.Text))
	case role == llm.RoleAssistant:
		c.update(ctx, s, sdkacp.UpdateAgentMessageText(part.Text))
	}
}

// replayCalls sends each call with its result, as one update.
func (c *connection) replayCalls(ctx context.Context, s *session, calls []llm.ToolCall, results []llm.Message) {
	results = slices.Clone(results) // the caller's history stays as it is

	for _, tc := range calls {
		call := openCall{
			id: sdkacp.ToolCallId("call_" + rand.Text()), tool: tc.Function.Name, args: tc.Function.Arguments,
		}
		info := describe(s.cwd, call.tool, call.args, false)
		status, result := sdkacp.ToolCallStatusFailed, "The result of this call was not saved."

		if i := slices.IndexFunc(results, func(r llm.Message) bool { return r.ToolCallID == tc.ID }); i >= 0 {
			result = results[i].TextContent()
			if !results[i].ToolError && !commandFailed(tc.Function.Name, result) {
				status = sdkacp.ToolCallStatusCompleted
			}

			results = slices.Delete(results, i, i+1)
		}

		// As in the live turn, a change that worked keeps showing the change.
		if status == sdkacp.ToolCallStatusFailed || info.kind != sdkacp.ToolKindEdit || info.content == nil {
			info.content = fenced(result)
		}

		c.update(ctx, s, info.startUpdate(call, status))
	}
}
