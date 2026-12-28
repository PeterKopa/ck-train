package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"time"

	"github.com/PeterKopa/ck-train/internal/challenges"
	"github.com/PeterKopa/ck-train/internal/kube"
)

type channelVerifyResponse struct {
	StatusCode int
	Body       []byte
}

type firstHintExpectation struct {
	Title string
	Body  string
}

func (e firstHintExpectation) Present() bool {
	return strings.TrimSpace(e.Title) != "" || strings.TrimSpace(e.Body) != ""
}

type channelEnv struct {
	Channel              string
	BaseURL              string
	Origin               string
	ChallengeID          string
	Namespace            string
	KubeconfigPath       string
	KubectlPath          string
	Browser              sharedBrowser
	RuntimeDir           string
	CaptureStagingParent string
	ArtifactDir          string
	Screenshots          string
	Video                string
	ExpectedChecks       []challenges.Check
	Commands             []command
	ChallengeTitle       string
	ChallengeSummary     string
	Instructions         []string
	HintTitles           []string
	FirstHint            firstHintExpectation
	CaptureLimits        CaptureLimits
	MediaBudget          *suiteMediaBudget
}

type channel interface {
	Start(ctx context.Context, env channelEnv) error
	Execute(ctx context.Context, env channelEnv, cmd command) error
	Verify(ctx context.Context, env channelEnv) (channelVerifyResponse, error)
	Close(ctx context.Context) error
}

type channelFactory func(channelEnv) (channel, error)

type cliChannelOptions struct {
	KubectlPath      string
	HTTPClient       *http.Client
	MaxResponseBytes int64
}

type cliChannel struct {
	kubectlPath      string
	httpClient       *http.Client
	maxResponseBytes int64
}

const defaultMaxChannelResponseBytes = 1 << 20

func newCLIChannel(options cliChannelOptions) *cliChannel {
	maxBytes := options.MaxResponseBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxChannelResponseBytes
	}
	client := options.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &cliChannel{
		kubectlPath:      options.KubectlPath,
		httpClient:       client,
		maxResponseBytes: maxBytes,
	}
}

func (c *cliChannel) Start(ctx context.Context, env channelEnv) error {
	body, err := c.post(ctx, env, "/start")
	if err != nil {
		return err
	}
	return decodeChannelStartResponse(body)
}

func decodeChannelStartResponse(body []byte) error {
	fields, err := decodeStrictJSONObject(body, map[string]struct{}{"ok": {}})
	if err != nil {
		return errors.New("start response is invalid")
	}
	if len(fields) != 1 {
		return errors.New("start response is invalid")
	}
	ok, err := decodeRequiredBool(fields["ok"], "ok")
	if err != nil {
		return errors.New("start response is invalid")
	}
	if !ok {
		return errors.New("start response did not report ok=true")
	}
	return nil
}

func (c *cliChannel) Execute(ctx context.Context, env channelEnv, cmd command) error {
	if strings.TrimSpace(env.KubeconfigPath) == "" {
		return errors.New("suite target kubeconfig is required")
	}
	binary, err := c.resolveKubectl(env)
	if err != nil {
		return err
	}
	args := make([]string, 0, len(cmd.Argv)+2)
	args = append(args, "--kubeconfig", env.KubeconfigPath)
	args = append(args, cmd.Argv...)

	// #nosec G204 -- kubectl path is resolved explicitly and arguments come from the validated command table.
	execCommand := exec.CommandContext(ctx, binary, args...)
	execCommand.Env = kube.KubectlEnv(env.KubeconfigPath)
	stderr := &boundedBuffer{limit: 4096}
	stdout := &boundedBuffer{limit: 4096}
	execCommand.Stdout = stdout
	execCommand.Stderr = stderr
	if err := execCommand.Run(); err != nil {
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			return errors.New("kubectl command timed out")
		case errors.Is(err, context.Canceled):
			return errors.New("kubectl command was canceled")
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return fmt.Errorf("kubectl command failed with exit code %d", exitErr.ExitCode())
		}
		return errors.New("kubectl command could not be started")
	}
	return nil
}

func (c *cliChannel) resolveKubectl(env channelEnv) (string, error) {
	path := c.kubectlPath
	if path == "" {
		path = env.KubectlPath
	}
	if path == "" {
		resolved, err := exec.LookPath("kubectl")
		if err != nil {
			return "", errors.New("kubectl is not available")
		}
		path = resolved
	}
	if strings.TrimSpace(path) == "" {
		return "", errors.New("kubectl is not available")
	}
	return path, nil
}

func (c *cliChannel) Verify(ctx context.Context, env channelEnv) (channelVerifyResponse, error) {
	body, err := c.post(ctx, env, "/verify")
	if err != nil {
		return channelVerifyResponse{}, err
	}
	return channelVerifyResponse{StatusCode: http.StatusOK, Body: body}, nil
}

func (c *cliChannel) Close(context.Context) error {
	return nil
}

func (c *cliChannel) post(ctx context.Context, env channelEnv, suffix string) ([]byte, error) {
	if strings.TrimSpace(env.BaseURL) == "" || strings.TrimSpace(env.Origin) == "" {
		return nil, errors.New("loopback base URL and Origin are required")
	}
	if strings.TrimRight(env.Origin, "/") != strings.TrimRight(env.BaseURL, "/") {
		return nil, errors.New("origin must match the loopback base URL")
	}
	if strings.TrimSpace(env.ChallengeID) == "" {
		return nil, errors.New("challenge id is required")
	}
	endpoint := strings.TrimRight(env.BaseURL, "/") + "/api/challenges/" + url.PathEscape(env.ChallengeID) + suffix
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return nil, errors.New("HTTP request could not be created")
	}
	request.Header.Set("Origin", env.Origin)

	client := *c.httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	response, err := client.Do(request)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, errors.New("HTTP request timed out")
		}
		if errors.Is(err, context.Canceled) {
			return nil, errors.New("HTTP request was canceled")
		}
		return nil, errors.New("HTTP request failed")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		return nil, fmt.Errorf("HTTP request returned status %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, c.maxResponseBytes+1))
	if err != nil {
		return nil, errors.New("HTTP response could not be read")
	}
	if int64(len(body)) > c.maxResponseBytes {
		return nil, errors.New("HTTP response exceeded the size bound")
	}
	if !json.Valid(body) {
		return nil, errors.New("HTTP response is not valid JSON")
	}
	return body, nil
}

func ensureDecoderEOF(decoder *json.Decoder) error {
	var extra any
	err := decoder.Decode(&extra)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return errors.New("trailing JSON value")
	}
	return err
}

type boundedBuffer struct {
	buffer bytes.Buffer
	limit  int
}

func (b *boundedBuffer) Write(data []byte) (int, error) {
	if b.limit <= 0 {
		return len(data), nil
	}
	remaining := b.limit - b.buffer.Len()
	if remaining > 0 {
		if len(data) > remaining {
			_, _ = b.buffer.Write(data[:remaining])
		} else {
			_, _ = b.buffer.Write(data)
		}
	}
	return len(data), nil
}
