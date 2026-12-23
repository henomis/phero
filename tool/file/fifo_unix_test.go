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

package file

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Opening a FIFO without a writer blocks for ever, whatever the context says.
func TestToolsRefuseFIFO(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")

	for _, name := range []string{fifo, filepath.Join(dir, ".gitignore")} {
		if err := syscall.Mkfifo(name, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("needle\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	read, _ := NewReadTool()
	edit, _ := NewEditTool()
	write, _ := NewWriteTool()
	grep, _ := NewGrepTool()

	done := make(chan struct{})

	go func() {
		defer close(done)

		ctx := context.Background()
		_, readErr := read.read(ctx, &ReadInput{FilePath: fifo})
		_, editErr := edit.Preview(&EditInput{FilePath: fifo, OldString: "a", NewString: "b"})
		_, previewErr := write.Preview(&WriteInput{FilePath: fifo})
		_, writeErr := write.write(ctx, &WriteInput{FilePath: fifo})

		for name, err := range map[string]error{"read": readErr, "edit": editErr, "preview": previewErr, "write": writeErr} {
			if !errors.Is(err, ErrNotRegularFile) {
				t.Errorf("%s: err = %v, want ErrNotRegularFile", name, err)
			}
		}

		out, err := grep.Tool().Handle(ctx, `{"pattern":"needle","path":"`+dir+`"}`)
		if g, ok := out.(*GrepOutput); err != nil || !ok || !strings.Contains(strings.Join(g.Output, "\n"), "a.txt") {
			t.Errorf("grep = %+v, %v", out, err)
		}
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a tool blocked on the FIFO")
	}
}
