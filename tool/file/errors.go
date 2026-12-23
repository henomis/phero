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

package file

import (
	"errors"
	"fmt"
)

// ErrPathRequired is returned when a required file path is missing.
var ErrPathRequired = errors.New("file_path is required")

// ErrPatternRequired is returned when a required pattern is missing.
var ErrPatternRequired = errors.New("pattern is required")

// ErrPathMustBeAbsolute is returned when a path argument is not absolute.
var ErrPathMustBeAbsolute = errors.New("path must be absolute")

// ErrPathOutsideWorkingDirectory is returned when a resolved path escapes the configured working directory.
var ErrPathOutsideWorkingDirectory = errors.New("path is outside the working directory")

// ErrFileTooLarge is returned when a file exceeds the configured read size limit.
var ErrFileTooLarge = errors.New("file too large")

// ErrNotRegularFile is returned for a FIFO, a device or a socket: reading one can block for ever.
var ErrNotRegularFile = errors.New("not a regular file")

// ErrOffsetPastEnd is returned by read when offset skips every line of the file.
var ErrOffsetPastEnd = errors.New("nothing to read")

// ErrFileExists is returned when write is configured to disallow overwriting existing files.
var ErrFileExists = errors.New("file already exists")

// ErrOldStringRequired is returned when edit is called without old_string.
var ErrOldStringRequired = errors.New("old_string is required")

// ErrInvalidOutputMode is returned when grep receives an unsupported output_mode value.
var ErrInvalidOutputMode = errors.New("invalid output_mode")

// ErrContextFlagsRequireContentMode is returned when -A/-B/-C/-n are used with a non-content mode.
var ErrContextFlagsRequireContentMode = errors.New("-A/-B/-C/-n require output_mode=content")

// TooLargeError includes the path, actual file size, and configured limit.
type TooLargeError struct {
	Path  string
	Size  int64
	Limit int64
}

// Error returns the formatted file-too-large message.
func (e *TooLargeError) Error() string {
	return fmt.Sprintf("%s: file size %d bytes exceeds limit of %d bytes", e.Path, e.Size, e.Limit)
}

// Is reports sentinel compatibility for errors.Is.
func (e *TooLargeError) Is(target error) bool {
	return target == ErrFileTooLarge
}

// ErrFileNotRead is returned by write and edit, with a ReadTracker, for an
// existing file the read tool has not read.
var ErrFileNotRead = errors.New("file must be read before it is changed")

// ChangedError is returned by write and edit, with a ReadTracker, for a
// file that changed on disk since the read tool read it.
type ChangedError struct {
	Path string
}

func (e *ChangedError) Error() string {
	return fmt.Sprintf("%s changed since it was read: read it again", e.Path)
}

// ErrEditsRequired is returned when multi_edit is called without edits.
var ErrEditsRequired = errors.New("edits are required")
