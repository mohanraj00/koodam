/*
Copyright 2026 Mohan Raj.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package harness

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mohanraj00/koodam/images/workspace"
)

// expectInstalled checks the binary, the wrapper, the script and the Codex helpers.
func expectInstalled(t *testing.T, v *vendor, bin string) {
	t.Helper()
	want := []string{"." + bin + "-real", bin, projectScript}
	if bin == Codex {
		want = append(want, codeModeHost, bubblewrap)
		slices.Sort(want)
	}
	if f := v.files(t); !slices.Equal(f, want) {
		t.Fatalf("the install folder has %v, want %v", f, want)
	}
	expectBinary(t, filepath.Join(v.installDir, projectScript), workspace.ProjectScript)
}

// TestWrap runs the wrapper with a fake binary. The wrapper must make the project files in the
// current folder, then run the binary with the same arguments, stdin and exit code.
func TestWrap(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "it's bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	fake := "#!/bin/sh\nprintf '%s|' \"$@\"\ncat\nexit 7\n"
	if err := os.WriteFile(filepath.Join(dir, realName("claude")), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := wrap(dir, "claude"); err != nil {
		t.Fatal(err)
	}
	proj := t.TempDir()
	if err := os.WriteFile(filepath.Join(proj, "AGENTS.md"), []byte("agents\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(proj, ".agents", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(dir, "claude"), "-p", "a b", "")
	cmd.Dir = proj
	cmd.Stdin = strings.NewReader("in")
	out, err := cmd.Output()
	if ee, ok := errors.AsType[*exec.ExitError](err); !ok || ee.ExitCode() != 7 {
		t.Fatalf("the wrapper error = %v, want the exit code 7", err)
	}
	if string(out) != "-p|a b||in" {
		t.Fatalf("the wrapper wrote %q, want the arguments and stdin of the binary", out)
	}
	if b, err := os.ReadFile(filepath.Join(proj, "CLAUDE.md")); err != nil || string(b) != "@AGENTS.md\n" {
		t.Fatalf("CLAUDE.md = %q, %v", b, err)
	}
	if l, err := os.Readlink(filepath.Join(proj, ".claude", "skills")); err != nil || l != "../.agents/skills" {
		t.Fatalf(".claude/skills links to %q, %v", l, err)
	}
}

// TestCodexWrap runs the Codex wrapper with a fake binary. The wrapper must add --no-daemon only
// when the command opens the Codex screen, and keep the other arguments unchanged.
func TestCodexWrap(t *testing.T) {
	dir := t.TempDir()
	fake := "#!/bin/sh\nprintf '%s|' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, realName(Codex)), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := wrap(dir, Codex); err != nil {
		t.Fatal(err)
	}
	screen := []string{
		"",
		"fix the bug|",
		"-m|gpt-5|",
		"-c|model=\"o3\"|-m|exec|",
		"--model=o3|explain exec|",
		"-i|a.png|b.png|describe|",
		"--yolo|-C|/tmp|",
		"resume|",
		"resume|--last|",
		"resume|0199-abc|",
		"fork|--last|",
		"agents|",
		"--|--help|",
		"fix it|-m|exec|",
		"fix it|--|--no-daemon|",
	}
	unchanged := []string{
		"exec|fix it|",
		"e|fix it|",
		"-m|o3|exec|--json|fix it|",
		"exec|resume|--last|",
		"review|",
		"login|status|",
		"mcp|list|",
		"app-server|",
		"remote-control|",
		"help|",
		"--help|",
		"-h|",
		"--version|",
		"resume|--help|",
		"--no-daemon|",
		"resume|--last|--no-daemon|",
		"--remote|ws://127.0.0.1:9|",
		"fix it|--no-daemon|",
		"fix it|--remote|ws://127.0.0.1:9|",
		"fix it|--help|",
		"-m|o3|fix it|-c|x=1|--no-daemon|",
		"resume|--remote=ws://127.0.0.1:9|",
	}
	run := func(args string) string {
		t.Helper()
		var a []string
		if args != "" {
			a = strings.Split(strings.TrimSuffix(args, "|"), "|")
		}
		cmd := exec.Command(filepath.Join(dir, Codex), a...)
		cmd.Dir = t.TempDir()
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("the wrapper with %q: %v", args, err)
		}
		return string(out)
	}
	for _, args := range screen {
		if got := run(args); got != "--no-daemon|"+args {
			t.Errorf("the wrapper with %q gave %q, want --no-daemon first", args, got)
		}
	}
	for _, args := range unchanged {
		if got := run(args); got != args {
			t.Errorf("the wrapper with %q gave %q, want the same arguments", args, got)
		}
	}
}

func TestQuote(t *testing.T) {
	out, err := exec.Command("/bin/sh", "-c", "printf %s "+quote(`a'b "$c" \d`)).Output()
	if err != nil || string(out) != `a'b "$c" \d` {
		t.Fatalf("sh read the quoted text as %q, %v", out, err)
	}
}
