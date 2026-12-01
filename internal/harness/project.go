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
	"os"
	"path/filepath"
	"strings"

	"github.com/mohanraj00/koodam/images/workspace"
)

// projectScript is the name of the koodam-project script in the harness folder.
const projectScript = "koodam-project"

// realName is the name of the harness binary in the harness folder. The usual name is the wrapper.
func realName(bin string) string { return "." + bin + "-real" }

// wrap writes the koodam-project script and a wrapper with the name bin into dir. The wrapper runs
// koodam-project in the current folder, then replaces itself with the real binary (exec). So the
// arguments, the environment, stdin, the exit code and the signals stay the same. The script
// always exits 0, so it never stops the harness. The agent image must have /bin/sh.
func wrap(dir, bin string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if err := writeExec(filepath.Join(abs, projectScript), workspace.ProjectScript); err != nil {
		return err
	}
	w := "#!/bin/sh\n# Koodam: make the project files for the harness, then run the harness.\n" +
		quote(filepath.Join(abs, projectScript)) + " \"$PWD\"\n"
	if bin == Codex {
		w += codexScreen
	}
	w += "exec " + quote(filepath.Join(abs, realName(bin))) + " \"$@\"\n"
	return writeExec(filepath.Join(abs, bin), []byte(w))
}

// codexScreen is the part of the Codex wrapper that adds --no-daemon when the command opens the
// Codex screen (TUI). The Codex screen otherwise needs a complete local package and starts a
// background server. That server updates itself from a script, without the installer checks
// (see docs/codex-sandbox.md). The block mirrors the root command line of Codex: it skips the
// values of the root options and finds the first word that is not an option. If there is no word,
// or the word is resume, fork, agents or a prompt, the command opens the screen. Each other
// subcommand, --help, --version, an explicit --no-daemon and --remote (Codex rejects --no-daemon
// with --remote) keep the arguments unchanged. The block reads these options also after the
// first word, for example after a prompt. The block stops at "--". If a later Codex adds a
// subcommand, the block reads it as a prompt. Codex accepts the root --no-daemon with each
// subcommand, and only the screen uses it.
const codexScreen = `# Koodam: run the Codex screen without the background server.
koodam_mode=screen koodam_skip= koodam_sub=
for koodam_a do
	if [ "$koodam_skip" = one ]; then koodam_skip=; continue; fi
	if [ "$koodam_skip" = many ]; then
		case $koodam_a in -*) koodam_skip= ;; *) continue ;; esac
	fi
	case $koodam_a in
	--) break ;;
	--no-daemon | --remote | --remote=* | -h | --help | -V | --version) koodam_mode=; break ;;
	-i | --image) koodam_skip=many ;;
	-c | --config | -m | --model | -p | --profile | -s | --sandbox | -a | --ask-for-approval | \
	-C | --cd | --add-dir | --enable | --disable | --local-provider | --remote-auth-token-env) koodam_skip=one ;;
	-*) ;;
	*)
		[ -n "$koodam_sub" ] && continue
		case $koodam_a in
		resume | fork | agents) koodam_sub=$koodam_a ;;
		exec | e | review | login | logout | git-credential | mcp | plugin | app-server | \
		remote-control | app | completion | update | doctor | sandbox | debug | execpolicy | \
		apply | a | queue | archive | delete | migrate-rollouts | migrate-nfs-db | unarchive | \
		cloud | cloud-tasks | responses-api-proxy | exec-server | features | tcp-tunnel | help)
			koodam_mode=; break ;;
		*) koodam_sub=prompt ;;
		esac
		;;
	esac
done
if [ -n "$koodam_mode" ]; then set -- --no-daemon "$@"; fi
unset koodam_mode koodam_skip koodam_sub koodam_a
`

// writeExec writes b to a temporary file, makes it executable and renames it to dst.
func writeExec(dst string, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".write-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.Write(b)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o755)
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}

// quote returns s in single quotes for sh.
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
