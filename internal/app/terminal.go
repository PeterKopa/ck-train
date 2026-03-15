package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/creack/pty"
	"github.com/gorilla/websocket"
)

type terminalMessage struct {
	Type string `json:"type"`
	Data string `json:"data,omitempty"`
	Cols uint16 `json:"cols,omitempty"`
	Rows uint16 `json:"rows,omitempty"`
}

const (
	maxConcurrentTerminals = 5
	wsMaxMessageSize       = 64 * 1024 // 64 KiB
	ptyMaxCols             = 500
	ptyMaxRows             = 250
)

var terminalUpgrader = websocket.Upgrader{
	CheckOrigin: hasTrustedRequestSource,
}

func (s *Server) handleTerminalWS(w http.ResponseWriter, r *http.Request) {
	challenge, ok := s.challenges.Get(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}

	select {
	case s.terminalSem <- struct{}{}:
		defer func() { <-s.terminalSem }()
	default:
		http.Error(w, "too many active terminal sessions", http.StatusServiceUnavailable)
		return
	}

	conn, err := terminalUpgrader.Upgrade(w, r, nil)
	if err != nil {
		slog.Error("terminal ws upgrade", "challenge", challenge.Metadata.ID, "err", err)
		return
	}
	conn.SetReadLimit(wsMaxMessageSize)
	defer func() {
		if closeErr := conn.Close(); closeErr != nil {
			slog.Debug("terminal ws close failed")
		}
	}()

	writeText := func(message string) bool {
		if writeErr := conn.WriteMessage(websocket.TextMessage, []byte(message)); writeErr != nil {
			slog.Debug("terminal ws write failed")
			return false
		}
		return true
	}

	toolPath, err := buildTerminalToolPath()
	if err != nil {
		slog.Error("terminal tool path", "challenge", challenge.Metadata.ID, "err", err)
		writeText("[ck-train] Terminal-Setup fehlgeschlagen: " + err.Error() + "\r\n")
		return
	}
	defer func() {
		if rmErr := os.RemoveAll(toolPath); rmErr != nil {
			slog.Debug("terminal tool cleanup failed")
		}
	}()

	rcFile, err := buildTerminalRC(r.Context(), toolPath)
	if err != nil {
		slog.Error("terminal rc build", "challenge", challenge.Metadata.ID, "err", err)
		writeText("[ck-train] Terminal-RC fehlgeschlagen: " + err.Error() + "\r\n")
		return
	}

	sandboxDir, err := os.MkdirTemp("", "ck-train-shell-")
	if err != nil {
		slog.Error("terminal sandbox", "challenge", challenge.Metadata.ID, "err", err)
		writeText("[ck-train] Terminal-Sandbox fehlgeschlagen: " + err.Error() + "\r\n")
		return
	}
	defer func() {
		if rmErr := os.RemoveAll(sandboxDir); rmErr != nil {
			slog.Debug("terminal sandbox cleanup failed")
		}
	}()

	shell := newTerminalShellCommand(rcFile, sandboxDir, toolPath, challenge.Metadata.ID)

	ptmx, err := pty.Start(shell)
	if err != nil {
		slog.Error("terminal pty start", "challenge", challenge.Metadata.ID, "err", err)
		writeText("[ck-train] PTY-Start fehlgeschlagen: " + err.Error() + "\r\n")
		return
	}
	var closePTYOnce sync.Once
	closePTY := func() {
		closePTYOnce.Do(func() {
			if closeErr := ptmx.Close(); closeErr != nil {
				slog.Debug("terminal pty close failed")
			}
		})
	}
	defer func() {
		closePTY()
	}()

	slog.Info("terminal session started", "challenge", challenge.Metadata.ID, "sandbox", sandboxDir)

	if !writeText("[ck-train] Terminal aktiv. Erlaubte Tools: kubectl, vim (oder vi als Fallback), ls (nur Sandbox).\r\n") {
		return
	}
	if !writeText("[ck-train] Tipp: Dateien speichern mit '... | tee datei.yaml' (Redirect > ist in rbash gesperrt).\r\n") {
		return
	}
	if !writeText("[ck-train] TAB-Completion fuer Kommandos und kubectl ist aktiviert.\r\n") {
		return
	}
	if !writeText("[ck-train] Session startet in leerer Sandbox: " + sandboxDir + "\r\n") {
		return
	}
	if !writeText("[ck-train] Shell ist eingeschraenkt: kein Verlassen der Sandbox per cd oder /pfad-kommandos.\r\n\r\n") {
		return
	}

	var writeMu sync.Mutex
	done := make(chan struct{})

	go func() {
		defer close(done)
		buf := make([]byte, 4096)
		for {
			n, readErr := ptmx.Read(buf)
			if n > 0 {
				writeMu.Lock()
				writeErr := conn.WriteMessage(websocket.BinaryMessage, buf[:n])
				writeMu.Unlock()
				if writeErr != nil {
					return
				}
			}
			if readErr != nil {
				return
			}
		}
	}()

	go func() {
		if waitErr := shell.Wait(); waitErr != nil {
			slog.Debug("terminal shell wait failed")
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		if err := conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "session ended"), timeNow()); err != nil {
			slog.Debug("terminal ws close control failed")
		}
	}()

	for {
		_, payload, readErr := conn.ReadMessage()
		if readErr != nil {
			slog.Debug("terminal ws closed", "challenge", challenge.Metadata.ID, "err", readErr)
			if killErr := shell.Process.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
				slog.Debug("terminal shell kill failed", "challenge", challenge.Metadata.ID, "err", killErr)
			}
			closePTY()
			<-done
			return
		}

		var msg terminalMessage
		if err := json.Unmarshal(payload, &msg); err != nil {
			continue
		}

		switch msg.Type {
		case "input":
			if msg.Data == "" {
				continue
			}
			slog.Debug("terminal input",
				"challenge", challenge.Metadata.ID,
				"bytes", len(msg.Data),
			)
			if _, err := ptmx.Write([]byte(msg.Data)); err != nil {
				slog.Debug("terminal pty write failed", "challenge", challenge.Metadata.ID, "err", err)
				return
			}
		case "resize":
			if msg.Cols == 0 || msg.Rows == 0 {
				continue
			}
			cols, rows := clampPTYSize(msg.Cols, msg.Rows)
			if err := pty.Setsize(ptmx, &pty.Winsize{Cols: cols, Rows: rows}); err != nil {
				slog.Debug("terminal pty resize failed", "challenge", challenge.Metadata.ID, "err", err)
			}
		}
	}
}
func clampPTYSize(cols, rows uint16) (uint16, uint16) {
	if cols > ptyMaxCols {
		cols = ptyMaxCols
	}
	if rows > ptyMaxRows {
		rows = ptyMaxRows
	}
	return cols, rows
}

func buildTerminalToolPath() (string, error) {
	toolDir, err := os.MkdirTemp("", "ck-train-tools-")
	if err != nil {
		return "", err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(toolDir)
		}
	}()

	kubectlBinary, err := exec.LookPath("kubectl")
	if err != nil {
		return "", fmt.Errorf("kubectl nicht gefunden: %w", err)
	}
	if err := writeKubectlWrapper(filepath.Join(toolDir, "kubectl"), kubectlBinary); err != nil {
		return "", err
	}

	if err := writeGitWrapper(filepath.Join(toolDir, "git")); err != nil {
		return "", err
	}

	teeBinary, err := exec.LookPath("tee")
	if err != nil {
		return "", fmt.Errorf("tee nicht gefunden: %w", err)
	}
	if err := writeTeeWrapper(filepath.Join(toolDir, "tee"), teeBinary); err != nil {
		return "", err
	}

	lsBinary, err := exec.LookPath("ls")
	if err != nil {
		return "", fmt.Errorf("ls nicht gefunden: %w", err)
	}
	if err := writeLSWrapper(filepath.Join(toolDir, "ls"), lsBinary); err != nil {
		return "", err
	}
	whoamiBinary, err := exec.LookPath("whoami")
	if err != nil {
		return "", fmt.Errorf("whoami nicht gefunden: %w", err)
	}
	if err := writeWhoamiWrapper(filepath.Join(toolDir, "whoami"), whoamiBinary); err != nil {
		return "", err
	}

	editorBinary, editorName, err := resolveEditorBinary()
	if err != nil {
		return "", err
	}

	if err := writeEditorWrapper(filepath.Join(toolDir, "vim"), editorBinary); err != nil {
		return "", err
	}

	if editorName == "vi" {
		if err := writeEditorWrapper(filepath.Join(toolDir, "vi"), editorBinary); err != nil {
			return "", err
		}
	}

	cleanup = false
	return toolDir, nil
}

func resolveEditorBinary() (string, string, error) {
	binary, err := exec.LookPath("vim")
	if err == nil {
		return binary, "vim", nil
	}

	binary, viErr := exec.LookPath("vi")
	if viErr == nil {
		if !supportsRestrictedEditorMode(binary) {
			return "", "", fmt.Errorf("vi gefunden, aber ohne Restricted-Mode (-Z) Unterstuetzung")
		}
		return binary, "vi", nil
	}

	return "", "", fmt.Errorf("weder vim noch vi gefunden")
}

func buildTerminalRC(ctx context.Context, toolDir string) (string, error) {
	kubectlCompletion := filepath.Join(toolDir, "kubectl-completion.bash")
	completionCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	output, err := exec.CommandContext(completionCtx, "kubectl", "completion", "bash").Output()
	if err != nil {
		if errors.Is(completionCtx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("kubectl completion erzeugen: timeout nach %s", 3*time.Second)
		}
		return "", fmt.Errorf("kubectl completion erzeugen: %w", err)
	}

	output = []byte(sanitizeKubectlCompletionScript(string(output)))

	if err := os.WriteFile(kubectlCompletion, output, 0o600); err != nil {
		return "", fmt.Errorf("kubectl completion schreiben: %w", err)
	}

	rcPath := filepath.Join(toolDir, "shell.rc")
	var rc bytes.Buffer
	rc.WriteString("set -o emacs\n")
	rc.WriteString("PS1='ck-train> '\n")
	rc.WriteString("bind 'set show-all-if-ambiguous on'\n")
	rc.WriteString("bind 'set completion-ignore-case on'\n")
	rc.WriteString("_get_comp_words_by_ref() {\n")
	rc.WriteString("  local cur_ prev_ words_ cword_\n")
	rc.WriteString("  cur_=${COMP_WORDS[COMP_CWORD]}\n")
	rc.WriteString("  prev_=\"\"\n")
	rc.WriteString("  if ((COMP_CWORD > 0)); then prev_=${COMP_WORDS[COMP_CWORD-1]}; fi\n")
	rc.WriteString("  words_=(\"${COMP_WORDS[@]}\")\n")
	rc.WriteString("  cword_=${COMP_CWORD}\n")
	rc.WriteString("  while (($#)); do\n")
	rc.WriteString("    case \"$1\" in\n")
	rc.WriteString("      -n) shift ;;\n")
	rc.WriteString("      cur) cur=${cur_} ;;\n")
	rc.WriteString("      prev) prev=${prev_} ;;\n")
	rc.WriteString("      words) words=(\"${words_[@]}\") ;;\n")
	rc.WriteString("      cword) cword=${cword_} ;;\n")
	rc.WriteString("    esac\n")
	rc.WriteString("    shift\n")
	rc.WriteString("  done\n")
	rc.WriteString("}\n")
	rc.WriteString("_filedir() {\n")
	rc.WriteString("  if [[ \"${1:-}\" == \"-d\" ]]; then\n")
	rc.WriteString("    COMPREPLY=( $(compgen -d -- \"${cur}\") )\n")
	rc.WriteString("    return 0\n")
	rc.WriteString("  fi\n")
	rc.WriteString("  COMPREPLY=( $(compgen -f -- \"${cur}\") )\n")
	rc.WriteString("}\n")
	rc.WriteString(". " + kubectlCompletion + "\n")
	rc.WriteString("unset -f command_not_found_handle 2>/dev/null || true\n")
	rc.WriteString("command_not_found_handle() {\n")
	rc.WriteString("  echo \"ck-train: $1 ist im Terminal nicht verfuegbar\" >&2\n")
	rc.WriteString("  return 127\n")
	rc.WriteString("}\n")

	if err := os.WriteFile(rcPath, rc.Bytes(), 0o600); err != nil {
		return "", fmt.Errorf("terminal rc schreiben: %w", err)
	}

	return rcPath, nil
}

func timeNow() time.Time {
	return time.Now().Add(2 * time.Second)
}

func requestScheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

func normalizePort(port string, scheme string) string {
	if port != "" {
		return port
	}
	if strings.EqualFold(scheme, "https") {
		return "443"
	}
	return "80"
}

func splitHostPortWithDefault(hostPort string, scheme string) (string, string) {
	host, port, err := net.SplitHostPort(hostPort)
	if err == nil {
		return strings.ToLower(strings.Trim(host, "[]")), normalizePort(port, scheme)
	}
	return strings.ToLower(strings.Trim(hostPort, "[]")), normalizePort("", scheme)
}

func isLoopbackHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func supportsRestrictedEditorMode(editorBinary string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	output, err := exec.CommandContext(ctx, editorBinary, "--help").CombinedOutput()
	if err != nil && len(output) == 0 {
		return false
	}
	help := strings.ToLower(string(output))
	return strings.Contains(help, "-z") || strings.Contains(help, "restricted")
}

func writeLSWrapper(path string, lsBinary string) error {
	script := fmt.Sprintf(`#!/bin/bash
set -euo pipefail
for arg in "$@"; do
	case "$arg" in
		-*) ;;
		.|"") ;;
		*)
			echo "ls: nur aktuelles Sandbox-Verzeichnis erlaubt" >&2
			exit 2
			;;
	esac
done
exec %q "$@"
`, lsBinary)

	//nolint:gosec // wrapper script must be executable by the current user.
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		return fmt.Errorf("wrapper fuer ls schreiben: %w", err)
	}

	return nil
}

func writeKubectlWrapper(path string, kubectlBinary string) error {
	script := fmt.Sprintf(`#!/bin/bash
set -euo pipefail
if [[ "${1:-}" == "__complete" || "${1:-}" == "__completeNoDesc" ]]; then
	exec %q "$@" 2>/dev/null
fi
exec %q "$@"
`, kubectlBinary, kubectlBinary)

	//nolint:gosec // wrapper script must be executable by the current user.
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		return fmt.Errorf("wrapper fuer kubectl schreiben: %w", err)
	}

	return nil
}

func writeTeeWrapper(path string, teeBinary string) error {
	script := fmt.Sprintf(`#!/bin/bash
set -euo pipefail
if [[ "$#" -ne 1 ]]; then
	echo "tee: genau ein Dateiname ohne Pfad erlaubt" >&2
	exit 2
fi

target="$1"
case "$target" in
	""|"."|".."|*/*|*..*|-*)
		echo "tee: nur Dateien im aktuellen Sandbox-Verzeichnis erlaubt" >&2
		exit 2
		;;
esac

exec %q "$@"
`, teeBinary)

	//nolint:gosec // wrapper script must be executable by the current user.
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		return fmt.Errorf("wrapper fuer tee schreiben: %w", err)
	}

	return nil
}

func writeEditorWrapper(path string, editorBinary string) error {
	script := fmt.Sprintf(`#!/bin/bash
set -euo pipefail
for arg in "$@"; do
	case "$arg" in
		-*) ;;
		.|"") ;;
		*/*|*..*)
			echo "${0##*/}: nur Dateien im aktuellen Sandbox-Verzeichnis erlaubt" >&2
			exit 2
			;;
	esac
done
exec %q -Z "$@"
`, editorBinary)

	//nolint:gosec // wrapper script must be executable by the current user.
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		return fmt.Errorf("wrapper fuer editor schreiben: %w", err)
	}

	return nil
}

func writeGitWrapper(path string) error {
	script := `#!/bin/bash
set -euo pipefail
if [[ "${1:-}" == "config" && "${2:-}" == "--get" && "${3:-}" == "core.editor" ]]; then
	exit 0
fi
echo "git: command ist im ck-train Terminal nicht erlaubt" >&2
exit 127
`

	//nolint:gosec // wrapper script must be executable by the current user.
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		return fmt.Errorf("wrapper fuer git schreiben: %w", err)
	}

	return nil
}

func writeWhoamiWrapper(path string, whoamiBinary string) error {
	script := fmt.Sprintf(`#!/bin/bash
set -euo pipefail
exec %q "$@"
`, whoamiBinary)

	//nolint:gosec // wrapper script must be executable by the current user.
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		return fmt.Errorf("wrapper fuer whoami schreiben: %w", err)
	}

	return nil
}

func newTerminalShellCommand(rcFile string, sandboxDir string, toolPath string, challengeID string) *exec.Cmd {
	// Restricted shell verhindert u.a. "cd" und das Ausfuehren von Pfaden mit Slash.
	// Die erlaubten Tools werden ausschliesslich ueber Wrapper im toolPath bereitgestellt.
	// #nosec G204 -- rcFile is generated by this process in a temp directory.
	shell := exec.Command("/bin/bash", "--restricted", "--noprofile", "--rcfile", rcFile, "-i")
	shell.Dir = sandboxDir
	// Ausschliesslich erlaubte Wrapper-Kommandos im PATH.
	shell.Env = terminalShellEnv(sandboxDir, toolPath, challengeID)

	return shell
}

func terminalShellEnv(sandboxDir string, toolPath string, challengeID string) []string {
	env := []string{
		"PATH=" + toolPath,
		"PS1=ck-train> ",
		"HOME=" + sandboxDir,
		"TERM_PROGRAM=ck-train",
		"KUBECTL_ACTIVE_HELP=0",
		"CK_TRAIN_CHALLENGE_ID=" + challengeID,
	}

	if term := os.Getenv("TERM"); term != "" {
		env = append(env, "TERM="+term)
	}
	if lang := os.Getenv("LANG"); lang != "" {
		env = append(env, "LANG="+lang)
	}
	if lcAll := os.Getenv("LC_ALL"); lcAll != "" {
		env = append(env, "LC_ALL="+lcAll)
	}
	if kubeconfig := os.Getenv("KUBECONFIG"); kubeconfig != "" {
		env = append(env, "KUBECONFIG="+kubeconfig)
	}

	return env
}

func formatTerminalInputForLog(input string) string {
	return strconv.QuoteToASCII(input)
}

func sanitizeKubectlCompletionScript(script string) string {
	replacer := strings.NewReplacer(
		"&>/dev/null 2>&1", "",
		"&> /dev/null 2>&1", "",
		"&>/dev/null", "",
		"&> /dev/null", "",
		">/dev/null 2>&1", "",
		"> /dev/null 2>&1", "",
		"2>/dev/null", "",
		"2> /dev/null", "",
		">/dev/null", "",
		"> /dev/null", "",
	)

	return replacer.Replace(script)
}
