package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/PeterKopa/ck-train/internal/kube"
	"github.com/creack/pty"
	"github.com/gorilla/websocket"
)

type terminalMessage struct {
	Type string `json:"type"`
	Data string `json:"data,omitempty"`
	Cols uint16 `json:"cols,omitempty"`
	Rows uint16 `json:"rows,omitempty"`
}

type terminalFrame struct {
	messageType int
	data        []byte
}

const (
	maxConcurrentTerminals = 5
	wsMaxMessageSize       = 64 * 1024 // 64 KiB
	ptyMaxCols             = 500
	ptyMaxRows             = 250
	terminalWriteQueueSize = 64
)

// Terminal session timeouts and buffering are package variables so the local
// test suite can exercise heartbeat, setup, and teardown behavior quickly.
var (
	terminalWriteTimeout        = 5 * time.Second
	terminalControlWriteTimeout = 2 * time.Second
	terminalPongWait            = 60 * time.Second
	terminalPingInterval        = 20 * time.Second
	terminalShellWaitTimeout    = 2 * time.Second
	terminalDrainTimeout        = 2 * time.Second
	terminalCommandWaitDelay    = 250 * time.Millisecond
	terminalSetupTimeout        = 10 * time.Second
	terminalInputBuffer         = 32
)

var terminalUpgrader = websocket.Upgrader{
	CheckOrigin:      hasTrustedRequestSource,
	HandshakeTimeout: 5 * time.Second,
}

func isValidWebSocketHandshake(r *http.Request) bool {
	if r.Method != http.MethodGet || !r.ProtoAtLeast(1, 1) {
		return false
	}
	if !websocket.IsWebSocketUpgrade(r) {
		return false
	}
	versions := headerValues(r.Header, "Sec-WebSocket-Version")
	if len(versions) != 1 || trimHTTPWhitespace(versions[0]) != "13" {
		return false
	}
	keys := headerValues(r.Header, "Sec-WebSocket-Key")
	if len(keys) != 1 {
		return false
	}
	key := keys[0]
	if key == "" {
		return false
	}
	decoded, err := base64.StdEncoding.DecodeString(key)
	return err == nil && len(decoded) == 16
}

func trimHTTPWhitespace(value string) string {
	return strings.Trim(value, " \t")
}

func headerValues(h http.Header, name string) []string {
	var values []string
	for key, candidate := range h {
		if strings.EqualFold(key, name) {
			values = append(values, candidate...)
		}
	}
	return values
}

func (s *Server) handleTerminalWS(w http.ResponseWriter, r *http.Request) {
	requestID := ensureRequestID(w, r)
	if !hasTrustedRequestSource(r) {
		writeJSONError(w, r, http.StatusForbidden, "trusted same-origin request required", "operation", "terminal_origin")
		return
	}
	if !isValidWebSocketHandshake(r) {
		w.Header().Set("Upgrade", "websocket")
		writeJSONError(w, r, http.StatusUpgradeRequired, "websocket upgrade required", "operation", "terminal_upgrade")
		return
	}

	challenge, ok := s.challenges.Get(r.PathValue("id"))
	if !ok {
		writeJSONError(w, r, http.StatusNotFound, "challenge not found", "operation", "terminal")
		return
	}

	locale := s.requestLocale(w, r)
	select {
	case s.terminalSem <- struct{}{}:
	default:
		writeJSONError(w, r, http.StatusServiceUnavailable, "too many active terminal sessions", "operation", "terminal")
		return
	}

	var (
		cleanupOnce sync.Once
		cleanupDone = make(chan struct{})
		target      *kube.Target
		toolPath    string
		sandboxDir  string
		rcFile      string
		conn        *websocket.Conn
		ptmx        *os.File
		shell       *exec.Cmd
		shellDone   chan struct{}
		stopCh      chan struct{}
		endingCh    chan struct{}
		endingOnce  sync.Once
	)

	markEnding := func() {
		endingOnce.Do(func() {
			if endingCh != nil {
				close(endingCh)
			}
		})
	}

	cleanup := func(sendClose bool) {
		cleanupOnce.Do(func() {
			defer close(cleanupDone)
			markEnding()
			if stopCh != nil {
				close(stopCh)
			}
			if ptmx != nil {
				if err := ptmx.Close(); err != nil {
					slog.Debug("terminal pty close failed", "requestId", requestID, "challenge", challenge.Metadata.ID)
				}
			}
			if shell != nil && shell.Process != nil {
				if err := shell.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
					slog.Debug("terminal shell kill failed", "requestId", requestID, "challenge", challenge.Metadata.ID)
				}
			}
			if conn != nil {
				if sendClose {
					deadline := time.Now().Add(terminalControlWriteTimeout)
					if err := conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "session ended"), deadline); err != nil {
						slog.Debug("terminal ws close control failed", "requestId", requestID, "challenge", challenge.Metadata.ID)
					}
				}
				if err := conn.Close(); err != nil {
					slog.Debug("terminal ws close failed", "requestId", requestID, "challenge", challenge.Metadata.ID)
				}
			}
			if shellDone != nil {
				select {
				case <-shellDone:
				case <-time.After(terminalShellWaitTimeout):
					slog.Debug("terminal shell reap timeout", "requestId", requestID, "challenge", challenge.Metadata.ID)
				}
			}
			if target != nil {
				if err := target.Close(); err != nil {
					slog.Debug("terminal target cleanup failed", "requestId", requestID, "challenge", challenge.Metadata.ID)
				}
			}
			if toolPath != "" {
				if err := os.RemoveAll(toolPath); err != nil {
					slog.Debug("terminal tool cleanup failed", "requestId", requestID, "challenge", challenge.Metadata.ID)
				}
			}
			if sandboxDir != "" {
				if err := os.RemoveAll(sandboxDir); err != nil {
					slog.Debug("terminal sandbox cleanup failed", "requestId", requestID, "challenge", challenge.Metadata.ID)
				}
			}
			<-s.terminalSem
		})
	}
	defer cleanup(false)

	setupCtx, cancelSetup := context.WithTimeout(r.Context(), terminalSetupTimeout)
	defer cancelSetup()

	target, err := s.acquireTarget(setupCtx)
	if err != nil {
		attrs := append([]any{"operation", "terminal_target", "challenge", challenge.Metadata.ID}, safeErrorAttrs(err)...)
		writeJSONError(w, r, http.StatusBadGateway, "terminal setup failed", attrs...)
		return
	}

	toolPath, err = buildTerminalToolPathContext(setupCtx, target.KubeconfigPath)
	if err != nil {
		errorAttrs := safeErrorAttrs(err)
		logArgs := append([]any{"requestId", requestID, "challenge", challenge.Metadata.ID}, errorAttrs...)
		slog.Error("terminal tool path failed", logArgs...)
		attrs := append([]any{"operation", "terminal_tools", "challenge", challenge.Metadata.ID}, errorAttrs...)
		writeJSONError(w, r, http.StatusInternalServerError, "terminal setup failed", attrs...)
		return
	}

	rcFile, err = buildTerminalRC(setupCtx, toolPath, target.KubeconfigPath)
	if err != nil {
		errorAttrs := safeErrorAttrs(err)
		logArgs := append([]any{"requestId", requestID, "challenge", challenge.Metadata.ID}, errorAttrs...)
		slog.Error("terminal rc failed", logArgs...)
		attrs := append([]any{"operation", "terminal_rc", "challenge", challenge.Metadata.ID}, errorAttrs...)
		writeJSONError(w, r, http.StatusInternalServerError, "terminal setup failed", attrs...)
		return
	}

	if err := setupCtx.Err(); err != nil {
		errorAttrs := safeErrorAttrs(err)
		logArgs := append([]any{"requestId", requestID, "challenge", challenge.Metadata.ID}, errorAttrs...)
		slog.Error("terminal sandbox failed", logArgs...)
		attrs := append([]any{"operation", "terminal_sandbox", "challenge", challenge.Metadata.ID}, errorAttrs...)
		writeJSONError(w, r, http.StatusInternalServerError, "terminal setup failed", attrs...)
		return
	}

	sandboxDir, err = os.MkdirTemp("", "ck-train-shell-")
	if err != nil {
		errorAttrs := safeErrorAttrs(err)
		logArgs := append([]any{"requestId", requestID, "challenge", challenge.Metadata.ID}, errorAttrs...)
		slog.Error("terminal sandbox failed", logArgs...)
		attrs := append([]any{"operation", "terminal_sandbox", "challenge", challenge.Metadata.ID}, errorAttrs...)
		writeJSONError(w, r, http.StatusInternalServerError, "terminal setup failed", attrs...)
		return
	}

	if err := setupCtx.Err(); err != nil {
		errorAttrs := safeErrorAttrs(err)
		logArgs := append([]any{"requestId", requestID, "challenge", challenge.Metadata.ID}, errorAttrs...)
		slog.Error("terminal sandbox failed", logArgs...)
		attrs := append([]any{"operation", "terminal_sandbox", "challenge", challenge.Metadata.ID}, errorAttrs...)
		writeJSONError(w, r, http.StatusInternalServerError, "terminal setup failed", attrs...)
		return
	}

	responseHeader := w.Header().Clone()
	if responseHeader == nil {
		responseHeader = make(http.Header)
	}
	responseHeader.Set(requestIDHeader, requestID)
	conn, err = terminalUpgrader.Upgrade(w, r, responseHeader)
	if err != nil {
		logArgs := append([]any{"requestId", requestID, "challenge", challenge.Metadata.ID}, safeErrorAttrs(err)...)
		slog.Error("terminal ws upgrade failed", logArgs...)
		return
	}
	conn.SetReadLimit(wsMaxMessageSize)

	shell = newTerminalShellCommand(rcFile, sandboxDir, toolPath, challenge.Metadata.ID, target.KubeconfigPath)
	ptmx, err = pty.Start(shell)
	if err != nil {
		logArgs := append([]any{"requestId", requestID, "challenge", challenge.Metadata.ID}, safeErrorAttrs(err)...)
		slog.Error("terminal pty start failed", logArgs...)
		writeTerminalSetupError(conn, "Terminal-Setup fehlgeschlagen. Bitte pruefe die Cluster-Konfiguration und versuche es erneut.")
		cleanup(true)
		return
	}

	// Cleanup is registered before the greeting and handles all teardown paths.
	stopCh = make(chan struct{})
	endingCh = make(chan struct{})
	shellDone = make(chan struct{})
	writeCh := make(chan terminalFrame, terminalWriteQueueSize)
	inputCh := make(chan []byte, terminalInputBuffer)
	writerDrainCh := make(chan struct{})
	writerDone := make(chan struct{})
	ptyReaderDone := make(chan struct{})
	normalExitCh := make(chan struct{})
	normalExitOnce := sync.Once{}
	signalNormalExit := func() {
		normalExitOnce.Do(func() {
			close(normalExitCh)
		})
	}

	slog.Info("terminal session started", "requestId", requestID, "challenge", challenge.Metadata.ID, "sandbox", sandboxDir)

	go func() {
		defer close(writerDone)
		writeFrame := func(frame terminalFrame) bool {
			if err := conn.SetWriteDeadline(time.Now().Add(terminalWriteTimeout)); err != nil {
				slog.Debug("terminal ws write deadline failed", "requestId", requestID, "challenge", challenge.Metadata.ID)
				cleanup(false)
				return false
			}
			if err := conn.WriteMessage(frame.messageType, frame.data); err != nil {
				slog.Debug("terminal ws write failed", "requestId", requestID, "challenge", challenge.Metadata.ID)
				cleanup(false)
				return false
			}
			return true
		}
		for {
			select {
			case <-stopCh:
				return
			case <-writerDrainCh:
				for {
					select {
					case frame := <-writeCh:
						if !writeFrame(frame) {
							return
						}
					default:
						return
					}
				}
			case frame := <-writeCh:
				if !writeFrame(frame) {
					return
				}
			}
		}
	}()

	go func() {
		if waitErr := shell.Wait(); waitErr != nil {
			slog.Debug("terminal shell wait failed", "requestId", requestID, "challenge", challenge.Metadata.ID)
		}
		close(shellDone)
		select {
		case <-stopCh:
			return
		default:
		}
		signalNormalExit()
	}()

	greetings := []string{
		"[ck-train] Terminal aktiv. Erlaubte Tools: kubectl, vim (oder vi als Fallback), ls (nur Sandbox).\r\n",
		"[ck-train] kubectl nutzt eine eigene Trainings-Kubeconfig fuer dieses Cluster; Kontext-, Endpunkt-, TLS- und Credential-Overrides sowie konfigurationsaendernde Befehle sind gesperrt.\r\n",
		"[ck-train] Tipp: Dateien speichern mit '... | tee datei.yaml' (Redirect > ist in rbash gesperrt).\r\n",
		"[ck-train] TAB-Completion fuer Kommandos und kubectl ist aktiviert.\r\n",
		"[ck-train] Session startet in leerer Sandbox: " + sandboxDir + "\r\n",
		"[ck-train] Die Shell-Funktionen (rbash, Wrapper, Vim-Restricted) sind Lernkontrollen und keine Betriebssystem-Isolation; die Session laeuft unter demselben Benutzer wie der Server.\r\n\r\n",
	}
	if locale.active == "en" {
		greetings = []string{
			"[ck-train] Terminal ready. Available tools include kubectl, vim (or vi) and ls (sandbox only).\r\n",
			"[ck-train] kubectl uses a dedicated training kubeconfig. Context, endpoint, TLS and credential overrides and configuration changes are blocked.\r\n",
			"[ck-train] Save files with '... | tee file.yaml'. Restricted bash blocks > redirection.\r\n",
			"[ck-train] Press Tab to complete commands and kubectl arguments.\r\n",
			"[ck-train] Session starts in an empty sandbox: " + sandboxDir + "\r\n",
			"[ck-train] The shell restrictions are learning aids. They provide no OS isolation. This session runs as the same user as the server.\r\n\r\n",
		}
	}
	for _, line := range greetings {
		select {
		case writeCh <- terminalFrame{messageType: websocket.TextMessage, data: []byte(line)}:
		case <-stopCh:
			return
		}
	}

	go func() {
		defer close(ptyReaderDone)
		buf := make([]byte, 4096)
		for {
			n, readErr := ptmx.Read(buf)
			if n > 0 {
				chunk := make([]byte, n)
				copy(chunk, buf[:n])
				select {
				case writeCh <- terminalFrame{messageType: websocket.BinaryMessage, data: chunk}:
				case <-stopCh:
					return
				}
			}
			if readErr != nil {
				select {
				case <-stopCh:
					return
				default:
				}
				signalNormalExit()
				return
			}
		}
	}()

	go func() {
		ending := false
		endingSignal := endingCh
		for {
			if ending {
				select {
				case <-stopCh:
					return
				case <-inputCh:
					continue
				}
			}
			select {
			case <-stopCh:
				return
			case <-endingSignal:
				ending = true
				endingSignal = nil
			case data := <-inputCh:
				select {
				case <-endingSignal:
					ending = true
					endingSignal = nil
					continue
				default:
				}
				if _, err := ptmx.Write(data); err != nil {
					select {
					case <-stopCh:
						return
					case <-endingSignal:
						ending = true
						endingSignal = nil
						continue
					default:
					}
					select {
					case <-endingCh:
						ending = true
						endingSignal = nil
						continue
					default:
					}
					slog.Debug("terminal pty write failed", "requestId", requestID, "challenge", challenge.Metadata.ID)
					cleanup(false)
					return
				}
			}
		}
	}()

	if terminalPongWait > 0 {
		if err := conn.SetReadDeadline(time.Now().Add(terminalPongWait)); err != nil {
			slog.Debug("terminal ws read deadline failed", "requestId", requestID, "challenge", challenge.Metadata.ID)
		}
		conn.SetPongHandler(func(string) error {
			return conn.SetReadDeadline(time.Now().Add(terminalPongWait))
		})
	}

	if terminalPingInterval > 0 {
		go func() {
			ticker := time.NewTicker(terminalPingInterval)
			defer ticker.Stop()
			for {
				select {
				case <-endingCh:
					return
				case <-stopCh:
					return
				case <-ticker.C:
					deadline := time.Now().Add(terminalControlWriteTimeout)
					if err := conn.WriteControl(websocket.PingMessage, nil, deadline); err != nil {
						slog.Debug("terminal ws ping failed", "requestId", requestID, "challenge", challenge.Metadata.ID)
						cleanup(false)
						return
					}
				}
			}
		}()
	}

	go func() {
		select {
		case <-normalExitCh:
		case <-stopCh:
			return
		}
		markEnding()
		drainDeadline := time.Now().Add(terminalDrainTimeout)
		logDrainTimeout := func() {
			slog.Debug("terminal drain timeout", "requestId", requestID, "challenge", challenge.Metadata.ID)
			cleanup(false)
		}

		completed, stopped := waitForTerminalDrain(drainDeadline, ptyReaderDone, stopCh)
		if stopped {
			return
		}
		if !completed {
			logDrainTimeout()
			return
		}
		close(writerDrainCh)
		completed, stopped = waitForTerminalDrain(drainDeadline, writerDone, stopCh)
		if stopped {
			return
		}
		if !completed {
			logDrainTimeout()
			return
		}
		cleanup(true)
	}()

	for {
		_, payload, readErr := conn.ReadMessage()
		if readErr != nil {
			slog.Debug("terminal ws closed", "requestId", requestID, "challenge", challenge.Metadata.ID)
			select {
			case <-endingCh:
				waitBound := terminalDrainTimeout + terminalShellWaitTimeout + terminalControlWriteTimeout + time.Second
				if waitBound <= 0 {
					waitBound = time.Second
				}
				timer := time.NewTimer(waitBound)
				select {
				case <-cleanupDone:
				case <-timer.C:
					slog.Debug("terminal drain timeout", "requestId", requestID, "challenge", challenge.Metadata.ID)
					cleanup(false)
				}
				timer.Stop()
				return
			default:
				cleanup(false)
				return
			}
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
			select {
			case <-endingCh:
				continue
			case <-stopCh:
				return
			default:
			}
			slog.Debug("terminal input",
				"requestId", requestID,
				"challenge", challenge.Metadata.ID,
				"bytes", len(msg.Data),
			)
			select {
			case <-endingCh:
				continue
			case <-stopCh:
				return
			default:
			}
			select {
			case inputCh <- []byte(msg.Data):
			case <-endingCh:
				continue
			case <-stopCh:
				return
			default:
				slog.Warn("terminal input queue overflow",
					"requestId", requestID,
					"challenge", challenge.Metadata.ID,
					"bytes", len(msg.Data),
					"queueCapacity", terminalInputBuffer,
				)
				cleanup(true)
				return
			}
		case "resize":
			if msg.Cols == 0 || msg.Rows == 0 {
				continue
			}
			select {
			case <-endingCh:
				continue
			case <-stopCh:
				return
			default:
			}
			cols, rows := clampPTYSize(msg.Cols, msg.Rows)
			if err := pty.Setsize(ptmx, &pty.Winsize{Cols: cols, Rows: rows}); err != nil {
				slog.Debug("terminal pty resize failed", "requestId", requestID, "challenge", challenge.Metadata.ID)
			}
		}
	}
}

func writeTerminalSetupError(conn *websocket.Conn, message string) {
	if conn == nil {
		return
	}
	_ = conn.SetWriteDeadline(time.Now().Add(terminalWriteTimeout))
	_ = conn.WriteMessage(websocket.TextMessage, []byte("[ck-train] "+message+"\r\n"))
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

func buildTerminalToolPath(kubeconfigPath string) (string, error) {
	return buildTerminalToolPathContext(context.Background(), kubeconfigPath)
}

func buildTerminalToolPathContext(ctx context.Context, kubeconfigPath string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if strings.TrimSpace(kubeconfigPath) == "" {
		return "", fmt.Errorf("Trainings-Kubeconfig fehlt")
	}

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
	if err := writeKubectlWrapper(filepath.Join(toolDir, "kubectl"), kubectlBinary, kubeconfigPath); err != nil {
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

	if err := ctx.Err(); err != nil {
		return "", err
	}
	editorBinary, editorName, err := resolveEditorBinaryContext(ctx)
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

	if err := ctx.Err(); err != nil {
		return "", err
	}
	cleanup = false
	return toolDir, nil
}

func resolveEditorBinary() (string, string, error) {
	return resolveEditorBinaryContext(context.Background())
}

func resolveEditorBinaryContext(ctx context.Context) (string, string, error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	binary, err := exec.LookPath("vim")
	if err == nil {
		return binary, "vim", nil
	}

	binary, viErr := exec.LookPath("vi")
	if viErr == nil {
		if !supportsRestrictedEditorModeContext(ctx, binary) {
			if err := ctx.Err(); err != nil {
				return "", "", err
			}
			return "", "", fmt.Errorf("vi gefunden, aber ohne Restricted-Mode (-Z) Unterstuetzung")
		}
		return binary, "vi", nil
	}

	return "", "", fmt.Errorf("weder vim noch vi gefunden")
}

func buildTerminalRC(ctx context.Context, toolDir string, kubeconfigPath string) (string, error) {
	if strings.TrimSpace(kubeconfigPath) == "" {
		return "", fmt.Errorf("Trainings-Kubeconfig fehlt")
	}

	kubectlCompletion := filepath.Join(toolDir, "kubectl-completion.bash")
	completionCtx, cancel := terminalCommandContext(ctx, 3*time.Second)
	defer cancel()

	kubectlBinary, err := exec.LookPath("kubectl")
	if err != nil {
		return "", fmt.Errorf("kubectl completion erzeugen: kubectl nicht gefunden")
	}
	//nolint:gosec // kubectl path resolved via exec.LookPath and args are controlled.
	completionCommand := exec.CommandContext(completionCtx, kubectlBinary, "--kubeconfig", kubeconfigPath, "completion", "bash")
	completionCommand.Env = terminalKubectlEnv(kubeconfigPath)
	completionCommand.WaitDelay = terminalCommandWaitDelay
	output, err := completionCommand.Output()
	if err != nil {
		if errors.Is(completionCtx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("kubectl completion erzeugen: timeout nach %s", 3*time.Second)
		}
		return "", fmt.Errorf("kubectl completion erzeugen fehlgeschlagen")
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

func terminalCommandContext(ctx context.Context, max time.Duration) (context.Context, context.CancelFunc) {
	base := max
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < base {
			base = remaining
		}
	}
	budget := base - terminalCommandWaitDelay
	if budget < 0 {
		budget = 0
	}
	return context.WithTimeout(ctx, budget)
}

func waitForTerminalDrain(deadline time.Time, done <-chan struct{}, stopCh <-chan struct{}) (completed bool, stopped bool) {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return false, false
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-done:
		if !time.Now().Before(deadline) {
			return false, false
		}
		return true, false
	case <-stopCh:
		return false, true
	case <-timer.C:
		return false, false
	}
}

func supportsRestrictedEditorModeContext(ctx context.Context, editorBinary string) bool {
	if err := ctx.Err(); err != nil {
		return false
	}
	probeCtx, cancel := terminalCommandContext(ctx, 2*time.Second)
	defer cancel()

	probeCommand := exec.CommandContext(probeCtx, editorBinary, "--help")
	probeCommand.WaitDelay = terminalCommandWaitDelay
	output, err := probeCommand.CombinedOutput()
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

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func terminalKubectlEnv(kubeconfigPath string) []string {
	return kube.KubectlEnv(kubeconfigPath)
}

func writeKubectlWrapper(path string, kubectlBinary string, kubeconfigPath string) error {
	if strings.TrimSpace(kubectlBinary) == "" || strings.TrimSpace(kubeconfigPath) == "" {
		return fmt.Errorf("wrapper fuer kubectl braucht kubectl und Trainings-Kubeconfig")
	}

	script := fmt.Sprintf(`#!/bin/bash
set -euo pipefail
kubectl_bin=%s
kubeconfig=%s

reject() {
	echo "kubectl: $1" >&2
	exit 2
}

if [[ -z "$kubeconfig" ]]; then
	reject "Trainings-Kubeconfig fehlt"
fi

is_protected_long_name() {
	local name="$1"
	name="${name//_/-}"
	case "$name" in
		kubeconfig|kuberc|context|cluster|server|user|token|username|password|certificate-authority|client-certificate|client-key|insecure-skip-tls-verify|tls-server-name|proxy-url|as|as-group|as-uid|as-user-extra|auth-provider|config)
			return 0
			;;
	esac
	return 1
}

shorthand_takes_value() {
	local command="$1"
	local flag="$2"
	case "$flag" in
		n|o|v|c|l|k|L)
			return 0
			;;
		f)
			if [[ -z "$command" ]]; then
				return 1
			fi
			case "$command" in
				apply|create|delete|replace|diff|patch|get|describe|label|annotate|taint|expose|scale|autoscale|set|wait|rollout|edit|debug|auth|convert|certificate|exec)
					return 0
					;;
			esac
			return 1
			;;
		p)
			case "$command" in
				patch|proxy)
					return 0
					;;
			esac
			return 1
			;;
		u|w|P)
			if [[ "$command" == "proxy" ]]; then
				return 0
			fi
			return 1
			;;
	esac
	return 1
}

shorthand_is_boolean() {
	local command="$1"
	local flag="$2"
	case "$flag" in
		h|i|t|A|R|q)
			return 0
			;;
		f)
			if [[ "$command" == "logs" ]]; then
				return 0
			fi
			return 1
			;;
		p)
			if [[ "$command" == "logs" ]]; then
				return 0
			fi
			return 1
			;;
		w)
			case "$command" in
				get|rollout)
					return 0
					;;
			esac
			return 1
			;;
	esac
	return 1
}

scan_shorthand_group() {
	local command="$1"
	local shorthands="${2#-}"
	local char
	local rest
	shorthand_protected=0
	shorthand_skip_next=0
	shorthand_ambiguous=0
	while [[ -n "$shorthands" ]]; do
		char="${shorthands:0:1}"
		if [[ "$char" == "s" ]]; then
			shorthand_protected=1
			return 0
		fi
		if shorthand_takes_value "$command" "$char"; then
			rest="${shorthands:1}"
			if [[ -z "$rest" ]]; then
				shorthand_skip_next=1
			fi
			return 0
		fi
		if shorthand_is_boolean "$command" "$char"; then
			rest="${shorthands:1}"
			if [[ "$rest" == "="* ]]; then
				return 0
			fi
			shorthands="$rest"
			continue
		fi
		shorthand_ambiguous=1
		return 0
	done
	return 0
}

flag_arity() {
	local arg="$1"
	local command="${2:-}"
	local raw="$arg"
	local has_eq=0
	if [[ "$raw" == *=* ]]; then
		has_eq=1
		raw="${raw%%%%=*}"
	fi

	local single=0
	if [[ "$raw" == --* ]]; then
		raw="${raw#--}"
	elif [[ "$raw" == -* ]]; then
		raw="${raw#-}"
		single=1
	else
		echo unknown
		return 0
	fi
	raw="${raw//_/-}"

	case "$raw" in
		"")
			echo unknown
			return 0
			;;
		raw)
			if [[ "$command" == "config" ]]; then
				echo novalue
				return 0
			fi
			if [[ -z "$command" ]]; then
				echo unknown
				return 0
			fi
			if [[ $has_eq -eq 1 ]]; then
				echo novalue
			else
				echo value
			fi
			return 0
			;;
		as|as-group|as-uid|as-user-extra|azure-container-registry-config|cache-dir|certificate-authority|chunk-size|client-certificate|client-key|cloud-provider-gce-l7lb-src-cidrs|cloud-provider-gce-lb-src-cidrs|cluster|context|container|default-not-ready-toleration-seconds|default-unreachable-toleration-seconds|field-manager|field-selector|filename|kubeconfig|kuberc|kustomize|label-columns|log-backtrace-at|log-dir|log-file|log-file-max-size|log-flush-frequency|namespace|output|password|profile|profile-output|proxy-url|request-timeout|selector|server|sort-by|stderrthreshold|subresource|template|tls-server-name|token|user|username|v|vmodule)
			if [[ $has_eq -eq 1 ]]; then
				echo novalue
			else
				echo value
			fi
			return 0
			;;
		add-dir-header|all-namespaces|allow-missing-template-keys|alsologtostderr|command|disable-compression|help|ignore-not-found|insecure-skip-tls-verify|logtostderr|match-server-version|no-headers|one-output|output-watch-events|recursive|rm|server-print|show-kind|show-labels|show-managed-fields|skip-headers|skip-log-headers|version|warnings-as-errors|watch|watch-only)
			echo novalue
			return 0
			;;
	esac

	if [[ $single -eq 1 ]]; then
		local first="${raw:0:1}"
		case "$first" in
			n|o|v|c|l|f|k)
				if [[ ${#raw} -gt 1 || $has_eq -eq 1 ]]; then
					echo novalue
				else
					echo value
				fi
				return 0
				;;
			h)
				if [[ "$raw" == "h" || $has_eq -eq 1 ]]; then
					echo novalue
					return 0
				fi
				;;
		esac
	fi

	echo unknown
	return 0
}

command=""
config_subcommand=""
skip_next=0
end_of_flags=0
unknown_leading_option=0
is_completion=0
if [[ "${1:-}" == "__complete" || "${1:-}" == "__completeNoDesc" ]]; then
	is_completion=1
fi
skip_first=0
if [[ $is_completion -eq 1 ]]; then
	skip_first=1
fi

for arg in "$@"; do
	if [[ $skip_first -eq 1 ]]; then
		skip_first=0
		continue
	fi
	if [[ $skip_next -eq 1 ]]; then
		skip_next=0
		continue
	fi
	if [[ -n "$command" && "$command" != "config" ]] || [[ "$command" == "config" && -n "$config_subcommand" ]]; then
		continue
	fi
	if [[ $end_of_flags -eq 0 && "$arg" == "--" ]]; then
		end_of_flags=1
		continue
	fi
	if [[ $end_of_flags -eq 0 && "$arg" == -* ]]; then
		arity="$(flag_arity "$arg" "$command")"
		case "$arity" in
			value)
				skip_next=1
				;;
			novalue)
				;;
			*)
				unknown_leading_option=1
				;;
		esac
		continue
	fi
	if [[ -z "$command" ]]; then
		command="$arg"
	elif [[ "$command" == "config" && -z "$config_subcommand" ]]; then
		config_subcommand="$arg"
	fi
done

scan_skip_next=0
scan_end_of_flags=0
scan_command=""
scan_skip_first=$is_completion
scan_args=("$@")
scan_index=0
scan_count=${#scan_args[@]}
while [[ $scan_index -lt $scan_count ]]; do
	arg="${scan_args[$scan_index]}"
	scan_index=$((scan_index + 1))
	if [[ $scan_skip_first -eq 1 ]]; then
		scan_skip_first=0
		continue
	fi
	if [[ $scan_skip_next -eq 1 ]]; then
		scan_skip_next=0
		continue
	fi
	if [[ $scan_end_of_flags -eq 1 ]]; then
		continue
	fi
	next_arg=""
	if [[ $scan_index -lt $scan_count ]]; then
		next_arg="${scan_args[$scan_index]}"
	fi
	if [[ "$arg" == "--" ]]; then
		scan_end_of_flags=1
		continue
	fi
	case "$arg" in
		--*)
			name="${arg%%%%=*}"
			name="${name#--}"
			name="${name//_/-}"
			if is_protected_long_name "$name"; then
				reject "Konfigurations-, Kontext-, Endpunkt-, TLS- und Credential-Overrides sind nicht erlaubt"
			fi
			if [[ "$arg" != *=* ]]; then
				scan_arity="$(flag_arity "$arg" "$scan_command")"
				case "$scan_arity" in
					value)
						scan_skip_next=1
						;;
					novalue)
						;;
					*)
						if [[ -n "$next_arg" && ( "$next_arg" == "--" || "$next_arg" == -* ) ]]; then
							reject "Mehrdeutige Option ist nicht erlaubt"
						fi
						;;
				esac
			fi
			;;
		-*)
			name="${arg%%%%=*}"
			name="${name#-}"
			name="${name//_/-}"
			if is_protected_long_name "$name"; then
				reject "Konfigurations-, Kontext-, Endpunkt-, TLS- und Credential-Overrides sind nicht erlaubt"
			fi
			scan_shorthand_group "$scan_command" "$arg"
			if [[ $shorthand_ambiguous -eq 1 ]]; then
				reject "Mehrdeutige Option ist nicht erlaubt"
			fi
			if [[ $shorthand_protected -eq 1 ]]; then
				reject "Konfigurations-, Kontext-, Endpunkt-, TLS- und Credential-Overrides sind nicht erlaubt"
			fi
			if [[ $shorthand_skip_next -eq 1 ]]; then
				scan_skip_next=1
			fi
			;;
		*)
			if [[ -z "$scan_command" ]]; then
				scan_command="$arg"
			fi
			;;
	esac
done

if [[ $unknown_leading_option -eq 1 ]]; then
	reject "Option vor dem Befehl ist nicht erlaubt"
fi

if [[ "$command" == "config" ]]; then
	case "${config_subcommand:-}" in
		current-context|get-contexts|get-clusters|get-users|view)
			;;
		*)
			reject "konfigurationsaendernde Befehle sind nicht erlaubt"
			;;
	esac
fi

unset KUBERNETES_MASTER
unset KUBERC
unset KUBECTL_KUBERC
export KUBERC=off
export KUBECTL_KUBERC=false
export KUBECONFIG="$kubeconfig"
if [[ "${1:-}" == "__complete" || "${1:-}" == "__completeNoDesc" ]]; then
	exec "$kubectl_bin" "$@" 2>/dev/null
fi
exec "$kubectl_bin" --kubeconfig "$kubeconfig" "$@"
`, shellQuote(kubectlBinary), shellQuote(kubeconfigPath))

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

func newTerminalShellCommand(rcFile string, sandboxDir string, toolPath string, challengeID string, kubeconfigPath string) *exec.Cmd {
	// Restricted shell verhindert u.a. "cd" und das Ausfuehren von Pfaden mit Slash.
	// Die erlaubten Tools werden ausschliesslich ueber Wrapper im toolPath bereitgestellt.
	// #nosec G204 -- rcFile is generated by this process in a temp directory.
	shell := exec.Command("/bin/bash", "--restricted", "--noprofile", "--rcfile", rcFile, "-i")
	shell.Dir = sandboxDir
	// Ausschliesslich erlaubte Wrapper-Kommandos im PATH.
	shell.Env = terminalShellEnv(sandboxDir, toolPath, challengeID, kubeconfigPath)

	return shell
}

func terminalShellEnv(sandboxDir string, toolPath string, challengeID string, kubeconfigPath string) []string {
	env := []string{
		"PATH=" + toolPath,
		"PS1=ck-train> ",
		"HOME=" + sandboxDir,
		"TERM_PROGRAM=ck-train",
		"KUBECTL_ACTIVE_HELP=0",
		"KUBERC=off",
		"KUBECTL_KUBERC=false",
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
	if kubeconfigPath != "" {
		env = append(env, "KUBECONFIG="+kubeconfigPath)
	}

	return env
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
