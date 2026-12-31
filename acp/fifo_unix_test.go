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

//go:build unix

package acp_test

import (
	"path/filepath"
	"syscall"
	"testing"

	sdkacp "github.com/coder/acp-go-sdk"

	"github.com/henomis/phero/v2/llm"
)

// TestWriteToFIFO checks that describing a write does not wait on a FIFO.
func TestWriteToFIFO(t *testing.T) {
	cwd := t.TempDir()
	path := filepath.Join(cwd, "fifo")

	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}

	f, _ := guarded(&script{results: []llm.Result{
		calls(call("1", "write", toJSON(map[string]string{"file_path": path, "content": "x"}))), answer("done", llm.FinishStop),
	}})
	c := connect(t, f)
	c.mustPrompt(t, c.openIn(t, cwd), "go", sdkacp.StopReasonEndTurn)

	content, _ := c.asked[0].ToolCall.Content.Value()
	if want := "text Writes ` " + path + " `; its current content is not shown.\ntext x"; unfence(render(content)) != want {
		t.Fatalf("got %s", render(content))
	}
}
