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
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	sdkacp "github.com/coder/acp-go-sdk"

	"github.com/henomis/phero/v2/agent"
	"github.com/henomis/phero/v2/internal/textcut"
	"github.com/henomis/phero/v2/tool/bash"
	"github.com/henomis/phero/v2/tool/file"
	"github.com/henomis/phero/v2/tool/permission"
)

const (
	maxTitle   = 120     // bytes
	maxOldText = 1 << 20 // bytes of an existing file shown in a diff

	minFence = 3

	toolBash      = "bash"
	toolWrite     = "write"
	toolEdit      = "edit"
	toolMultiEdit = "multi_edit"
)

// openCall is a tool call that has not ended.
type openCall struct {
	providerID, tool, args string
	id                     sdkacp.ToolCallId
	// nested marks a sub-agent's call, known only from its permission request.
	nested bool
	// diff reports whether the client was shown the call's diff.
	diff bool
}

// startCall announces a tool call to the client and returns its ACP ID.
func (c *connection) startCall(ctx context.Context, s *session, call openCall) sdkacp.ToolCallId {
	// ACP wants IDs unique in the session, and some providers repeat theirs or
	// send none.
	call.id = sdkacp.ToolCallId("call_" + rand.Text())
	decision, _ := s.policy.DecideContext(ctx, call.tool, call.args)

	info := describe(s.cwd, call.tool, call.args, true)
	if decision == permission.Deny {
		// It will not run: do not show what the file holds.
		info.content, info.diff = nil, false
	}

	call.diff = info.diff

	c.mu.Lock()

	s.calls = append(s.calls, call)

	c.mu.Unlock()

	c.update(ctx, s, info.startUpdate(call, sdkacp.ToolCallStatusPending))

	// A call that needs a question goes on when it is answered (see ask). One
	// that turns out to need none, because the policy is not installed on its
	// tool, or a rule for the run or an answer to a parallel call allowed it,
	// stays pending until its result.
	if decision != permission.Ask && !call.nested {
		c.update(ctx, s, sdkacp.UpdateToolCall(call.id, sdkacp.WithUpdateStatus(sdkacp.ToolCallStatusInProgress)))
	}

	return call.id
}

// findCall returns the ACP ID of the agent's call that req is about, and false
// when it is a sub-agent's.
func (c *connection) findCall(s *session, req permission.Request) (sdkacp.ToolCallId, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, o := range s.calls {
		if !o.nested && o.providerID == req.CallID && o.tool == req.Tool && o.args == req.Arguments {
			return o.id, true
		}
	}

	return "", false
}

func (c *connection) dropCall(s *session, id sdkacp.ToolCallId) {
	c.mu.Lock()
	defer c.mu.Unlock()

	s.calls = slices.DeleteFunc(s.calls, func(o openCall) bool { return o.id == id })
}

// endCall reports the result of one of the agent's calls.
func (c *connection) endCall(ctx context.Context, s *session, ev agent.Event) {
	c.mu.Lock()

	// shortcut: parallel calls of one tool to which the provider gave the same
	// ID, or none, can get each other's result, match on more than the ID and
	// the name when agent.Event tells such calls apart.
	i := slices.IndexFunc(s.calls, func(o openCall) bool {
		return !o.nested && o.providerID == ev.ToolCallID && o.tool == ev.ToolName
	})
	if i < 0 {
		c.mu.Unlock()
		return
	}

	call := s.calls[i]
	s.calls = slices.Delete(s.calls, i, i+1)

	c.mu.Unlock()

	status := sdkacp.ToolCallStatusCompleted
	if ev.ToolError || commandFailed(ev.ToolName, ev.ToolResult) {
		status = sdkacp.ToolCallStatusFailed
	}

	opts := []sdkacp.ToolCallUpdateOpt{sdkacp.WithUpdateStatus(status)}

	// Content that is not sent stays as it is: the diff of a call that worked.
	if ev.ToolError || !call.diff {
		opts = append(opts, sdkacp.WithUpdateContent(fenced(ev.ToolResult)))
	}

	c.update(ctx, s, sdkacp.UpdateToolCall(call.id, opts...))
}

// commandFailed reports whether result is that of a bash command that failed.
// For the agent such a call worked: the tool ran the command.
func commandFailed(tool, result string) bool {
	var out bash.Output

	return tool == toolBash && json.Unmarshal([]byte(result), &out) == nil && (out.ExitCode != 0 || out.TimedOut)
}

// closeCalls ends the calls still open at the end of a turn. Those are
// sub-agents' calls: the agent emits a result for every call of its own, also
// in a cancelled run.
func (c *connection) closeCalls(ctx context.Context, s *session) {
	c.mu.Lock()
	calls := s.calls
	s.calls = nil
	c.mu.Unlock()

	status := sdkacp.ToolCallStatusCompleted
	if ctx.Err() != nil {
		status = sdkacp.ToolCallStatusFailed
	}

	for _, call := range calls {
		c.update(ctx, s, sdkacp.UpdateToolCall(call.id, sdkacp.WithUpdateStatus(status)))
	}
}

// callInfo is what the client's user sees of a tool call.
type callInfo struct {
	title     string
	kind      sdkacp.ToolKind
	locations []sdkacp.ToolCallLocation
	content   []sdkacp.ToolCallContent
	diff      bool // content holds a diff
}

// startUpdate announces the call. It does not use sdkacp.WithStartLocations,
// which adds a path to the raw input.
func (i callInfo) startUpdate(call openCall, status sdkacp.ToolCallStatus) sdkacp.SessionUpdate {
	return sdkacp.SessionUpdate{ToolCall: &sdkacp.SessionUpdateToolCall{
		ToolCallId: call.id,
		Title:      i.title,
		Name:       &call.tool,
		Kind:       i.kind,
		Status:     status,
		RawInput:   rawInput(call.args),
		Locations:  i.locations,
		Content:    i.content,
	}}
}

func (i callInfo) permissionUpdate(id sdkacp.ToolCallId, req permission.Request) sdkacp.ToolCallUpdate {
	u := sdkacp.ToolCallUpdate{
		ToolCallId: id,
		Title:      sdkacp.PatchSet(i.title),
		Name:       sdkacp.PatchSet(req.Tool),
		Kind:       sdkacp.PatchSet(i.kind),
		Status:     sdkacp.PatchSet(sdkacp.ToolCallStatusPending),
	}
	if raw := rawInput(req.Arguments); raw != nil {
		u.RawInput = sdkacp.PatchSet(raw)
	}

	if len(i.locations) > 0 {
		u.Locations = sdkacp.PatchSet(i.locations)
	}

	if len(i.content) > 0 {
		u.Content = sdkacp.PatchSet(i.content)
	}

	return u
}

// callArgs are the arguments of the built-in tools that describe uses.
type callArgs struct {
	file.EditOperation

	FilePath string               `json:"file_path"`
	Path     string               `json:"path"`
	Command  string               `json:"command"`
	URL      string               `json:"url"`
	Pattern  string               `json:"pattern"`
	Offset   int64                `json:"offset"`
	Content  string               `json:"content"`
	Edits    []file.EditOperation `json:"edits"`
}

// target is the path a call of tool touches, and what its title shows after
// the tool's name; kind is the tool's.
func (a callArgs) target(tool string) (kind sdkacp.ToolKind, path, detail string) {
	switch tool {
	case "read":
		return sdkacp.ToolKindRead, a.FilePath, ""
	case toolWrite, toolEdit, toolMultiEdit:
		return sdkacp.ToolKindEdit, a.FilePath, ""
	case "glob", "grep":
		return sdkacp.ToolKindSearch, a.Path, a.Pattern
	case toolBash:
		return sdkacp.ToolKindExecute, "", a.Command
	case "web_fetch":
		return sdkacp.ToolKindFetch, "", a.URL
	}

	return sdkacp.ToolKindOther, cmp.Or(a.FilePath, a.Path), ""
}

// describe tells what a call of tool does. Like the permission rules, it knows
// the built-in tools by name, and takes an argument named file_path or path of
// another tool for a path. Without live, for a call of the past, it does not
// look at the disk.
func describe(cwd, tool, arguments string, live bool) callInfo {
	var (
		args    callArgs
		typeErr *json.UnmarshalTypeError
		info    callInfo
	)

	// An argument of the wrong type is left empty and the others are decoded:
	// the tool may not know it, and ignore it.
	err := json.Unmarshal([]byte(arguments), &args)
	valid := err == nil || errors.As(err, &typeErr)

	kind, path, detail := args.target(tool)
	info.kind = kind

	var notes []string

	if path != "" {
		if !filepath.IsAbs(path) {
			path = filepath.Join(cwd, path)
		}

		path = filepath.Clean(path)
		info.locations = []sdkacp.ToolCallLocation{{Path: path}}

		if detail == "" {
			detail = shortPath(cwd, path)
		} else {
			detail += " in " + shortPath(cwd, path)
		}

		if live {
			if target := realPath(cwd, path); target != "" {
				notes = append(notes, "Real file: "+codeSpan(target))
			}
		}

		// The read tool's offset counts the lines it skips; ACP's line is 1-based.
		if kind == sdkacp.ToolKindRead && args.Offset > 0 {
			info.locations[0].Line = sdkacp.Ptr(args.Offset + 1)
		}
	}

	full := strings.TrimSpace(tool + " " + detail)
	if tool == toolBash && detail != "" {
		full = strings.TrimSpace(detail)
	}

	info.title = title(full)

	switch {
	case kind == sdkacp.ToolKindEdit && path != "" && valid:
		var more []string

		more, info.content, info.diff = changes(cwd, tool, path, args, live)
		notes = append(notes, more...)
	case kind == sdkacp.ToolKindOther:
		info.content = fenced(printable(arguments, "\n\t"))
	case info.title != full:
		// What the title leaves out must still be seen before it is approved.
		info.content = fenced(printable(full, "\n\t"))
	}

	if len(notes) > 0 {
		info.content = append(textContent(strings.Join(notes, "\n\n")), info.content...)
	}

	return info
}

// title returns s on one line, cut to maxTitle.
func title(s string) string {
	line := printable(strings.Join(strings.Fields(s), " "), "")
	if len(line) <= maxTitle {
		return line
	}

	return textcut.Head(line, maxTitle) + "…"
}

// printable escapes the characters of s that show nothing or change how the
// text around them looks, such as bidirectional controls and ESC, except those
// in keep.
func printable(s, keep string) string {
	var b strings.Builder

	for _, r := range s {
		if unicode.IsGraphic(r) || strings.ContainsRune(keep, r) {
			b.WriteRune(r)
		} else {
			b.WriteString(strings.Trim(strconv.QuoteRuneToASCII(r), "'"))
		}
	}

	return b.String()
}

// shortPath returns path relative to cwd when it lies inside.
func shortPath(cwd, path string) string {
	if rel, err := filepath.Rel(cwd, path); err == nil && filepath.IsLocal(rel) {
		return rel
	}

	return path
}

// realPath returns the file that path leads to through symlinks, and "" when
// that is path itself. The links in cwd are the user's own choice.
func realPath(cwd, path string) string {
	resolved, err := file.ResolvePath("", path)
	if err != nil {
		return ""
	}

	if short := shortPath(cwd, path); short != path {
		if realCwd, cwdErr := filepath.EvalSymlinks(cwd); cwdErr == nil {
			path = filepath.Join(realCwd, short)
		}
	}

	if resolved == path {
		return ""
	}

	return resolved
}

// changes returns what a write, edit or multi_edit call changes, with notes to
// show before it, and whether as diffs. The tools' Preview is of no use here:
// it needs the factory's tool with its options, and reads a file of any size
// and kind.
func changes(
	cwd, tool, path string, args callArgs, live bool,
) (notes []string, content []sdkacp.ToolCallContent, isDiff bool) {
	switch tool {
	case toolEdit:
		args.Edits = []file.EditOperation{args.EditOperation}

		fallthrough
	case toolMultiEdit:
		for i, e := range args.Edits {
			content = append(content, sdkacp.ToolDiffContent(path, e.NewString, e.OldString))

			if e.ReplaceAll {
				notes = append(notes, fmt.Sprintf("Edit %d of %d replaces every occurrence of its old text.", i+1, len(args.Edits)))
			}
		}

		return notes, content, len(content) > 0
	}

	if live {
		old, exists, ok := oldText(cwd, path)

		switch {
		case ok && !exists:
			return nil, []sdkacp.ToolCallContent{sdkacp.ToolDiffContent(path, args.Content)}, true
		case ok:
			return nil, []sdkacp.ToolCallContent{sdkacp.ToolDiffContent(path, args.Content, old)}, true
		}
	}

	// A diff without the old text would show the file as new.
	notes = []string{"Writes " + codeSpan(path) + "; its current content is not shown."}

	return notes, fenced(printable(args.Content, "\n\t")), false
}

// oldText returns the text of the file that a write replaces, and whether it
// exists. ok is false when the file is not to be read: outside cwd, where the
// write tool is meant to be confined, not a regular file, too large, or not
// text.
func oldText(cwd, path string) (text string, exists, ok bool) {
	resolved, err := file.ResolvePath(cwd, path)
	if err != nil {
		return "", false, false
	}

	// Not blocking, or opening a FIFO would wait for its writer.
	f, err := os.OpenFile(resolved, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // resolved inside cwd above
	if err != nil {
		return "", false, os.IsNotExist(err)
	}
	defer func() { _ = f.Close() }()

	if info, statErr := f.Stat(); statErr != nil || !info.Mode().IsRegular() {
		return "", true, false
	}

	data, err := io.ReadAll(io.LimitReader(f, maxOldText+1))
	if err != nil || len(data) > maxOldText || !utf8.Valid(data) {
		return "", true, false
	}

	return string(data), true, true
}

// rawInput returns the arguments as JSON: a string when the model wrote
// invalid JSON, and nil when it wrote nothing.
func rawInput(args string) json.RawMessage {
	if args == "" {
		return nil
	}

	if json.Valid([]byte(args)) {
		return json.RawMessage(args)
	}

	quoted, err := json.Marshal(args)
	if err != nil {
		return nil // a string always encodes
	}

	return quoted
}

// ticks returns a run of at least n backticks, longer than any in s.
func ticks(s string, n int) string {
	run := 0

	for _, r := range s {
		if r != '`' {
			run = 0
			continue
		}

		run++
		n = max(n, run+1)
	}

	return strings.Repeat("`", n)
}

// fenced returns s as a Markdown code block, as clients render text content as
// Markdown; nil when s is empty.
func fenced(s string) []sdkacp.ToolCallContent {
	if s == "" {
		return nil
	}

	fence := ticks(s, minFence)

	return textContent(fence + "\n" + s + "\n" + fence)
}

// codeSpan returns a path as Markdown inline code.
func codeSpan(path string) string {
	path = printable(path, "")
	tick := ticks(path, 1)

	return tick + " " + path + " " + tick
}

func textContent(s string) []sdkacp.ToolCallContent {
	return []sdkacp.ToolCallContent{sdkacp.ToolContent(sdkacp.TextBlock(s))}
}
