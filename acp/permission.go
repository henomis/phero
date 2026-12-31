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
	"fmt"
	"strings"

	sdkacp "github.com/coder/acp-go-sdk"

	"github.com/henomis/phero/v2/tool/permission"
)

const (
	optionOnce   sdkacp.PermissionOptionId = "allow_once"
	optionAlways sdkacp.PermissionOptionId = "allow_always"
	optionReject sdkacp.PermissionOptionId = "reject_once"
)

var errNoAnswer = errors.New("the user did not answer the permission request")

// ask is the Asker of the session's policy: it asks the client's user. It runs
// on the goroutine of the tool call.
func (c *connection) ask(ctx context.Context, s *session, req permission.Request) (permission.Answer, error) {
	// The policy asks one question at a time: this one may have waited for
	// another while the turn was cancelled.
	if ctx.Err() != nil {
		return permission.Reject, ctx.Err()
	}

	id, known := c.findCall(s, req)
	if !known {
		// A sub-agent's call: the agent reports only its own calls.
		id = c.startCall(ctx, s, openCall{nested: true, tool: req.Tool, args: req.Arguments})
	}

	// Described again, as an earlier call of the round may have changed the file.
	info := describe(s.cwd, req.Tool, req.Arguments, true)

	answer, err := c.requestPermission(ctx, sdkacp.RequestPermissionRequest{
		SessionId: s.id,
		ToolCall:  info.permissionUpdate(id, req),
		Options:   permissionOptions(req),
	})

	// The client may have sent session/cancel just before its answer.
	if ctx.Err() != nil {
		answer, err = permission.Reject, ctx.Err()
	}

	switch {
	case err == nil && answer != permission.Reject:
		c.update(ctx, s, sdkacp.UpdateToolCall(id, sdkacp.WithUpdateStatus(sdkacp.ToolCallStatusInProgress)))
	case !known:
		c.dropCall(s, id)
		c.update(ctx, s, sdkacp.UpdateToolCall(id, sdkacp.WithUpdateStatus(sdkacp.ToolCallStatusFailed)))
	}

	return answer, err
}

func (c *connection) requestPermission(
	ctx context.Context, req sdkacp.RequestPermissionRequest,
) (permission.Answer, error) {
	resp, err := c.conn.RequestPermission(ctx, req)
	if err != nil {
		return permission.Reject, fmt.Errorf("asking the user failed: %w", err)
	}

	if resp.Outcome.Selected == nil {
		return permission.Reject, errNoAnswer
	}

	// Only an option that was offered counts.
	for _, o := range req.Options {
		if o.OptionId != resp.Outcome.Selected.OptionId {
			continue
		}

		switch o.OptionId {
		case optionOnce:
			return permission.AllowOnce, nil
		case optionAlways:
			return permission.AllowAlways, nil
		}
	}

	return permission.Reject, nil
}

func permissionOptions(req permission.Request) []sdkacp.PermissionOption {
	options := []sdkacp.PermissionOption{
		{OptionId: optionOnce, Name: "Allow once", Kind: sdkacp.PermissionOptionKindAllowOnce},
	}

	// Without subjects, "always" would allow this call only.
	if len(req.Subjects) > 0 {
		options = append(options, sdkacp.PermissionOption{
			OptionId: optionAlways,
			Name:     "Always allow in this session: " + alwaysAllowed(req),
			Kind:     sdkacp.PermissionOptionKindAllowAlways,
		})
	}

	return append(options, sdkacp.PermissionOption{
		OptionId: optionReject, Name: "Reject", Kind: sdkacp.PermissionOptionKindRejectOnce,
	})
}

// alwaysAllowed names, in full, what an "always" answer allows, in the form of
// permission rules.
func alwaysAllowed(req permission.Request) string {
	names := make([]string, 0, len(req.Subjects))

	for _, subject := range req.Subjects {
		if subject == "" { // the tool's calls have no subject
			names = append(names, "every "+req.Tool+" call")
			continue
		}

		names = append(names, req.Tool+"("+printable(subject, "")+")")
	}

	return strings.Join(names, ", ")
}
