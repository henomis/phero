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
	"os"
	"path/filepath"
	"strings"
)

// ResolvePath resolves path as the file tools do before they open it: it
// must be absolute (ErrPathMustBeAbsolute), it is cleaned and its symlinks
// are resolved, including those of the existing parents of a file that does
// not exist yet, with or without a workingDir. With a non-empty workingDir,
// the resolved path must lie inside it (ErrPathOutsideWorkingDirectory). Use it to see the file a call
// will touch, for example to record it before the call runs.
func ResolvePath(workingDir, path string) (string, error) {
	return resolveToolPath(workingDir, path)
}

// statRegular is os.Stat for a file about to be read: anything but a regular
// file is an error.
func statRegular(path string) (os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}

	if info.IsDir() {
		return nil, fmt.Errorf("%s is a directory", path)
	}

	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: %w", path, ErrNotRegularFile)
	}

	return info, nil
}

// resolveReadPath is resolveToolPath for the tools that only read: a path
// outside the working directory is accepted when it lies inside one of
// readRoots (see WithReadOnlyRoots).
func resolveReadPath(workingDir string, readRoots []string, inputPath string) (string, error) {
	resolved, err := resolveToolPath(workingDir, inputPath)
	if !errors.Is(err, ErrPathOutsideWorkingDirectory) {
		return resolved, err
	}

	for _, root := range readRoots {
		if inRoot, rootErr := resolveToolPath(root, inputPath); rootErr == nil {
			return inRoot, nil
		}
	}

	return "", err
}

func resolveToolPath(workingDir, inputPath string) (string, error) {
	path := filepath.Clean(inputPath)
	if !filepath.IsAbs(path) {
		return "", ErrPathMustBeAbsolute
	}

	path, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve path: %w", err)
	}

	resolvedPath, err := resolvePathWithSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve path symlinks: %w", err)
	}

	if workingDir == "" {
		return resolvedPath, nil
	}

	resolvedWorkingDir, err := filepath.Abs(filepath.Clean(workingDir))
	if err != nil {
		return "", fmt.Errorf("resolve working directory: %w", err)
	}

	resolvedWorkingDir, err = filepath.EvalSymlinks(resolvedWorkingDir)
	if err != nil {
		return "", fmt.Errorf("resolve working directory symlinks: %w", err)
	}

	rel, err := filepath.Rel(resolvedWorkingDir, resolvedPath)
	if err != nil {
		return "", fmt.Errorf("compare path with working directory: %w", err)
	}

	if rel == dotDot || strings.HasPrefix(rel, dotDot+string(os.PathSeparator)) {
		return "", ErrPathOutsideWorkingDirectory
	}

	return resolvedPath, nil
}

func resolvePathWithSymlinks(path string) (string, error) {
	current := filepath.Clean(path)
	missingParts := make([]string, 0)

	for {
		resolved, err := filepath.EvalSymlinks(current)
		if err == nil {
			for i := len(missingParts) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missingParts[i])
			}

			return filepath.Clean(resolved), nil
		}

		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}

		parent := filepath.Dir(current)
		if parent == current {
			return "", err
		}

		missingParts = append(missingParts, filepath.Base(current))
		current = parent
	}
}
