package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const maxJobResult = 4096
const maxJobScript = 1 << 20

var (
	jobIDPattern     = regexp.MustCompile(`^[a-z][a-z0-9-]{0,47}$`)
	requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{7,63}$`)
	registeredRunID  = regexp.MustCompile(`^job-[0-9a-f]{32}$`)
	legacyRunID      = regexp.MustCompile(`^s0-[0-9a-f]{16}$`)
	jobSHA256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	metricKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
)

// Definitions are written by the host operator, never by any MCP tool.
// The caller supplies only IDs. No command, path, args or environment input.
type jobDefinition struct {
	ID         string   `json:"job_id"`
	Script     string   `json:"script"`
	ScriptSHA  string   `json:"sha256"`
	Seconds    int      `json:"timeout_seconds"`
	ResultKeys []string `json:"result_keys"`
}

// Canonical definition digest identifies the approved code AND its limits/result contract.
func (d jobDefinition) definitionRevision() string {
	data, _ := json.Marshal(d)
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

type jobInfo struct {
	ID         string   `json:"job_id"`
	Revision   string   `json:"revision"`
	Seconds    int      `json:"timeout_seconds"`
	ResultKeys []string `json:"result_keys"`
}
type jobList struct {
	Jobs    []jobInfo `json:"jobs"`
	Invalid int       `json:"invalid_definitions"`
}
type jobStartInput struct {
	ID        string `json:"job_id" jsonschema:"ID returned by list_registered_jobs"`
	RequestID string `json:"request_id" jsonschema:"Unique 8-64 character idempotency key; reuse only for the same intended execution"`
}
type jobRunInput struct {
	ID    string `json:"job_id" jsonschema:"Registered job ID returned by start_registered_job"`
	RunID string `json:"run_id" jsonschema:"Stable run ID returned by start_registered_job"`
}
type jobStatus struct {
	JobID     string `json:"job_id,omitempty"`
	RunID     string `json:"run_id,omitempty"`
	Stage     string `json:"stage"`
	Reason    string `json:"reason,omitempty"`
	StartedAt string `json:"started_at,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
	Revision  string `json:"revision,omitempty"`
}
type jobResult struct {
	jobStatus
	Metrics map[string]int64 `json:"metrics,omitempty"`
}

func asJobStatus(id string, s labStatus) jobStatus {
	return jobStatus{id, s.ID, s.Stage, s.Reason, s.StartedAt, s.UpdatedAt, s.Revision}
}
func jobBlocked(reason string) jobStatus {
	return jobStatus{Stage: "blocked", Reason: reason}
}

func validKeys(keys []string) bool {
	if len(keys) == 0 || len(keys) > 16 {
		return false
	}
	seen := map[string]bool{}
	for _, k := range keys {
		if !metricKeyPattern.MatchString(k) || seen[k] {
			return false
		}
		seen[k] = true
	}
	return true
}
func validMetrics(m map[string]int64) bool {
	if len(m) == 0 || len(m) > 16 {
		return false
	}
	for k, v := range m {
		if !metricKeyPattern.MatchString(k) || v < 0 || v > 1_000_000_000_000 {
			return false
		}
	}
	return true
}
func validRegisteredState(s labStatus) bool {
	return jobSHA256Pattern.MatchString(s.Revision) &&
		((s.Stage == "succeeded" && validMetrics(s.Metrics)) ||
			(s.Stage != "succeeded" && s.Metrics == nil))
}

func approvedEntrypoint(path, revision string, uid int) bool {
	if !jobSHA256Pattern.MatchString(revision) {
		return false
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok || int(st.Uid) != uid || st.Nlink != 1 || info.Mode().Perm()&0o022 != 0 || info.Size() > maxJobScript {
		return false
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxJobScript+1))
	return err == nil && n <= maxJobScript && hex.EncodeToString(h.Sum(nil)) == revision
}

func closeJobLocks(locks []*os.File) {
	for _, lock := range locks {
		_ = lock.Close()
	}
}

// Only exact, approved, bounded numeric metrics can leave the host. Output
// is not streamed, recorded in logs or exposed if invalid.
type metricCapture struct {
	buf      bytes.Buffer
	overflow bool
}

func (c *metricCapture) Write(p []byte) (int, error) {
	n := len(p)
	if rest := maxJobResult - c.buf.Len(); rest < len(p) {
		c.overflow = true
		p = p[:rest]
	}
	_, _ = c.buf.Write(p)
	return n, nil
}
func (c *metricCapture) metrics(keys []string) (map[string]int64, bool) {
	if c.overflow || !validKeys(keys) {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(c.buf.Bytes()))
	t, err := dec.Token()
	if err != nil || t != json.Delim('{') {
		return nil, false
	}
	metrics := map[string]int64{}
	for dec.More() {
		t, err = dec.Token()
		k, ok := t.(string)
		if err != nil || !ok || !slices.Contains(keys, k) {
			return nil, false
		}
		if _, ok := metrics[k]; ok {
			return nil, false
		}
		var raw json.RawMessage
		if err = dec.Decode(&raw); err != nil || len(raw) == 0 || raw[0] < '0' || raw[0] > '9' {
			return nil, false
		}
		var v int64
		if err = json.Unmarshal(raw, &v); err != nil {
			return nil, false
		}
		metrics[k] = v
	}
	t, err = dec.Token()
	if err != nil || t != json.Delim('}') || len(metrics) != len(keys) || !validMetrics(metrics) {
		return nil, false
	}
	if _, err = dec.Token(); err != io.EOF {
		return nil, false
	}
	return metrics, true
}

type registeredJobs struct {
	registry   string
	legacy     *labRunner
	mu         sync.Mutex
	current    *labRunner // at most one running child; previous runs are read from disk
	currentJob string
}

func newRegisteredJobs(legacy *labRunner) *registeredJobs {
	home, err := os.UserHomeDir()
	if err != nil {
		return &registeredJobs{legacy: legacy}
	}
	return &registeredJobs{legacy: legacy, registry: filepath.Join(home, ".config", "devatlas", "jobs.d")}
}

// Use the existing owner/path checks for the operator-owned registry.
func (j *registeredJobs) definition(id string) (jobDefinition, error) {
	var d jobDefinition
	if !jobIDPattern.MatchString(id) {
		return d, errors.New("invalid job ID")
	}
	root, err := (&labRunner{dir: j.registry, uid: j.legacy.uid}).stateRoot()
	if err != nil {
		return d, errors.New("registry unavailable")
	}
	defer root.Close()
	name := id + ".json"
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return d, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return d, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok || int(st.Uid) != j.legacy.uid || st.Nlink != 1 || info.Mode().Perm()&0o077 != 0 || info.Size() > 8192 {
		return d, errors.New("untrusted definition")
	}
	data, err := io.ReadAll(io.LimitReader(f, 8193))
	if err != nil || len(data) > 8192 {
		return d, errors.New("invalid definition")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&d); err != nil {
		return jobDefinition{}, errors.New("invalid definition")
	}
	if _, err = dec.Token(); err != io.EOF {
		return jobDefinition{}, errors.New("invalid definition")
	}
	if d.ID != id || !filepath.IsAbs(d.Script) || filepath.Clean(d.Script) != d.Script ||
		!jobSHA256Pattern.MatchString(d.ScriptSHA) || d.Seconds < 1 || d.Seconds > int(labTimeout/time.Second) ||
		!validKeys(d.ResultKeys) {
		return jobDefinition{}, errors.New("invalid definition")
	}
	return d, nil
}

func (j *registeredJobs) list() (jobList, error) {
	out := jobList{Jobs: []jobInfo{}}
	root, err := (&labRunner{dir: j.registry, uid: j.legacy.uid}).stateRoot()
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return out, errors.New("registered job registry unavailable")
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		return out, errors.New("registered job registry unavailable")
	}
	defer dir.Close()
	entries, err := dir.ReadDir(129)
	if err != nil && !errors.Is(err, io.EOF) {
		return out, errors.New("registered job registry unavailable")
	}
	if len(entries) > 128 {
		return out, errors.New("registered job registry exceeds limit")
	}
	for _, e := range entries {
		name := e.Name()
		if filepath.Ext(name) != ".json" {
			continue
		}
		id := name[:len(name)-5]
		d, err := j.definition(id)
		if err != nil {
			out.Invalid++
			continue
		}
		out.Jobs = append(out.Jobs, jobInfo{d.ID, d.definitionRevision(), d.Seconds, d.ResultKeys})
	}
	slices.SortFunc(out.Jobs, func(a, b jobInfo) int { return bytes.Compare([]byte(a.ID), []byte(b.ID)) })
	return out, nil
}

func registeredID(job, request string) string {
	x := sha256.Sum256([]byte("devatlas-registered-job-v1\x00" + job + "\x00" + request))
	return "job-" + hex.EncodeToString(x[:16])
}

// Create only private, identifier-derived state directories under the
// existing S0 state directory. No new writable project directories required.
func (j *registeredJobs) prepare(id, run string, create bool) (*labRunner, error) {
	if !jobIDPattern.MatchString(id) || !registeredRunID.MatchString(run) {
		return nil, errors.New("invalid run identifiers")
	}
	dir := j.legacy.dir
	for _, part := range []string{"", "registered-runs", id, run} {
		dir = filepath.Join(dir, part)
		r := &labRunner{dir: dir, uid: j.legacy.uid}
		if create {
			if !r.trustedParents(dir) {
				return nil, errors.New("untrusted state path")
			}
			if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
				return nil, err
			}
		}
		root, err := r.stateRoot()
		if err != nil {
			return nil, err
		}
		root.Close()
	}
	return &labRunner{dir: dir, uid: j.legacy.uid, registeredID: run, sharedDir: j.legacy.dir}, nil
}

func (j *registeredJobs) start(in jobStartInput) jobStatus {
	if !jobIDPattern.MatchString(in.ID) || !requestIDPattern.MatchString(in.RequestID) {
		return jobBlocked("invalid_identifiers")
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	run := registeredID(in.ID, in.RequestID)
	if j.current != nil && j.currentJob == in.ID && j.current.registeredID == run {
		return asJobStatus(in.ID, j.current.status())
	}
	// Idempotency survives a changed/removed registry and connector restart.
	r, err := j.prepare(in.ID, run, false)
	if err == nil {
		s := r.status()
		if s.Stage != "idle" {
			return asJobStatus(in.ID, s)
		}
	} else if !os.IsNotExist(err) {
		return jobBlocked("state_unavailable")
	}
	d, err := j.definition(in.ID)
	if err != nil {
		return jobBlocked("definition_unavailable")
	}
	r, err = j.prepare(in.ID, run, true)
	if err != nil {
		return jobBlocked("state_unavailable")
	}
	r.python, r.script, r.revision, r.scriptSHA, r.timeout, r.resultKeys = labPython, d.Script, d.definitionRevision(), d.ScriptSHA, time.Duration(d.Seconds)*time.Second, d.ResultKeys
	s := r.start()
	if s.ID == run && s.Stage == "running" {
		j.current, j.currentJob = r, in.ID
	}
	return asJobStatus(in.ID, s)
}

func (j *registeredJobs) read(in jobRunInput) labStatus {
	if !jobIDPattern.MatchString(in.ID) || !registeredRunID.MatchString(in.RunID) {
		return labStatus{Stage: "blocked", Reason: "invalid_identifiers"}
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.current != nil && j.currentJob == in.ID && j.current.registeredID == in.RunID {
		return j.current.status()
	}
	r, err := j.prepare(in.ID, in.RunID, false)
	if os.IsNotExist(err) {
		return labStatus{Stage: "blocked", Reason: "run_not_found"}
	}
	if err != nil {
		return labStatus{Stage: "blocked", Reason: "state_unavailable"}
	}
	s := r.status()
	if s.Stage == "idle" {
		return labStatus{Stage: "blocked", Reason: "run_not_found"}
	}
	return s
}

func (j *registeredJobs) status(in jobRunInput) jobStatus {
	s := j.read(in)
	if s.ID == "" {
		return asJobStatus("", s)
	}
	return asJobStatus(in.ID, s)
}
func (j *registeredJobs) result(in jobRunInput) jobResult {
	s := j.read(in)
	if s.ID == "" {
		return jobResult{jobStatus: asJobStatus("", s)}
	}
	out := jobResult{jobStatus: asJobStatus(in.ID, s)}
	if s.Stage == "succeeded" {
		out.Metrics = s.Metrics
	}
	return out
}
func (j *registeredJobs) stop(in jobRunInput) jobStatus {
	if !jobIDPattern.MatchString(in.ID) || !registeredRunID.MatchString(in.RunID) {
		return jobBlocked("invalid_identifiers")
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.current == nil || j.currentJob != in.ID || j.current.registeredID != in.RunID {
		return jobBlocked("not_owned_running")
	}
	return asJobStatus(in.ID, j.current.stop(in.RunID))
}

func addRegisteredJobTools(server *mcp.Server, cfg accessConfig, j *registeredJobs) {
	allowed := func(ctx context.Context, req *mcp.CallToolRequest) error {
		info := auth.TokenInfoFromContext(ctx)
		if info == nil && req != nil && req.Extra != nil {
			info = req.Extra.TokenInfo
		}
		if !cfg.jobsControlAllowed(info) {
			return errors.New("registered job control is not authorized for this token")
		}
		return nil
	}
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true}
	mcp.AddTool(server, &mcp.Tool{Name: "list_registered_jobs", Description: "List operator-approved job IDs, revisions and limits. Never returns paths or source.", Annotations: readOnly},
		func(ctx context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, jobList, error) {
			if err := allowed(ctx, req); err != nil {
				return nil, jobList{}, err
			}
			out, err := j.list()
			return nil, out, err
		})
	mcp.AddTool(server, &mcp.Tool{Name: "start_registered_job", Description: "Start an approved job by ID. Reuse the same request ID to retrieve its existing run without relaunching it. Only one registered or legacy Lab run may be active."},
		func(ctx context.Context, req *mcp.CallToolRequest, in jobStartInput) (*mcp.CallToolResult, jobStatus, error) {
			if err := allowed(ctx, req); err != nil {
				return nil, jobStatus{}, err
			}
			return nil, j.start(in), nil
		})
	mcp.AddTool(server, &mcp.Tool{Name: "get_registered_job_status", Description: "Read a registered run's stable ID, stage, revision and fixed reason code.", Annotations: readOnly},
		func(ctx context.Context, req *mcp.CallToolRequest, in jobRunInput) (*mcp.CallToolResult, jobStatus, error) {
			if err := allowed(ctx, req); err != nil {
				return nil, jobStatus{}, err
			}
			return nil, j.status(in), nil
		})
	mcp.AddTool(server, &mcp.Tool{Name: "stop_registered_job", Description: "Stop the active owned run using its registered job and run IDs. Never accepts a PID."},
		func(ctx context.Context, req *mcp.CallToolRequest, in jobRunInput) (*mcp.CallToolResult, jobStatus, error) {
			if err := allowed(ctx, req); err != nil {
				return nil, jobStatus{}, err
			}
			return nil, j.stop(in), nil
		})
	mcp.AddTool(server, &mcp.Tool{Name: "get_registered_job_result", Description: "Read only a successful run's approved numeric summary metrics; never raw output or documents.", Annotations: readOnly},
		func(ctx context.Context, req *mcp.CallToolRequest, in jobRunInput) (*mcp.CallToolResult, jobResult, error) {
			if err := allowed(ctx, req); err != nil {
				return nil, jobResult{}, err
			}
			return nil, j.result(in), nil
		})
}
