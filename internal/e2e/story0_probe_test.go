package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PeterKopa/ck-train/internal/app"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
)

func TestStory0Probe(t *testing.T) {
	repoRoot := os.Getenv("REPO_ROOT")
	if repoRoot == "" {
		repoRoot = "/workspaces/ck-train"
	}
	cluster := os.Getenv("CKTRAIN_KIND_CLUSTER")
	if cluster == "" {
		cluster = "ck-train-kind"
	}
	t.Setenv("CKTRAIN_KIND_CLUSTER", cluster)
	if os.Getenv("KUBECONFIG") == "" {
		t.Setenv("KUBECONFIG", "/home/vscode/.kube/config")
	}
	chromePath := os.Getenv("CHROME_PATH")
	if chromePath == "" {
		chromePath = os.Getenv("CHROME")
	}
	if chromePath == "" {
		t.Fatal("CHROME_PATH is required")
	}
	ns := fmt.Sprintf("ck-train-e2e-s0-ci-%d", time.Now().UnixNano()%1000000)
	root := t.TempDir()
	challengeDir := filepath.Join(root, "basic-workload")
	copyTree(t, filepath.Join(repoRoot, "challenges", "basic-workload"), challengeDir)
	replaceFileContents(t, challengeDir, "exam-basic", ns)

	server, err := app.NewServer(app.Config{Address: "127.0.0.1:0", ChallengesDir: root, ProgressFile: filepath.Join(t.TempDir(), "progress.json")})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var activeMu sync.Mutex
	active := 0
	handler := server.Routes()
	httpSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/challenges/basic-workload/terminal" {
			activeMu.Lock()
			active++
			activeMu.Unlock()
			defer func() { activeMu.Lock(); active--; activeMu.Unlock() }()
		}
		handler.ServeHTTP(w, r)
	})}
	go func() { _ = httpSrv.Serve(listener) }()
	baseURL := "http://" + listener.Addr().String()
	origin := baseURL
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
		cleanup := exec.CommandContext(context.Background(), "kubectl", "delete", "namespace", ns, "--ignore-not-found", "--wait=true", "--timeout=90s")
		out, err := cleanup.CombinedOutput()
		t.Logf("cleanup namespace %s: err=%v out=%s", ns, err, strings.TrimSpace(string(out)))
	}()

	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(chromePath),
		chromedp.Flag("disable-gpu", true),
		chromedp.WindowSize(1280, 900),
	)
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(), opts...)
	defer cancelAlloc()
	ctx0, cancelCtx := chromedp.NewContext(allocCtx)
	defer cancelCtx()

	type recvFrame struct {
		opcode float64
		data   []byte
	}
	var mu sync.Mutex
	var wsCreated, wsClosed []string
	var sentInput strings.Builder
	var recvFrames []recvFrame
	requests := map[network.RequestID]string{}
	finished := map[network.RequestID]bool{}
	if err := chromedp.Listen(ctx0, func(ev any) {
		mu.Lock()
		defer mu.Unlock()
		switch e := ev.(type) {
		case *network.EventWebSocketCreated:
			wsCreated = append(wsCreated, e.URL)
		case *network.EventWebSocketClosed:
			wsClosed = append(wsClosed, "closed")
		case *network.EventWebSocketFrameSent:
			var msg struct{ Type, Data string }
			if json.Unmarshal(e.Response.PayloadData, &msg) == nil && msg.Type == "input" {
				sentInput.WriteString(msg.Data)
			}
		case *network.EventWebSocketFrameReceived:
			recvFrames = append(recvFrames, recvFrame{opcode: e.Response.Opcode, data: append([]byte(nil), e.Response.PayloadData...)})
		case *network.EventRequestWillBeSent:
			if e.Request.Method == "POST" {
				requests[e.RequestID] = e.Request.URL
			}
		case *network.EventLoadingFinished:
			if _, ok := requests[e.RequestID]; ok {
				finished[e.RequestID] = true
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(ctx0, 2*time.Minute)
	defer cancel()
	if err := chromedp.Do(ctx, chromedp.Navigate(baseURL+"/challenges/basic-workload"), chromedp.WaitReady(chromedp.CSS("body"))); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 20*time.Second, "xterm ready", func() (bool, error) {
		v, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`(() => {
			const root = document.getElementById('terminal');
			const status = document.getElementById('terminal-connection-status');
			const ta = root && root.querySelector('textarea.xterm-helper-textarea');
			const hasTerm = typeof term !== 'undefined' && !!term && !!term.buffer && !!term.buffer.active;
			const prompt = hasTerm && Array.from({length: term.buffer.active.length}, (_, i) => term.buffer.active.getLine(i)?.translateToString(true) || '').some(l => l.trim() === 'ck-train>');
			return !!root && !!ta && hasTerm && prompt && status && status.textContent === 'Terminal verbunden' && status.classList.contains('status-success');
		})()`))
		return v, err
	})
	lines := readBuffer(t, ctx)
	prevLines := lines
	t.Logf("xterm ready; fallbackClass=%v", mustEvalProbe[bool](t, ctx, `document.getElementById('terminal').classList.contains('fallback-terminal')`))

	post := func(path string, out any) (int, string) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", origin)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if out != nil {
			if err := json.Unmarshal(body, out); err != nil {
				t.Fatalf("decode %s: %v", path, err)
			}
		}
		return resp.StatusCode, string(body)
	}
	waitNewPOST := func(suffix string, before map[network.RequestID]bool) string {
		_ = post
		var id network.RequestID
		waitCond(t, 15*time.Second, "POST "+suffix, func() (bool, error) {
			mu.Lock()
			defer mu.Unlock()
			for rid, url := range requests {
				if strings.HasSuffix(url, suffix) && finished[rid] && !before[rid] {
					id = rid
					return true, nil
				}
			}
			return false, nil
		})
		res, err := chromedp.Call(ctx, network.GetResponseBody, network.GetResponseBodyParams{RequestID: id})
		if err != nil {
			t.Fatalf("get response body %s: %v", suffix, err)
		}
		return string(res.Body)
	}
	snapshotFinished := func() map[network.RequestID]bool {
		mu.Lock()
		defer mu.Unlock()
		out := make(map[network.RequestID]bool, len(finished))
		for id := range finished {
			out[id] = true
		}
		return out
	}
	clickAndPost := func(selector, suffix string) string {
		before := snapshotFinished()
		if err := chromedp.Do(ctx, chromedp.Click(chromedp.CSS(selector))); err != nil {
			t.Fatalf("click %s: %v", selector, err)
		}
		return waitNewPOST(suffix, before)
	}

	startBody := clickAndPost(`[data-action="start"]`, "/start")
	if strings.TrimSpace(startBody) != `{"ok":true}` {
		t.Fatalf("start body=%q", startBody)
	}
	type verifyResp struct {
		OK      bool `json:"ok"`
		Solved  bool `json:"solved"`
		Results []struct {
			ID     string `json:"id"`
			Passed bool   `json:"passed"`
		} `json:"results"`
	}
	verifyBody := clickAndPost(`[data-action="verify"]`, "/verify")
	var verify verifyResp
	if err := json.Unmarshal([]byte(verifyBody), &verify); err != nil {
		t.Fatalf("decode verify: %v", err)
	}
	passed := 0
	for _, r := range verify.Results {
		if r.Passed {
			passed++
		}
	}
	if verify.Solved || len(verify.Results) != 9 || passed != 1 || verify.Results[0].ID != "namespace-exists" || !verify.Results[0].Passed {
		t.Fatalf("baseline mismatch solved=%v results=%d passed=%d body=%s", verify.Solved, len(verify.Results), passed, verifyBody)
	}
	waitCond(t, 5*time.Second, "baseline render", func() (bool, error) {
		v, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`(() => {
			const status = document.querySelector('#status-box .status-warning');
			const items = Array.from(document.querySelectorAll('#results-list li'));
			return !!status && status.textContent === 'Nicht alle Checks sind bestanden.' && items.length === 9 && items.filter(i => i.classList.contains('pass')).length === 1 && items.filter(i => i.classList.contains('fail')).length === 8;
		})()`))
		return v, err
	})

	if err := chromedp.Do(ctx, chromedp.Click(chromedp.CSS("#terminal"))); err != nil {
		t.Fatal(err)
	}
	waitCond(t, 5*time.Second, "terminal focus", func() (bool, error) {
		v, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`document.activeElement && document.activeElement.matches('textarea.xterm-helper-textarea')`))
		return v, err
	})
	typeProbe := func(keys string) {
		err := chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, target *chromedp.Target) error {
			for _, r := range keys {
				encoded := kb.Encode(r)
				text := ""
				for _, k := range encoded {
					if k.Type == kb.KeyChar {
						text = k.Text
					}
				}
				if r == '\r' || r == '\n' {
					text = "\r"
				}
				for _, k := range encoded {
					if k.Type == kb.KeyChar {
						continue
					}
					params := *k
					if params.Type == input.DispatchKeyEventTypeKeyDown && text != "" {
						params.Text = text
						params.UnmodifiedText = text
					}
					if _, err := chromedp.Call(ctx, input.DispatchKeyEvent, params); err != nil {
						return err
					}
				}
			}
			return nil
		}))
		if err != nil {
			t.Fatal(err)
		}
	}
	waitPrompt := func(prev []string, timeout time.Duration) []string {
		var out []string
		waitCond(t, timeout, "fresh prompt", func() (bool, error) {
			out = readBuffer(t, ctx)
			last := ""
			for i := len(out) - 1; i >= 0; i-- {
				if strings.TrimSpace(out[i]) != "" {
					last = strings.TrimSpace(out[i])
					break
				}
			}
			return last == "ck-train>" && !sameLines(out, prev), nil
		})
		return out
	}
	cmd := "printf 'P%s\\n' ROBE"
	typeProbe(cmd + "\r")
	lines = waitPrompt(prevLines, 10*time.Second)
	prevLines = lines
	if !hasExactLine(lines, "PROBE") {
		t.Fatalf("PROBE missing: tail=%q", lines[max(0, len(lines)-8):])
	}
	typeProbe("ls /\r")
	lines = waitPrompt(prevLines, 10*time.Second)
	prevLines = lines
	typeProbe("printf 'S%s\\n' TATUS_$?\r")
	lines = waitPrompt(prevLines, 10*time.Second)
	prevLines = lines
	if !hasExactLine(lines, "STATUS_2") || !hasContainsLine(lines, "nur aktuelles Sandbox-Verzeichnis erlaubt") {
		t.Fatalf("nonzero probe mismatch: tail=%q", lines[max(0, len(lines)-10):])
	}
	mu.Lock()
	inputText := sentInput.String()
	binaryFrames := 0
	splitSmall := 0
	for _, f := range recvFrames {
		if f.opcode == 2 {
			binaryFrames++
			if len(f.data) <= 2 {
				splitSmall++
			}
		}
	}
	created := append([]string(nil), wsCreated...)
	mu.Unlock()
	if !strings.Contains(inputText, cmd) || !strings.Contains(inputText, "ls /\r") {
		t.Fatalf("real keyboard input not observed on websocket: %q", inputText)
	}
	if len(created) != 1 || binaryFrames == 0 {
		t.Fatalf("ws evidence created=%v binaryFrames=%d", created, binaryFrames)
	}
	t.Logf("xterm automation ok: wsCreated=%v binaryFrames=%d splitSmall=%d inputBytes=%d", created, binaryFrames, splitSmall, len(inputText))

	typeProbe("exit\r")
	waitCond(t, 10*time.Second, "disconnect warning", func() (bool, error) {
		v, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`(() => {
			const s = document.getElementById('terminal-connection-status');
			return !!s && s.classList.contains('status-warning') && s.textContent.includes('Terminal getrennt');
		})()`))
		return v, err
	})
	waitCond(t, 10*time.Second, "terminal handler teardown", func() (bool, error) {
		activeMu.Lock()
		defer activeMu.Unlock()
		return active == 0, nil
	})
	lines = readBuffer(t, ctx)
	if !hasContainsLine(lines, "[ck-train] Session beendet.") {
		t.Fatalf("session end missing: tail=%q", lines[max(0, len(lines)-5):])
	}
	t.Log("STORY0_PROBE_OK")
}

func mustEvalProbe[T any](t *testing.T, ctx context.Context, expr string) T {
	t.Helper()
	v, err := chromedp.Run(ctx, chromedp.Evaluate[T](expr))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func waitCond(t *testing.T, timeout time.Duration, what string, fn func() (bool, error)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		ok, err := fn()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func readBuffer(t *testing.T, ctx context.Context) []string {
	t.Helper()
	lines, err := chromedp.Run(ctx, chromedp.Evaluate[[]string](`(() => {
		if (typeof term === 'undefined' || !term || !term.buffer || !term.buffer.active) return [];
		const b = term.buffer.active;
		const out = [];
		for (let i = 0; i < b.length; i++) out.push(b.getLine(i)?.translateToString(true) || '');
		return out;
	})()`))
	if err != nil {
		t.Fatal(err)
	}
	return lines
}

func sameLines(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func hasExactLine(lines []string, want string) bool {
	for _, l := range lines {
		if strings.TrimSpace(l) == want {
			return true
		}
	}
	return false
}

func hasContainsLine(lines []string, want string) bool {
	for _, l := range lines {
		if strings.Contains(l, want) {
			return true
		}
	}
	return false
}

func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode())
	})
	if err != nil {
		t.Fatal(err)
	}
}

func replaceFileContents(t *testing.T, dir, old, newValue string) {
	t.Helper()
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out := bytes.ReplaceAll(data, []byte(old), []byte(newValue))
		if bytes.Equal(data, out) {
			return nil
		}
		return os.WriteFile(path, out, info.Mode())
	})
	if err != nil {
		t.Fatal(err)
	}
}
