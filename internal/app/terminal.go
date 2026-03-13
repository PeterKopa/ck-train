package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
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

var terminalUpgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		if origin == "" {
			return true
		}

		parsed, err := url.Parse(origin)
		if err != nil {
			return false
		}

		originHost := strings.ToLower(parsed.Hostname())
		requestHost := strings.ToLower(hostOnly(r.Host))

		if originHost == requestHost {
			return true
		}

		if (originHost == "localhost" || originHost == "127.0.0.1" || originHost == "::1") &&
			(requestHost == "localhost" || requestHost == "127.0.0.1" || requestHost == "::1") {
			return true
		}

		return false
	},
}

func (s *Server) handleTerminalWS(w http.ResponseWriter, r *http.Request) {
	challenge, ok := s.challenges.Get(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}

	conn, err := terminalUpgrader.Upgrade(w, r, nil)
	if err != nil {
		slog.Error("terminal ws upgrade", "challenge", challenge.Metadata.ID, "err", err)
		return
	}
	defer conn.Close()

	toolPath, err := buildTerminalToolPath()
	if err != nil {
		slog.Error("terminal tool path", "challenge", challenge.Metadata.ID, "err", err)
		_ = conn.WriteMessage(websocket.TextMessage, []byte("[ck-train] Terminal-Setup fehlgeschlagen: "+err.Error()+"\r\n"))
		return
	}
	defer os.RemoveAll(toolPath)

	rcFile, err := buildTerminalRC(toolPath)
	if err != nil {
		slog.Error("terminal rc build", "challenge", challenge.Metadata.ID, "err", err)
		_ = conn.WriteMessage(websocket.TextMessage, []byte("[ck-train] Terminal-RC fehlgeschlagen: "+err.Error()+"\r\n"))
		return
	}

	sandboxDir, err := os.MkdirTemp("", "ck-train-shell-")
	if err != nil {
		slog.Error("terminal sandbox", "challenge", challenge.Metadata.ID, "err", err)
		_ = conn.WriteMessage(websocket.TextMessage, []byte("[ck-train] Terminal-Sandbox fehlgeschlagen: "+err.Error()+"\r\n"))
		return
	}
	defer os.RemoveAll(sandboxDir)

	// Kein --restricted: rbash blockiert alle Redirects (auch in Completion-Skripten).
	// Sandbox-Sicherheit wird durch eingeschraenkten PATH + Wrapper-Skripte erreicht.
	shell := exec.Command("/bin/bash", "--noprofile", "--rcfile", rcFile, "-i")
	shell.Dir = sandboxDir
	// toolPath kommt zuerst (Wrapper fuer kubectl/ls/vim haben Vorrang),
	// danach System-PATH damit /etc/bash.bashrc (mkdir, sleep, touch, git) funktioniert.
	shell.Env = append(os.Environ(),
		"PATH="+toolPath+":/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"PS1=ck-train> ",
		"HOME="+sandboxDir,
		"CK_TRAIN_CHALLENGE_ID="+challenge.Metadata.ID,
	)

	ptmx, err := pty.Start(shell)
	if err != nil {
		slog.Error("terminal pty start", "challenge", challenge.Metadata.ID, "err", err)
		_ = conn.WriteMessage(websocket.TextMessage, []byte("[ck-train] PTY-Start fehlgeschlagen: "+err.Error()+"\r\n"))
		return
	}
	defer ptmx.Close()

	slog.Info("terminal session started", "challenge", challenge.Metadata.ID, "sandbox", sandboxDir)

	_ = conn.WriteMessage(websocket.TextMessage, []byte("[ck-train] Terminal aktiv. Erlaubte Tools im PATH: kubectl, vim (oder vi als Fallback), ls (nur Sandbox).\r\n"))
	_ = conn.WriteMessage(websocket.TextMessage, []byte("[ck-train] TAB-Completion fuer Kommandos und kubectl ist aktiviert.\r\n"))
	_ = conn.WriteMessage(websocket.TextMessage, []byte("[ck-train] Session startet in leerer Sandbox: "+sandboxDir+"\r\n"))
	_ = conn.WriteMessage(websocket.TextMessage, []byte("[ck-train] Hinweis: vim kann Shell-Escapes; dies ist fuer lokale Trusted-Entwicklung gedacht.\r\n\r\n"))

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
		_ = shell.Wait()
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "session ended"), timeNow())
	}()

	for {
		_, payload, readErr := conn.ReadMessage()
		if readErr != nil {
			slog.Debug("terminal ws closed", "challenge", challenge.Metadata.ID, "err", readErr)
			_ = shell.Process.Kill()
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
			_, _ = ptmx.Write([]byte(msg.Data))
		case "resize":
			if msg.Cols == 0 || msg.Rows == 0 {
				continue
			}
			_ = pty.Setsize(ptmx, &pty.Winsize{Cols: msg.Cols, Rows: msg.Rows})
		}
	}
}

func buildTerminalToolPath() (string, error) {
	toolDir, err := os.MkdirTemp("", "ck-train-tools-")
	if err != nil {
		return "", err
	}

	kubectlBinary, err := exec.LookPath("kubectl")
	if err != nil {
		return "", fmt.Errorf("kubectl nicht gefunden: %w", err)
	}
	if err := os.Symlink(kubectlBinary, filepath.Join(toolDir, "kubectl")); err != nil {
		return "", fmt.Errorf("symlink fuer kubectl: %w", err)
	}

	lsBinary, err := exec.LookPath("ls")
	if err != nil {
		return "", fmt.Errorf("ls nicht gefunden: %w", err)
	}
	if err := writeLSWrapper(filepath.Join(toolDir, "ls"), lsBinary); err != nil {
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

	return toolDir, nil
}

func resolveEditorBinary() (string, string, error) {
	binary, err := exec.LookPath("vim")
	if err == nil {
		return binary, "vim", nil
	}

	binary, viErr := exec.LookPath("vi")
	if viErr == nil {
		return binary, "vi", nil
	}

	return "", "", fmt.Errorf("weder vim noch vi gefunden")
}

func buildTerminalRC(toolDir string) (string, error) {
	kubectlCompletion := filepath.Join(toolDir, "kubectl-completion.bash")
	output, err := exec.Command("kubectl", "completion", "bash").Output()
	if err != nil {
		return "", fmt.Errorf("kubectl completion erzeugen: %w", err)
	}

	if err := os.WriteFile(kubectlCompletion, output, 0o644); err != nil {
		return "", fmt.Errorf("kubectl completion schreiben: %w", err)
	}

	// Bash-completion-Pfad ermitteln (liefert _get_comp_words_by_ref u.a.)
	bashCompletion := ""
	for _, candidate := range []string{
		"/usr/share/bash-completion/bash_completion",
		"/etc/bash_completion",
	} {
		if _, statErr := os.Stat(candidate); statErr == nil {
			bashCompletion = candidate
			break
		}
	}

	rcPath := filepath.Join(toolDir, "shell.rc")
	var rc bytes.Buffer
	rc.WriteString("set -o emacs\n")
	rc.WriteString("bind 'set show-all-if-ambiguous on'\n")
	rc.WriteString("bind 'set completion-ignore-case on'\n")
	if bashCompletion != "" {
		rc.WriteString(". " + bashCompletion + "\n")
	}
	rc.WriteString(". " + kubectlCompletion + "\n")

	if err := os.WriteFile(rcPath, rc.Bytes(), 0o644); err != nil {
		return "", fmt.Errorf("terminal rc schreiben: %w", err)
	}

	return rcPath, nil
}

func timeNow() time.Time {
	return time.Now().Add(2 * time.Second)
}

func hostOnly(hostPort string) string {
	host, _, err := net.SplitHostPort(hostPort)
	if err == nil {
		return strings.Trim(host, "[]")
	}

	return strings.Trim(hostPort, "[]")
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

	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		return fmt.Errorf("wrapper fuer ls schreiben: %w", err)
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
			echo "vim: nur Dateien im aktuellen Sandbox-Verzeichnis erlaubt" >&2
			exit 2
			;;
	esac
done
exec %q -Z "$@"
`, editorBinary)

	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		return fmt.Errorf("wrapper fuer editor schreiben: %w", err)
	}

	return nil
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}
