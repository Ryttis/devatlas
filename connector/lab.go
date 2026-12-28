package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"syscall"
	"time"
)

// Fixed lab S0 configuration. Nothing here is reachable from MCP input; tests
// inject local fixtures only by constructing a labRunner directly.
const (
	labPython    = "/usr/bin/python3"
	labScript    = "/home/rytis/code/document-intelligence-lab/scripts/s0-local-analysis.py"
	labStateDir  = "/home/rytis/document-intelligence-runs/lab-s0"
	labStateFile = "state.json"
	labTimeout   = 600 * time.Second
)

var labRunID = regexp.MustCompile(`^s0-[0-9a-f]{16}$`)

// labReasons lists every persistable stage with its fixed reason codes.
var labReasons = map[string][]string{
	"running":   {""},
	"succeeded": {""},
	"failed":    {"start_failed", "nonzero_exit", "interrupted_by_restart", "state_unavailable"},
	"timed_out": {"timeout"},
	"stopped":   {"stopped_by_request"},
}

// labStatus is the only lab data persisted or returned to clients: no process
// output, paths, PIDs, or other private content.
type labStatus struct {
	ID        string `json:"run_id,omitempty"`
	Stage     string `json:"stage"`
	StartedAt string `json:"started_at,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// labRunner owns at most one child process. cancel is non-nil only while this
// process has a live child; nothing loaded from disk is ever signalled.
type labRunner struct {
	python, script, dir string
	uid                 int
	timeout             time.Duration

	mu       sync.Mutex
	loaded   bool
	state    labStatus
	cancel   context.CancelFunc
	stopping bool
}

func newLabRunner() *labRunner {
	return &labRunner{python: labPython, script: labScript, dir: labStateDir, uid: os.Geteuid(), timeout: labTimeout}
}

func labNow() string { return time.Now().UTC().Format(time.RFC3339) }

func labTime(value string) bool {
	_, err := time.Parse(time.RFC3339, value)
	return err == nil
}

// trustedParents rejects symlinked or untrusted writable ancestors.
func (r *labRunner) trustedParents(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	for dir := filepath.Dir(filepath.Clean(path)); ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			return false
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || (st.Uid != 0 && int(st.Uid) != r.uid) {
			return false
		}
		if info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0 {
			return false
		}
		if filepath.Dir(dir) == dir {
			return true
		}
	}
}

// entrypointReason returns a fixed reason when the script must not be executed.
func (r *labRunner) entrypointReason() string {
	info, err := os.Lstat(r.script)
	if err != nil {
		return "entrypoint_missing"
	}
	if !info.Mode().IsRegular() {
		return "entrypoint_not_regular"
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != r.uid {
		return "entrypoint_wrong_owner"
	}
	if info.Mode().Perm()&0o022 != 0 {
		return "entrypoint_writable"
	}
	if !r.trustedParents(r.script) {
		return "entrypoint_path_untrusted"
	}
	return ""
}

func (r *labRunner) stateRoot() (*os.Root, error) {
	if !r.trustedParents(r.dir) {
		return nil, errors.New("untrusted state path")
	}
	info, err := os.Lstat(r.dir)
	if err != nil {
		return nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok || int(st.Uid) != r.uid || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("untrusted state directory")
	}
	return os.OpenRoot(r.dir)
}

func (r *labRunner) readState() ([]byte, error) {
	root, err := r.stateRoot()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	info, err := root.Lstat(labStateFile)
	if err != nil {
		return nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok || int(st.Uid) != r.uid || st.Nlink != 1 || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("untrusted state file")
	}
	f, err := root.Open(labStateFile)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	const maxState = 16 << 10
	data, err := io.ReadAll(io.LimitReader(f, maxState+1))
	if err != nil || len(data) > maxState {
		return nil, errors.New("unavailable state file")
	}
	return data, nil
}

// load reads persisted state once per process. A run still recorded as running
// belonged to an earlier process: it is marked failed and left unsignalled.
func (r *labRunner) load() {
	if r.loaded {
		return
	}
	r.loaded = true
	r.state = labStatus{Stage: "idle"}
	data, err := r.readState()
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var s labStatus
	if err != nil || json.Unmarshal(data, &s) != nil || !labRunID.MatchString(s.ID) ||
		!slices.Contains(labReasons[s.Stage], s.Reason) || !labTime(s.StartedAt) || !labTime(s.UpdatedAt) {
		r.state = labStatus{Stage: "failed", Reason: "state_invalid"}
		return
	}
	r.state = s
	if s.Stage == "running" {
		r.finish("failed", "interrupted_by_restart")
	}
}

// persist atomically replaces the state file (0600) in a private 0700 directory.
func (r *labRunner) persist() error {
	if !r.trustedParents(r.dir) {
		return errors.New("untrusted state path")
	}
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return err
	}
	root, err := r.stateRoot()
	if err != nil {
		return err
	}
	root.Close()
	data, err := json.Marshal(r.state)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(r.dir, ".state-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), filepath.Join(r.dir, labStateFile))
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// finish records a terminal stage. The caller holds r.mu.
func (r *labRunner) finish(stage, reason string) {
	r.state.Stage, r.state.Reason, r.state.UpdatedAt = stage, reason, labNow()
	if err := r.persist(); err != nil {
		r.state.Stage, r.state.Reason = "failed", "state_unavailable"
	}
}

// start launches the fixed entrypoint once, detached from any HTTP request,
// with a minimal fixed environment, no captured output, and no retry.
func (r *labRunner) start() labStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.load()
	if r.cancel != nil {
		return labStatus{Stage: "blocked", Reason: "already_running"}
	}
	switch r.state.Reason {
	case "interrupted_by_restart", "state_invalid", "state_unavailable":
		return labStatus{Stage: "blocked", Reason: "state_requires_operator"}
	}
	if reason := r.entrypointReason(); reason != "" {
		return labStatus{Stage: "blocked", Reason: reason}
	}
	id := make([]byte, 8)
	if _, err := rand.Read(id); err != nil {
		return labStatus{Stage: "blocked", Reason: "state_unavailable"}
	}
	previous, now := r.state, labNow()
	r.state = labStatus{ID: "s0-" + hex.EncodeToString(id), Stage: "running", StartedAt: now, UpdatedAt: now}
	if r.persist() != nil {
		r.state = previous
		return labStatus{Stage: "blocked", Reason: "state_unavailable"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
	cmd := exec.CommandContext(ctx, r.python, r.script)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C.UTF-8"}
	if cmd.Start() != nil {
		cancel()
		r.finish("failed", "start_failed")
		return r.state
	}
	r.cancel = cancel
	go r.wait(ctx, cmd)
	return r.state
}

// wait reaps the owned child and records why it ended.
func (r *labRunner) wait(ctx context.Context, cmd *exec.Cmd) {
	err := cmd.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case err == nil:
		r.finish("succeeded", "")
	case r.stopping:
		r.finish("stopped", "stopped_by_request")
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		r.finish("timed_out", "timeout")
	default:
		r.finish("failed", "nonzero_exit")
	}
	r.cancel()
	r.cancel, r.stopping = nil, false
}

// stop cancels only the child owned by this process, and only for its run ID.
func (r *labRunner) stop(id string) labStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.load()
	if r.cancel == nil {
		return labStatus{Stage: "blocked", Reason: "not_running"}
	}
	if id != r.state.ID {
		return labStatus{Stage: "blocked", Reason: "run_id_mismatch"}
	}
	r.stopping = true
	r.cancel()
	out := r.state
	out.Stage, out.Reason = "stopping", "stop_requested"
	return out
}

func (r *labRunner) status() labStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.load()
	return r.state
}
