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

package jsonfile

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/henomis/phero/v2/llm"
	"github.com/henomis/phero/v2/memory"
)

type mockSummaryLLM struct {
	called int
}

func (m *mockSummaryLLM) Execute(_ context.Context, _ []llm.Message, _ ...llm.CallOption) (*llm.Result, error) {
	m.called++
	return &llm.Result{Message: &llm.Message{Role: llm.RoleSystem, Parts: []llm.ContentPart{llm.Text("summary")}}}, nil
}

func TestMemory_SaveAndRetrieve(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mem.json")

	mem, err := New(path)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	ctx := context.Background()

	msgs := []llm.Message{
		llm.UserMessage(llm.Text("hello")),
		llm.AssistantMessage([]llm.ContentPart{llm.Text("world")}),
	}
	if saveErr := mem.Save(ctx, msgs); saveErr != nil {
		t.Fatalf("Save() error = %v", saveErr)
	}

	got, err := mem.Retrieve(ctx, "")
	if err != nil {
		t.Fatalf("Retrieve() error = %v", err)
	}

	if len(got) != len(msgs) {
		t.Fatalf("Retrieve() len = %d, want %d", len(got), len(msgs))
	}

	for i, m := range msgs {
		if got[i].Role != m.Role || got[i].TextContent() != m.TextContent() {
			t.Fatalf("message[%d] = {%s %q}, want {%s %q}", i, got[i].Role, got[i].TextContent(), m.Role, m.TextContent())
		}
	}
}

func TestMemory_PersistsAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mem.json")
	ctx := context.Background()

	mem1, err := New(path)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	msgs := []llm.Message{
		llm.UserMessage(llm.Text("persisted")),
	}
	if saveErr := mem1.Save(ctx, msgs); saveErr != nil {
		t.Fatalf("Save() error = %v", saveErr)
	}

	// open a second instance from the same file
	mem2, err := New(path)
	if err != nil {
		t.Fatalf("New() (reopen) error = %v", err)
	}

	got, err := mem2.Retrieve(ctx, "")
	if err != nil {
		t.Fatalf("Retrieve() error = %v", err)
	}

	if len(got) != 1 || got[0].TextContent() != "persisted" {
		t.Fatalf("Retrieve() after reopen = %v, want [{persisted}]", got)
	}
}

func TestMemory_Clear(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mem.json")
	ctx := context.Background()

	mem, err := New(path)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	if saveErr := mem.Save(ctx, []llm.Message{llm.UserMessage(llm.Text("x"))}); saveErr != nil {
		t.Fatalf("Save() error = %v", saveErr)
	}

	if clearErr := mem.Clear(ctx); clearErr != nil {
		t.Fatalf("Clear() error = %v", clearErr)
	}

	got, err := mem.Retrieve(ctx, "")
	if err != nil {
		t.Fatalf("Retrieve() after Clear error = %v", err)
	}

	if len(got) != 0 {
		t.Fatalf("Retrieve() after Clear = %d messages, want 0", len(got))
	}

	// also verify the file was re-written (reopen should return empty)
	mem2, err := New(path)
	if err != nil {
		t.Fatalf("New() (reopen after Clear) error = %v", err)
	}

	got2, err := mem2.Retrieve(ctx, "")
	if err != nil {
		t.Fatalf("Retrieve() after reopen post-Clear error = %v", err)
	}

	if len(got2) != 0 {
		t.Fatalf("Retrieve() after reopen post-Clear = %d messages, want 0", len(got2))
	}
}

func TestMemory_ConcurrentSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mem.json")
	ctx := context.Background()

	mem, err := New(path)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	const goroutines = 20

	errs := make(chan error, goroutines)

	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()

			errs <- mem.Save(ctx, []llm.Message{llm.UserMessage(llm.Text("concurrent"))})
		}()
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("Save() concurrent error = %v", err)
		}
	}

	got, err := mem.Retrieve(ctx, "")
	if err != nil {
		t.Fatalf("Retrieve() error = %v", err)
	}

	if len(got) != goroutines {
		t.Fatalf("Retrieve() len = %d, want %d", len(got), goroutines)
	}
}

func TestMemory_SummarizationReplacesHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mem.json")
	ctx := context.Background()

	mockLLM := &mockSummaryLLM{}

	mem, err := New(path, WithSummarization(mockLLM, 6, 4))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	msgs := []llm.Message{
		llm.UserMessage(llm.Text("hello1")),
		llm.AssistantMessage([]llm.ContentPart{llm.Text("hello2")}),
		llm.UserMessage(llm.Text("hello3")),
		llm.AssistantMessage([]llm.ContentPart{llm.Text("hello4")}),
		llm.UserMessage(llm.Text("hello5")),
		llm.AssistantMessage([]llm.ContentPart{llm.Text("hello6")}),
	}
	if saveErr := mem.Save(ctx, msgs); saveErr != nil {
		t.Fatalf("Save() error = %v", saveErr)
	}

	if mockLLM.called != 1 {
		t.Fatalf("summary LLM called %d times, want 1", mockLLM.called)
	}

	got, err := mem.Retrieve(ctx, "")
	if err != nil {
		t.Fatalf("Retrieve() error = %v", err)
	}

	// Expect: [summary system msg, hello5, hello6]
	wantContents := []string{memory.SummarySystemMessagePrefix + "summary", "hello5", "hello6"}
	if len(got) != len(wantContents) {
		t.Fatalf("Retrieve() len = %d, want %d", len(got), len(wantContents))
	}

	for i, want := range wantContents {
		if got[i].TextContent() != want {
			t.Fatalf("message[%d].TextContent() = %q, want %q", i, got[i].TextContent(), want)
		}
	}
}

func TestMemory_SummarizationPersistedToDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mem.json")
	ctx := context.Background()

	mockLLM := &mockSummaryLLM{}

	mem, err := New(path, WithSummarization(mockLLM, 4, 2))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	msgs := []llm.Message{
		llm.UserMessage(llm.Text("a")),
		llm.AssistantMessage([]llm.ContentPart{llm.Text("b")}),
		llm.UserMessage(llm.Text("c")),
		llm.AssistantMessage([]llm.ContentPart{llm.Text("d")}),
	}
	if saveErr := mem.Save(ctx, msgs); saveErr != nil {
		t.Fatalf("Save() error = %v", saveErr)
	}

	// Reopen and confirm the summarized state was written to disk
	mem2, err := New(path)
	if err != nil {
		t.Fatalf("New() reopen error = %v", err)
	}

	got, err := mem2.Retrieve(ctx, "")
	if err != nil {
		t.Fatalf("Retrieve() after reopen error = %v", err)
	}

	if len(got) == 0 {
		t.Fatal("Retrieve() after reopen returned empty slice")
	}

	if !strings.HasPrefix(got[0].TextContent(), memory.SummarySystemMessagePrefix) {
		t.Fatalf("first message after reopen = %q, want summary prefix %q", got[0].TextContent(), memory.SummarySystemMessagePrefix)
	}
}

func TestMemory_SummarizationKeepsToolPairs(t *testing.T) {
	ctx := context.Background()

	mem, err := New(filepath.Join(t.TempDir(), "mem.json"), WithSummarization(&mockSummaryLLM{}, 4, 2))
	if err != nil {
		t.Fatal(err)
	}

	// Summarizing the oldest 2 messages would keep tool result "a" without its call.
	msgs := []llm.Message{
		llm.UserMessage(llm.Text("go")),
		llm.AssistantMessage(nil, llm.ToolCall{ID: "a", Function: llm.FunctionCall{Name: "f", Arguments: "{}"}}),
		llm.ToolResultMessage("a", llm.Text("result")),
		llm.AssistantMessage([]llm.ContentPart{llm.Text("done")}),
	}
	if saveErr := mem.Save(ctx, msgs); saveErr != nil {
		t.Fatal(saveErr)
	}

	got, _ := mem.Retrieve(ctx, "")
	if len(got) != 2 || got[1].TextContent() != "done" {
		t.Fatalf("got %+v, want summary + final answer", got)
	}
}

func TestMemory_FailedSaveStoresNothing(t *testing.T) {
	dir := t.TempDir()

	mem, err := New(filepath.Join(dir, "memory.json"))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	ctx := context.Background()
	if err = mem.Save(ctx, []llm.Message{llm.UserMessage(llm.Text("one"))}); err != nil {
		t.Fatal(err)
	}

	// The temp file can't be created, so the write fails.
	if err = os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	if err = mem.Save(ctx, []llm.Message{llm.UserMessage(llm.Text("two"))}); err == nil {
		t.Skip("the directory is still writable (running as root?)")
	}

	if err = os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Saving again after the failure stores the message once.
	if err = mem.Save(ctx, []llm.Message{llm.UserMessage(llm.Text("two"))}); err != nil {
		t.Fatal(err)
	}

	if got := mem.Len(); got != 2 {
		t.Fatalf("Len() = %d, want 2", got)
	}
}

// An empty summary must not replace the messages it stands for.
func TestMemory_EmptySummaryKeepsHistory(t *testing.T) {
	ctx := context.Background()
	empty := llm.Func(func(context.Context, []llm.Message, ...llm.CallOption) (*llm.Result, error) {
		return &llm.Result{Message: &llm.Message{Role: llm.RoleAssistant}}, nil
	})

	mem, err := New(filepath.Join(t.TempDir(), "mem.json"), WithSummarization(empty, 2, 1))
	if err != nil {
		t.Fatal(err)
	}

	one, two := []llm.Message{llm.UserMessage(llm.Text("m1"))}, []llm.Message{llm.UserMessage(llm.Text("m2"))}
	if err = mem.Save(ctx, one); err != nil {
		t.Fatal(err)
	}

	if err = mem.Save(ctx, two); err == nil {
		t.Fatal("Save with an empty summary: want an error")
	}

	got, err := mem.Retrieve(ctx, "")
	if err != nil {
		t.Fatal(err)
	}

	if len(got) == 0 || got[0].TextContent() != "m1" {
		t.Fatalf("history = %+v, want m1 kept", got)
	}
}
