package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"time"

	dockertypes "github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"

	"remote/core"
)

const (
	SandboxImage   = "trayline-sandbox"
	sandboxNetwork = "trayline-net"
	dockerHostEnv  = "DOCKER_HOST=tcp://trayline-proxy:2375"
	workspaceMount = "/workspace"
	maxOutputBytes = 1 * 1024 * 1024
)

// ContainerClient abstracts Docker SDK operations for testability.
type ContainerClient interface {
	ContainerCreate(ctx context.Context, config *container.Config, hostConfig *container.HostConfig, networkingConfig *network.NetworkingConfig, containerName string) (container.CreateResponse, error)
	ContainerStart(ctx context.Context, containerID string, options dockertypes.ContainerStartOptions) error
	ContainerLogs(ctx context.Context, containerID string, options dockertypes.ContainerLogsOptions) (io.ReadCloser, error)
	ContainerAttach(ctx context.Context, containerID string, options dockertypes.ContainerAttachOptions) (dockertypes.HijackedResponse, error)
	ContainerStop(ctx context.Context, containerID string, options container.StopOptions) error
	ContainerRemove(ctx context.Context, containerID string, options dockertypes.ContainerRemoveOptions) error
	ContainerInspect(ctx context.Context, containerID string) (dockertypes.ContainerJSON, error)
	ContainerWait(ctx context.Context, containerID string, condition container.WaitCondition) (<-chan container.WaitResponse, <-chan error)
	ContainerKill(ctx context.Context, containerID string, signal string) error
	CopyToContainer(ctx context.Context, containerID string, dstPath string, content io.Reader, options dockertypes.CopyToContainerOptions) error
}

// dockerClientAdapter wraps the real Docker client to implement ContainerClient,
// hiding the ocispec.Platform parameter from ContainerCreate (always nil for our use case).
type dockerClientAdapter struct {
	cli *client.Client
}

func (a *dockerClientAdapter) ContainerCreate(ctx context.Context, cfg *container.Config, hostCfg *container.HostConfig, netCfg *network.NetworkingConfig, containerName string) (container.CreateResponse, error) {
	return a.cli.ContainerCreate(ctx, cfg, hostCfg, netCfg, nil, containerName)
}

func (a *dockerClientAdapter) ContainerStart(ctx context.Context, containerID string, options dockertypes.ContainerStartOptions) error {
	return a.cli.ContainerStart(ctx, containerID, options)
}

func (a *dockerClientAdapter) ContainerLogs(ctx context.Context, containerID string, options dockertypes.ContainerLogsOptions) (io.ReadCloser, error) {
	return a.cli.ContainerLogs(ctx, containerID, options)
}

func (a *dockerClientAdapter) ContainerAttach(ctx context.Context, containerID string, options dockertypes.ContainerAttachOptions) (dockertypes.HijackedResponse, error) {
	return a.cli.ContainerAttach(ctx, containerID, options)
}

func (a *dockerClientAdapter) ContainerStop(ctx context.Context, containerID string, options container.StopOptions) error {
	return a.cli.ContainerStop(ctx, containerID, options)
}

func (a *dockerClientAdapter) ContainerRemove(ctx context.Context, containerID string, options dockertypes.ContainerRemoveOptions) error {
	return a.cli.ContainerRemove(ctx, containerID, options)
}

func (a *dockerClientAdapter) ContainerInspect(ctx context.Context, containerID string) (dockertypes.ContainerJSON, error) {
	return a.cli.ContainerInspect(ctx, containerID)
}

func (a *dockerClientAdapter) ContainerWait(ctx context.Context, containerID string, condition container.WaitCondition) (<-chan container.WaitResponse, <-chan error) {
	return a.cli.ContainerWait(ctx, containerID, condition)
}

func (a *dockerClientAdapter) ContainerKill(ctx context.Context, containerID string, signal string) error {
	return a.cli.ContainerKill(ctx, containerID, signal)
}

func (a *dockerClientAdapter) CopyToContainer(ctx context.Context, containerID string, dstPath string, content io.Reader, options dockertypes.CopyToContainerOptions) error {
	return a.cli.CopyToContainer(ctx, containerID, dstPath, content, options)
}

// NewDockerClient creates a Docker client adapter connected to the daemon via the environment.
func NewDockerClient() (ContainerClient, error) {
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, fmt.Errorf("failed to create docker client: %w", err)
	}
	return &dockerClientAdapter{cli: cli}, nil
}

// pendingItem is a task waiting in the concurrency queue.
type pendingItem struct {
	createdAt  time.Time
	ready      chan struct{}
	cancelled  bool
	dispatched bool
}

// ContainerManager manages agent container lifecycle and enforces concurrency limits.
//
// Task slots and chat slots are separate pools so that a backlog of one-shot
// tasks (e.g. an automated pipeline submitting many RunOneShot calls) can
// never starve out interactive chat sessions, and vice versa.
type ContainerManager struct {
	client ContainerClient
	config *core.Config
	logger *core.Logger

	mu        sync.Mutex
	taskSlots int            // available one-shot task concurrency slots
	pending   []*pendingItem // sorted by createdAt ascending (FIFO), task slots only
	chatSlots int            // available interactive chat session slots
}

// NewContainerManager creates a ContainerManager with the given concurrency limits.
func NewContainerManager(client ContainerClient, config *core.Config, logger *core.Logger) *ContainerManager {
	return &ContainerManager{
		client:    client,
		config:    config,
		logger:    logger,
		taskSlots: config.MaxConcurrentTasks,
		chatSlots: config.MaxChatSessions,
	}
}

// acquireSlot blocks until a task slot is available, respecting FIFO order by createdAt.
// Returns an error if ctx is cancelled before a slot is acquired.
func (m *ContainerManager) acquireSlot(ctx context.Context, createdAt time.Time) error {
	item := &pendingItem{
		createdAt: createdAt,
		ready:     make(chan struct{}),
	}

	m.mu.Lock()
	m.insertPendingSorted(item)
	m.tryDispatch()
	m.mu.Unlock()

	select {
	case <-item.ready:
		return nil
	case <-ctx.Done():
		m.mu.Lock()
		if item.dispatched {
			// Slot was granted while we were cancelling — return it.
			m.taskSlots++
			m.tryDispatch()
			m.mu.Unlock()
		} else {
			item.cancelled = true
			m.mu.Unlock()
		}
		return ctx.Err()
	}
}

// releaseSlot returns a task slot, possibly granting it to a waiting task.
func (m *ContainerManager) releaseSlot() {
	m.mu.Lock()
	m.taskSlots++
	m.tryDispatch()
	m.mu.Unlock()
}

// tryDispatch grants available task slots to the oldest non-cancelled waiting tasks.
// Must be called with m.mu held.
func (m *ContainerManager) tryDispatch() {
	for m.taskSlots > 0 && len(m.pending) > 0 {
		item := m.pending[0]
		m.pending = m.pending[1:]
		if item.cancelled {
			continue
		}
		m.taskSlots--
		item.dispatched = true
		close(item.ready)
	}
}

// insertPendingSorted inserts item into the pending list, maintaining ascending createdAt order.
// Must be called with m.mu held.
func (m *ContainerManager) insertPendingSorted(item *pendingItem) {
	idx := sort.Search(len(m.pending), func(i int) bool {
		return m.pending[i].createdAt.After(item.createdAt)
	})
	m.pending = append(m.pending, nil)
	copy(m.pending[idx+1:], m.pending[idx:])
	m.pending[idx] = item
}

// AvailableSlots returns the number of available one-shot task concurrency slots.
func (m *ContainerManager) AvailableSlots() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.taskSlots
}

// AvailableChatSlots returns the number of available interactive chat session slots.
func (m *ContainerManager) AvailableChatSlots() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.chatSlots
}

// TryAcquireSlot non-blocking acquires one chat session slot, from a pool
// reserved separately from one-shot task slots so a busy task pipeline can't
// starve interactive chat sessions of capacity.
// Returns true if the slot was acquired; caller must call ReleaseChatSlot when done.
func (m *ContainerManager) TryAcquireSlot() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.chatSlots > 0 {
		m.chatSlots--
		return true
	}
	return false
}

// PendingCount returns the number of one-shot tasks waiting for a slot.
func (m *ContainerManager) PendingCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.pending)
}

// claudeCredentialSeedScript copies the read-only-mounted Claude credential
// snapshot (~/.claude-src, ~/.claude.json-src) into HOME before exec'ing the
// real command. Every agent container mounts the same host
// ~/.claude and ~/.claude.json; the claude CLI rewrites those files on
// nearly every invocation, so mounting them read-write directly would let
// concurrent containers race on the same file and corrupt it. Seeding a
// private writable copy per container avoids that while still letting the
// CLI persist its own state for the lifetime of the container.
const claudeCredentialSeedScript = `
if [ -d "$HOME/.claude-src" ]; then mkdir -p "$HOME/.claude" && cp -a "$HOME/.claude-src/." "$HOME/.claude/"; fi
if [ -f "$HOME/.claude.json-src" ]; then cp "$HOME/.claude.json-src" "$HOME/.claude.json"; fi
exec "$@"
`

// wrapWithClaudeCredentialSeed prefixes cmd with the credential seed script.
// Arguments are passed through "$@" so prompt text is never interpolated
// into the shell script itself.
func wrapWithClaudeCredentialSeed(cmd []string) []string {
	return append([]string{"sh", "-c", claudeCredentialSeedScript, "sh"}, cmd...)
}

// buildOneShotCmd constructs the CLI command for a one-shot task invocation.
func buildOneShotCmd(agent, prompt, model, system string) []string {
	switch agent {
	case "kiro":
		cmd := []string{"kiro-cli", "chat", "--trust-all-tools", "--no-interactive", "--wrap", "never", prompt}
		if model != "" {
			cmd = append(cmd, "--model", model)
		}
		if system != "" {
			cmd = append(cmd, "--system-prompt", system)
		}
		return cmd
	case "claude":
		cmd := []string{"claude", "--dangerously-skip-permissions", "-p", prompt}
		if model != "" {
			cmd = append(cmd, "--model", model)
		}
		if system != "" {
			cmd = append(cmd, "--system-prompt", system)
		}
		return wrapWithClaudeCredentialSeed(cmd)
	case "codex":
		cmd := []string{"codex", "--no-daemon", "exec", "--dangerously-bypass-approvals-and-sandbox", "--skip-git-repo-check"}
		if model != "" {
			cmd = append(cmd, "--model", model)
		}
		if system != "" {
			value, _ := json.Marshal(system)
			cmd = append(cmd, "-c", "developer_instructions="+string(value))
		}
		return append(cmd, "--", prompt)
	default:
		return nil
	}
}

// buildChatCmd constructs the CLI command for an interactive chat session.
// Uses SDK streaming JSON mode for programmatic stdin/stdout communication.
func buildChatCmd(agent, model, system string) []string {
	switch agent {
	case "kiro":
		cmd := []string{"kiro-cli", "chat", "--trust-all-tools"}
		if model != "" {
			cmd = append(cmd, "--model", model)
		}
		if system != "" {
			cmd = append(cmd, "--system-prompt", system)
		}
		return cmd
	case "claude":
		cmd := []string{"claude", "-p", "--dangerously-skip-permissions",
			"--output-format", "stream-json", "--input-format", "stream-json",
			"--verbose"}
		if model != "" {
			cmd = append(cmd, "--model", model)
		}
		if system != "" {
			cmd = append(cmd, "--append-system-prompt", system)
		}
		return wrapWithClaudeCredentialSeed(cmd)
	case "codex":
		cmd := []string{"python3", "/usr/local/bin/trayline-codex-chat"}
		if model != "" {
			cmd = append(cmd, "--model", model)
		}
		if system != "" {
			cmd = append(cmd, "--system", system)
		}
		return cmd
	default:
		return nil
	}
}

// ContainerResult holds the captured output of a completed container run.
type ContainerResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// RunOneShot acquires a slot, runs a one-shot container to completion, and returns the output.
// Enforces FIFO ordering, the configured task timeout, and the concurrency limit.
// If onStart is non-nil, it is called with the container ID as soon as the container has
// started, so the caller can persist it (e.g. to recover/clean it up after a server restart).
func (m *ContainerManager) RunOneShot(ctx context.Context, agent, prompt, model, system string, createdAt time.Time, onStart func(containerID string)) (*ContainerResult, error) {
	timeoutCtx, cancel := context.WithTimeout(ctx, m.config.TaskTimeout)
	defer cancel()

	if err := m.acquireSlot(timeoutCtx, createdAt); err != nil {
		return nil, fmt.Errorf("task timed out waiting for a free slot: %w", err)
	}
	defer m.releaseSlot()

	cmd := buildOneShotCmd(agent, prompt, model, system)
	containerID, err := m.createAndStartContainer(timeoutCtx, agent, cmd, false)
	if err != nil {
		return nil, err
	}
	if onStart != nil {
		onStart(containerID)
	}

	result, waitErr := m.waitAndCapture(timeoutCtx, containerID)

	// Always clean up the container, even on error.
	stopCtx := context.Background()
	stopTimeout := 10
	if err := m.client.ContainerStop(stopCtx, containerID, container.StopOptions{Timeout: &stopTimeout}); err != nil && m.logger != nil {
		m.logger.Warn(stopCtx, fmt.Sprintf("failed to stop one-shot container %s: %v", containerID, err))
	}
	if err := m.client.ContainerRemove(stopCtx, containerID, dockertypes.ContainerRemoveOptions{Force: true}); err != nil && m.logger != nil {
		m.logger.Warn(stopCtx, fmt.Sprintf("failed to remove one-shot container %s: %v", containerID, err))
	}

	if waitErr != nil {
		return nil, waitErr
	}
	return result, nil
}

// OneShotStream holds the resources for streaming a one-shot container's output
// incrementally, instead of blocking until the container exits (as RunOneShot does).
// The caller must read Reader to EOF, then call Wait to reap the exit code, and
// always call Close (e.g. via defer) to release the container and the task slot.
type OneShotStream struct {
	ContainerID string
	Reader      io.Reader // demuxed stdout for non-TTY agents, raw combined output for TTY agents
	Closer      io.Closer // the underlying attached connection

	manager   *ContainerManager
	closeOnce sync.Once
}

// RunOneShotStreaming acquires a slot and starts a one-shot agent container,
// returning a stream the caller can read incrementally (e.g. to forward chunks
// over SSE) instead of blocking until the container exits like RunOneShot does.
// The caller is responsible for calling Wait after the reader reaches EOF, and
// Close (regardless of outcome) to release the container and its task slot.
func (m *ContainerManager) RunOneShotStreaming(ctx context.Context, agent, prompt, model, system string, createdAt time.Time) (*OneShotStream, error) {
	timeoutCtx, cancel := context.WithTimeout(ctx, m.config.TaskTimeout)
	defer cancel()

	if err := m.acquireSlot(timeoutCtx, createdAt); err != nil {
		return nil, fmt.Errorf("task timed out waiting for a free slot: %w", err)
	}

	cmd := buildOneShotCmd(agent, prompt, model, system)
	if agent == "claude" {
		// Request NDJSON stream-json output so the caller can read incremental
		// text deltas instead of RunOneShot's buffered-until-exit plain text.
		// claude requires --verbose alongside --output-format=stream-json.
		cmd = append(cmd, "--output-format", "stream-json", "--verbose")
	}
	// Claude uses NDJSON stream-json mode (no TTY needed, demuxed via stdcopy).
	// Kiro uses interactive plain-text mode (needs TTY for output flushing, raw reader).
	if agent == "codex" {
		// Insert before the explicit prompt separator, including flag-like prompts.
		for i, arg := range cmd {
			if arg == "--" {
				cmd = append(cmd, "")
				copy(cmd[i+1:], cmd[i:])
				cmd[i] = "--json"
				break
			}
		}
	}
	useTTY := agent != "claude" && agent != "codex"
	containerID, err := m.createContainer(timeoutCtx, agent, cmd, false, useTTY)
	if err != nil {
		m.releaseSlot()
		return nil, err
	}

	hijacked, err := m.client.ContainerAttach(timeoutCtx, containerID, dockertypes.ContainerAttachOptions{
		Stream: true,
		Stdout: true,
		Stderr: true,
	})
	if err != nil {
		_ = m.client.ContainerRemove(context.Background(), containerID, dockertypes.ContainerRemoveOptions{Force: true})
		m.releaseSlot()
		return nil, fmt.Errorf("failed to attach to container: %w", err)
	}

	if hijacked.Reader == nil {
		// A hijacked response without a reader would hand the caller a stream
		// that panics on first read — inside its own goroutine, where no HTTP
		// recovery middleware can catch it. Fail the request instead.
		hijacked.Close()
		_ = m.client.ContainerRemove(context.Background(), containerID, dockertypes.ContainerRemoveOptions{Force: true})
		m.releaseSlot()
		return nil, fmt.Errorf("attached container %s returned no output stream", containerID)
	}

	if err := m.client.ContainerStart(timeoutCtx, containerID, dockertypes.ContainerStartOptions{}); err != nil {
		hijacked.Close()
		_ = m.client.ContainerRemove(context.Background(), containerID, dockertypes.ContainerRemoveOptions{Force: true})
		m.releaseSlot()
		return nil, fmt.Errorf("failed to start container: %w", err)
	}

	reader := io.Reader(hijacked.Reader)
	if !useTTY {
		// Non-TTY attachments multiplex stdout/stderr per the Docker stream
		// protocol; demux into a single stdout-only stream for the caller.
		pr, pw := io.Pipe()
		go func() {
			_, copyErr := stdcopy.StdCopy(pw, io.Discard, hijacked.Reader)
			_ = pw.CloseWithError(copyErr)
		}()
		reader = pr
	}

	return &OneShotStream{
		ContainerID: containerID,
		Reader:      reader,
		Closer:      hijacked.Conn,
		manager:     m,
	}, nil
}

// Wait blocks until the stream's container has exited and returns its exit code.
// Call this after the Reader has returned EOF.
//
// A stream not produced by RunOneShotStreaming (no manager — e.g. one built by
// a test double to exercise a caller's read loop) has no container to wait for,
// so Wait reports a zero exit code immediately.
func (s *OneShotStream) Wait(ctx context.Context) (exitCode int, err error) {
	if s.manager == nil {
		return 0, nil
	}
	waitCh, errCh := s.manager.client.ContainerWait(ctx, s.ContainerID, container.WaitConditionNotRunning)
	select {
	case resp := <-waitCh:
		return int(resp.StatusCode), nil
	case werr := <-errCh:
		return 0, fmt.Errorf("error waiting for container: %w", werr)
	case <-ctx.Done():
		return 0, fmt.Errorf("task timed out: %w", ctx.Err())
	}
}

// Close releases all resources held by the stream: the attached connection,
// the container itself (stopped and removed), and the task slot acquired by
// RunOneShotStreaming. Safe to call multiple times and safe to call without
// having called Wait first (e.g. on early client disconnect).
func (s *OneShotStream) Close(ctx context.Context) {
	s.closeOnce.Do(func() {
		if s.Closer != nil {
			_ = s.Closer.Close()
		}
		if s.manager == nil {
			// Stream not produced by RunOneShotStreaming (see Wait): there is no
			// container to remove and no slot was acquired to release.
			return
		}
		// Use a background context for cleanup so a caller whose ctx already
		// expired (e.g. the task timeout that triggered this Close) doesn't
		// prevent the container from actually being stopped and removed.
		if err := s.manager.StopAndRemoveContainer(context.Background(), s.ContainerID); err != nil && s.manager.logger != nil {
			s.manager.logger.Warn(context.Background(), fmt.Sprintf("failed to clean up one-shot stream container %s: %v", s.ContainerID, err))
		}
		s.manager.releaseSlot()
	})
}

// StartChatContainer creates a persistent interactive container but does NOT start it.
// The caller must attach (via AttachChatContainer) before starting (via StartContainer).
// The caller must have pre-acquired a slot via TryAcquireSlot before calling this.
// The caller must also call ReleaseChatSlot and StopAndRemoveContainer when the session ends.
func (m *ContainerManager) StartChatContainer(ctx context.Context, agent, model, system string) (string, error) {
	cmd := buildChatCmd(agent, model, system)
	// Claude and the Codex adapter use structured NDJSON (no TTY).
	// Kiro uses interactive plain-text mode (needs TTY for output flushing).
	useTTY := agent != "claude" && agent != "codex"
	containerID, err := m.createContainer(ctx, agent, cmd, true, useTTY)
	if err != nil {
		return "", err
	}
	return containerID, nil
}

// StartContainer starts an already-created container.
func (m *ContainerManager) StartContainer(ctx context.Context, containerID string) error {
	return m.client.ContainerStart(ctx, containerID, dockertypes.ContainerStartOptions{})
}

// ReleaseChatSlot returns the chat session slot held by a chat session.
func (m *ContainerManager) ReleaseChatSlot() {
	m.mu.Lock()
	m.chatSlots++
	m.mu.Unlock()
}

// AttachChatContainer attaches stdin/stdout/stderr to a running interactive container.
// The returned HijackedResponse must be closed by the caller.
func (m *ContainerManager) AttachChatContainer(ctx context.Context, containerID string) (dockertypes.HijackedResponse, error) {
	return m.client.ContainerAttach(ctx, containerID, dockertypes.ContainerAttachOptions{
		Stream: true,
		Stdin:  true,
		Stdout: true,
		Stderr: true,
	})
}

// StopAndRemoveContainer stops (with 10s grace) and removes a container.
func (m *ContainerManager) StopAndRemoveContainer(ctx context.Context, containerID string) error {
	timeout := 10
	_ = m.client.ContainerStop(ctx, containerID, container.StopOptions{Timeout: &timeout})
	return m.client.ContainerRemove(ctx, containerID, dockertypes.ContainerRemoveOptions{Force: true})
}

// InspectContainer returns information about a container (used for state recovery).
func (m *ContainerManager) InspectContainer(ctx context.Context, containerID string) (dockertypes.ContainerJSON, error) {
	return m.client.ContainerInspect(ctx, containerID)
}

// KillContainer sends a signal to a running container.
func (m *ContainerManager) KillContainer(ctx context.Context, containerID, signal string) error {
	return m.client.ContainerKill(ctx, containerID, signal)
}

// WaitContainer blocks until the container has exited or ctx is cancelled.
// It is used after the output stream closes to ensure the container has
// actually terminated before reading its exit code, protecting against
// premature stream disconnection (e.g. Docker proxy restart).
func (m *ContainerManager) WaitContainer(ctx context.Context, containerID string) error {
	waitCh, errCh := m.client.ContainerWait(ctx, containerID, container.WaitConditionNotRunning)
	select {
	case <-waitCh:
		return nil
	case err := <-errCh:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// CaptureContainerOutput reads up to 1MB of stdout/stderr from a container that
// may already have exited. Used during startup recovery.
func (m *ContainerManager) CaptureContainerOutput(ctx context.Context, containerID string) (*ContainerResult, error) {
	info, err := m.client.ContainerInspect(ctx, containerID)
	if err != nil {
		return nil, fmt.Errorf("cannot inspect container: %w", err)
	}

	if info.State != nil && info.State.Running {
		result, err := m.waitAndCapture(ctx, containerID)
		if err != nil {
			return nil, err
		}
		return result, nil
	}

	logReader, err := m.client.ContainerLogs(ctx, containerID, dockertypes.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get container logs: %w", err)
	}
	defer logReader.Close()

	var stdoutBuf, stderrBuf bytes.Buffer
	stdoutLW := &limitWriter{w: &stdoutBuf, limit: maxOutputBytes}
	stderrLW := &limitWriter{w: &stderrBuf, limit: maxOutputBytes}
	_, _ = stdcopy.StdCopy(stdoutLW, stderrLW, logReader)

	exitCode := 0
	if info.State != nil {
		exitCode = info.State.ExitCode
	}

	return &ContainerResult{
		Stdout:   stdoutBuf.String(),
		Stderr:   stderrBuf.String(),
		ExitCode: exitCode,
	}, nil
}

// buildContainerEnv constructs the environment variable list for agent containers.
func (m *ContainerManager) buildContainerEnv() []string {
	env := []string{
		dockerHostEnv,
		"NO_COLOR=1",
		"TRAYLINE_DIRECT_AGENT=1",
		"PATH=/home/agent/.trayline/bin:/home/agent/.trayline:/home/agent/.cargo/bin:/home/agent/go/bin:/usr/local/go/bin:/opt/flutter/bin:/opt/flutter/bin/cache/dart-sdk/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
	}
	if m.config.TasklineURL != "" {
		env = append(env, "TASKLINE_URL="+m.config.TasklineURL)
	}
	if m.config.TasklineToken != "" {
		env = append(env, "TASKLINE_TOKEN="+m.config.TasklineToken)
	}
	return env
}

// flyBind returns the bind mount for the flyctl login token/config (~/.fly),
// or nil if FLY_HOST_DIR is not configured. Fly is a deploy tool available to
// every agent container regardless of which coding agent is
// running, so callers append this independently of the agent switch below.
func (m *ContainerManager) flyBind(agentHome string) []string {
	if m.config.FlyHostDir == "" {
		return nil
	}
	return []string{m.config.FlyHostDir + ":" + agentHome + "/.fly"}
}

// codexBind returns the bind mounts Codex needs: the host's Codex directory
// (~/.codex, read-write) when CODEX_HOST_DIR is configured, and the user-level
// skills directory (~/.agents, read-write) when AGENTS_HOST_DIR is configured.
// The whole ~/.codex is shared (like ~/.claude) so the subscription login
// (auth.json), config and session history persist on the host instead of dying
// with the container. ~/.agents is read-write so skills can be edited from
// inside a container; note that install-codex-config.sh overwrites the skills
// it manages on the next run.
func (m *ContainerManager) codexBind(agentHome string) []string {
	var binds []string
	if m.config.CodexHostDir != "" {
		binds = append(binds, m.config.CodexHostDir+":"+agentHome+"/.codex")
	}
	if m.config.AgentsHostDir != "" {
		binds = append(binds, m.config.AgentsHostDir+":"+agentHome+"/.agents")
	}
	return binds
}

// sshBind returns the bind mount for SSH keys/config (~/.ssh), read-only,
// or nil if SSH_HOST_DIR is not configured.
func (m *ContainerManager) sshBind(agentHome string) []string {
	if m.config.SSHHostDir == "" {
		return nil
	}
	return []string{m.config.SSHHostDir + ":" + agentHome + "/.ssh:ro"}
}

// ghBind returns the bind mount for GitHub CLI auth config (~/.config/gh),
// read-only, or nil if GH_HOST_DIR is not configured.
func (m *ContainerManager) ghBind(agentHome string) []string {
	if m.config.GHHostDir == "" {
		return nil
	}
	return []string{m.config.GHHostDir + ":" + agentHome + "/.config/gh:ro"}
}

// buildContainerBinds constructs the volume bind list for agent containers.
func (m *ContainerManager) buildContainerBinds(agent string) []string {
	const agentHome = "/home/agent"
	binds := []string{m.config.WorkspaceHostDir + ":" + workspaceMount}
	binds = append(binds, m.flyBind(agentHome)...)
	binds = append(binds, m.sshBind(agentHome)...)
	binds = append(binds, m.ghBind(agentHome)...)
	if m.config.TraylineHomeDir != "" {
		binds = append(binds, m.config.TraylineHomeDir+":"+agentHome+"/.trayline:ro")
	}

	switch agent {
	case "kiro":
		if m.config.KiroHostDir != "" {
			binds = append(binds, m.config.KiroHostDir+":"+agentHome+"/.kiro")
		}
		if m.config.KiroCredsHostDir != "" {
			binds = append(binds, m.config.KiroCredsHostDir+":"+agentHome+"/.local/share/kiro-cli")
		}
	case "claude":
		// Mounted read-only at a "-src" path; the container's entrypoint copies
		// these into a private writable location (see wrapWithClaudeCredentialSeed)
		// instead of every container writing back to the same host file.
		if m.config.ClaudeHostDir != "" {
			binds = append(binds, m.config.ClaudeHostDir+":"+agentHome+"/.claude-src:ro")
		}
		if m.config.ClaudeConfigHostFile != "" {
			binds = append(binds, m.config.ClaudeConfigHostFile+":"+agentHome+"/.claude.json-src:ro")
		}
	case "codex":
		binds = append(binds, m.codexBind(agentHome)...)
	}

	return binds
}

// BuildProjectContainerBinds constructs volume binds for a project-scoped agent container.
// Mounts PROJECTS_DIR/{projectName} as /workspace instead of the full workspace.
func (m *ContainerManager) BuildProjectContainerBinds(agent, projectName string) []string {
	const agentHome = "/home/agent"
	projectHostPath := filepath.Join(m.config.ProjectsDir, projectName)
	binds := []string{projectHostPath + ":" + workspaceMount}
	binds = append(binds, m.flyBind(agentHome)...)
	binds = append(binds, m.sshBind(agentHome)...)
	binds = append(binds, m.ghBind(agentHome)...)
	if m.config.TraylineHomeDir != "" {
		binds = append(binds, m.config.TraylineHomeDir+":"+agentHome+"/.trayline:ro")
	}

	switch agent {
	case "kiro":
		if m.config.KiroHostDir != "" {
			binds = append(binds, m.config.KiroHostDir+":"+agentHome+"/.kiro")
		}
		if m.config.KiroCredsHostDir != "" {
			binds = append(binds, m.config.KiroCredsHostDir+":"+agentHome+"/.local/share/kiro-cli")
		}
	case "claude":
		// Mounted read-only at a "-src" path; the container's entrypoint copies
		// these into a private writable location (see wrapWithClaudeCredentialSeed)
		// instead of every container writing back to the same host file.
		if m.config.ClaudeHostDir != "" {
			binds = append(binds, m.config.ClaudeHostDir+":"+agentHome+"/.claude-src:ro")
		}
		if m.config.ClaudeConfigHostFile != "" {
			binds = append(binds, m.config.ClaudeConfigHostFile+":"+agentHome+"/.claude.json-src:ro")
		}
	case "codex":
		binds = append(binds, m.codexBind(agentHome)...)
	}

	return binds
}

// BuildAssistantContainerBinds constructs volume binds for the personal assistant
// container. Mounts AssistantDataDir as /workspace (CWD — the agent finds
// CLAUDE.md here) and ProjectsDir as /projects (all projects, read-write),
// plus agent credentials at /home/agent/. Unlike other containers, there is
// no home directory mount — only the dedicated credential paths.
func (m *ContainerManager) BuildAssistantContainerBinds(agent string) []string {
	const agentHome = "/home/agent"

	binds := []string{
		m.config.AssistantDataDir + ":" + workspaceMount,
		m.config.ProjectsDir + ":" + "/projects",
	}
	binds = append(binds, m.flyBind(agentHome)...)
	binds = append(binds, m.sshBind(agentHome)...)
	binds = append(binds, m.ghBind(agentHome)...)
	if m.config.TraylineHomeDir != "" {
		binds = append(binds, m.config.TraylineHomeDir+":"+agentHome+"/.trayline:ro")
	}

	switch agent {
	case "kiro":
		if m.config.KiroHostDir != "" {
			binds = append(binds, m.config.KiroHostDir+":"+agentHome+"/.kiro")
		}
		if m.config.KiroCredsHostDir != "" {
			binds = append(binds, m.config.KiroCredsHostDir+":"+agentHome+"/.local/share/kiro-cli")
		}
	case "claude":
		// Mounted read-only at a "-src" path; the container's entrypoint copies
		// these into a private writable location (see wrapWithClaudeCredentialSeed)
		// instead of every container writing back to the same host file.
		if m.config.ClaudeHostDir != "" {
			binds = append(binds, m.config.ClaudeHostDir+":"+agentHome+"/.claude-src:ro")
		}
		if m.config.ClaudeConfigHostFile != "" {
			binds = append(binds, m.config.ClaudeConfigHostFile+":"+agentHome+"/.claude.json-src:ro")
		}
	case "codex":
		binds = append(binds, m.codexBind(agentHome)...)
	}

	return binds
}

// StartAssistantChatContainer creates a persistent interactive container for the
// personal assistant. Mounts ASSISTANT_DATA_DIR at /workspace (CWD) and PROJECTS_DIR
// at /projects. Sets container name with "trayline-assistant-" prefix.
// Does NOT start the container — caller must attach then start.
func (m *ContainerManager) StartAssistantChatContainer(ctx context.Context, agent, model, system, sessionID string) (string, error) {
	cmd := buildChatCmd(agent, model, system)
	// Claude and the Codex adapter use structured NDJSON (no TTY).
	// Kiro uses interactive plain-text mode (needs TTY for output flushing).
	useTTY := agent != "claude" && agent != "codex"

	containerName := m.resolveAssistantContainerName(ctx, sessionID)

	cfg := &container.Config{
		Image:       SandboxImage,
		WorkingDir:  workspaceMount,
		Cmd:         cmd,
		Env:         m.buildContainerEnv(),
		Tty:         useTTY,
		AttachStdin: true,
		OpenStdin:   true,
		StdinOnce:   false,
	}

	hostCfg := &container.HostConfig{
		Binds:      m.BuildAssistantContainerBinds(agent),
		AutoRemove: false,
		ExtraHosts: []string{"host.docker.internal:host-gateway"},
	}

	netCfg := &network.NetworkingConfig{
		EndpointsConfig: map[string]*network.EndpointSettings{
			sandboxNetwork: {},
		},
	}

	resp, err := m.client.ContainerCreate(ctx, cfg, hostCfg, netCfg, containerName)
	if err != nil {
		return "", fmt.Errorf("failed to create assistant container: %w", err)
	}
	return resp.ID, nil
}

// resolveAssistantContainerName returns "trayline-assistant-{short}" where short
// is the first 8 chars of sessionID. On naming conflict, appends -2, -3, etc.
// up to 5 attempts.
func (m *ContainerManager) resolveAssistantContainerName(ctx context.Context, sessionID string) string {
	short := sessionID
	if len(short) > 8 {
		short = short[:8]
	}
	base := "trayline-assistant-" + short
	name := base

	for i := 2; i <= 6; i++ {
		_, err := m.client.ContainerInspect(ctx, name)
		if err != nil {
			return name // container does not exist, name is free
		}
		name = fmt.Sprintf("%s-%d", base, i)
	}
	return name // best effort — Docker will error if still conflicting
}

// buildWorkflowContainerBinds constructs volume binds for a one-shot workflow
// container: the project directory at /workspace, plus TraylineHomeDir mounted
// read-only at /home/agent/.trayline (so `trayline run` can read pipelines and
// shared config), matching design.md's "Container Configuration for Workflows".
func (m *ContainerManager) buildWorkflowContainerBinds(projectName string) []string {
	const agentHome = "/home/agent"
	projectHostPath := filepath.Join(m.config.ProjectsDir, projectName)
	binds := []string{projectHostPath + ":" + workspaceMount}
	if m.config.TraylineHomeDir != "" {
		binds = append(binds, m.config.TraylineHomeDir+":"+agentHome+"/.trayline:ro")
	}
	if m.config.ReposDir != "" {
		binds = append(binds, m.config.ReposDir+":"+m.config.ReposDir)
	}
	// Claude credentials (read-only source; seed script copies them before exec)
	if m.config.ClaudeHostDir != "" {
		binds = append(binds, m.config.ClaudeHostDir+":"+agentHome+"/.claude-src:ro")
	}
	if m.config.ClaudeConfigHostFile != "" {
		binds = append(binds, m.config.ClaudeConfigHostFile+":"+agentHome+"/.claude.json-src:ro")
	}
	// Kiro credentials
	if m.config.KiroHostDir != "" {
		binds = append(binds, m.config.KiroHostDir+":"+agentHome+"/.kiro")
	}
	if m.config.KiroCredsHostDir != "" {
		binds = append(binds, m.config.KiroCredsHostDir+":"+agentHome+"/.local/share/kiro-cli")
	}
	binds = append(binds, m.codexBind(agentHome)...)
	// Fly CLI login token/config — available regardless of coding agent, so a
	// pipeline step can run `fly deploy` after the agent step finishes.
	binds = append(binds, m.flyBind(agentHome)...)
	// SSH keys/config and GitHub CLI — available to all containers for git push
	// and gh commands.
	binds = append(binds, m.sshBind(agentHome)...)
	binds = append(binds, m.ghBind(agentHome)...)
	return binds
}

// StartWorkflowContainer creates (but does not start) a one-shot, non-interactive
// container scoped to a project directory for running a `trayline run` pipeline
// invocation. The caller must attach (via AttachWorkflowContainer) before starting
// (via StartContainer), so container output from the very first byte is captured.
func (m *ContainerManager) StartWorkflowContainer(ctx context.Context, projectName string, cmd []string) (string, error) {
	// Wrap command with Claude credential seed script so pipeline steps
	// using agent:claude can authenticate without interactive login.
	wrappedCmd := wrapWithClaudeCredentialSeed(cmd)

	cfg := &container.Config{
		Image:      SandboxImage,
		Cmd:        wrappedCmd,
		Env:        m.buildContainerEnv(),
		Tty:        false,
		WorkingDir: workspaceMount,
	}

	hostCfg := &container.HostConfig{
		Binds:      m.buildWorkflowContainerBinds(projectName),
		AutoRemove: false,
		ExtraHosts: []string{"host.docker.internal:host-gateway"},
	}

	netCfg := &network.NetworkingConfig{
		EndpointsConfig: map[string]*network.EndpointSettings{
			sandboxNetwork: {},
		},
	}

	resp, err := m.client.ContainerCreate(ctx, cfg, hostCfg, netCfg, "")
	if err != nil {
		return "", fmt.Errorf("failed to create container: %w", err)
	}
	return resp.ID, nil
}

// AttachWorkflowContainer attaches stdout/stderr (no stdin) to a workflow
// container, for streaming its combined output as it runs.
func (m *ContainerManager) AttachWorkflowContainer(ctx context.Context, containerID string) (dockertypes.HijackedResponse, error) {
	return m.client.ContainerAttach(ctx, containerID, dockertypes.ContainerAttachOptions{
		Stream: true,
		Stdout: true,
		Stderr: true,
	})
}

// StartProjectChatContainer creates a persistent interactive container scoped to a single
// project directory (mounted at /workspace) but does NOT start it. The caller must attach
// (via AttachChatContainer) before starting (via StartContainer), and must have pre-acquired
// a slot via TryAcquireSlot before calling this. The caller must also call ReleaseChatSlot
// and StopAndRemoveContainer when the session ends.
func (m *ContainerManager) StartProjectChatContainer(ctx context.Context, agent, model, system, projectName string) (string, error) {
	cmd := buildChatCmd(agent, model, system)
	// Claude and the Codex adapter use structured NDJSON (no TTY).
	// Kiro uses interactive plain-text mode (needs TTY for output flushing).
	useTTY := agent != "claude" && agent != "codex"

	cfg := &container.Config{
		Image:       SandboxImage,
		WorkingDir:  workspaceMount,
		Cmd:         cmd,
		Env:         m.buildContainerEnv(),
		Tty:         useTTY,
		AttachStdin: true,
		OpenStdin:   true,
		StdinOnce:   false,
	}

	hostCfg := &container.HostConfig{
		Binds:      m.BuildProjectContainerBinds(agent, projectName),
		AutoRemove: false,
		ExtraHosts: []string{"host.docker.internal:host-gateway"},
	}

	netCfg := &network.NetworkingConfig{
		EndpointsConfig: map[string]*network.EndpointSettings{
			sandboxNetwork: {},
		},
	}

	resp, err := m.client.ContainerCreate(ctx, cfg, hostCfg, netCfg, "")
	if err != nil {
		return "", fmt.Errorf("failed to create container: %w", err)
	}
	return resp.ID, nil
}

// CopyFileToContainer writes a single file into a running container's filesystem at dstDir.
// Returns a clear error if the container is not in a running state.
// The destination directory is created automatically if it doesn't exist by
// writing to the parent path and including the final directory segment in the
// tar archive entry name.
func (m *ContainerManager) CopyFileToContainer(ctx context.Context, containerID, dstDir, filename string, data []byte) error {
	// Verify container is running before attempting copy — a stopped container
	// has no writable layer and docker returns a cryptic "RWLayer is nil" error.
	info, err := m.client.ContainerInspect(ctx, containerID)
	if err != nil {
		return fmt.Errorf("container not accessible: %w", err)
	}
	if info.State == nil || !info.State.Running {
		return fmt.Errorf("container is not running (state: %s)", containerStateLabel(info.State))
	}

	// Split dstDir into parent + base so we can CopyToContainer to the parent
	// directory (which must exist) and let the tar entry create the final
	// subdirectory. E.g. dstDir="/tmp/uploads" → parent="/tmp", entryName="uploads/filename".
	// This makes the operation work even if dstDir doesn't exist in the container.
	parent := filepath.Dir(dstDir)
	base := filepath.Base(dstDir)
	entryName := base + "/" + filename

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	hdr := &tar.Header{
		Name: entryName,
		Mode: 0644,
		Size: int64(len(data)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	if _, err := tw.Write(data); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}

	return m.client.CopyToContainer(ctx, containerID, parent, &buf, dockertypes.CopyToContainerOptions{})
}

// containerStateLabel returns a human-readable label for a container's state.
func containerStateLabel(state *dockertypes.ContainerState) string {
	if state == nil {
		return "unknown"
	}
	return state.Status
}

// createAndStartContainer creates and starts a container with the given command.
func (m *ContainerManager) createAndStartContainer(ctx context.Context, agent string, cmd []string, interactive bool) (string, error) {
	containerID, err := m.createContainer(ctx, agent, cmd, interactive, interactive)
	if err != nil {
		return "", err
	}

	if err := m.client.ContainerStart(ctx, containerID, dockertypes.ContainerStartOptions{}); err != nil {
		_ = m.client.ContainerRemove(context.Background(), containerID, dockertypes.ContainerRemoveOptions{Force: true})
		return "", fmt.Errorf("failed to start container: %w", err)
	}

	return containerID, nil
}

// createContainer creates a container without starting it.
// interactive: whether to attach stdin. tty: whether to allocate a pseudo-TTY.
func (m *ContainerManager) createContainer(ctx context.Context, agent string, cmd []string, interactive bool, tty bool) (string, error) {
	cfg := &container.Config{
		Image:       SandboxImage,
		WorkingDir:  workspaceMount,
		Cmd:         cmd,
		Env:         m.buildContainerEnv(),
		Tty:         tty,
		AttachStdin: interactive,
		OpenStdin:   interactive,
		StdinOnce:   false,
	}

	hostCfg := &container.HostConfig{
		Binds:      m.buildContainerBinds(agent),
		AutoRemove: false,
		ExtraHosts: []string{"host.docker.internal:host-gateway"},
	}

	netCfg := &network.NetworkingConfig{
		EndpointsConfig: map[string]*network.EndpointSettings{
			sandboxNetwork: {},
		},
	}

	resp, err := m.client.ContainerCreate(ctx, cfg, hostCfg, netCfg, "")
	if err != nil {
		return "", fmt.Errorf("failed to create container: %w", err)
	}

	return resp.ID, nil
}

// waitAndCapture waits for a container to exit and captures up to 1MB of stdout/stderr.
func (m *ContainerManager) waitAndCapture(ctx context.Context, containerID string) (*ContainerResult, error) {
	waitCh, errCh := m.client.ContainerWait(ctx, containerID, container.WaitConditionNotRunning)

	var waitResp container.WaitResponse
	select {
	case waitResp = <-waitCh:
	case err := <-errCh:
		return nil, fmt.Errorf("error waiting for container: %w", err)
	case <-ctx.Done():
		return nil, fmt.Errorf("task timed out: %w", ctx.Err())
	}

	logReader, err := m.client.ContainerLogs(context.Background(), containerID, dockertypes.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get container logs: %w", err)
	}
	defer logReader.Close()

	var stdoutBuf, stderrBuf bytes.Buffer
	stdoutLW := &limitWriter{w: &stdoutBuf, limit: maxOutputBytes}
	stderrLW := &limitWriter{w: &stderrBuf, limit: maxOutputBytes}

	_, _ = stdcopy.StdCopy(stdoutLW, stderrLW, logReader)

	return &ContainerResult{
		Stdout:   stdoutBuf.String(),
		Stderr:   stderrBuf.String(),
		ExitCode: int(waitResp.StatusCode),
	}, nil
}

// limitWriter wraps an io.Writer and silently truncates writes beyond the byte limit.
type limitWriter struct {
	w     io.Writer
	limit int
	n     int
}

func (lw *limitWriter) Write(p []byte) (int, error) {
	remaining := lw.limit - lw.n
	if remaining <= 0 {
		return len(p), nil
	}
	if len(p) > remaining {
		p = p[:remaining]
	}
	n, err := lw.w.Write(p)
	lw.n += n
	return len(p), err
}

// ansiRe matches ANSI/VT100 escape sequences (colours, cursor movement, etc.)
var ansiRe = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]|\x1b\][^\x07]*\x07|\x1b[^[]`)

// StripANSI removes all ANSI escape sequences from s.
func StripANSI(s string) string {
	return ansiRe.ReplaceAllString(s, "")
}
