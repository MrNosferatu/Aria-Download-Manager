package media

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
)

// Final job states.
var Final = map[string]bool{"complete": true, "error": true, "cancelled": true}

// EventFunc reports to the event log.
type EventFunc func(level, msg string, extra map[string]any)

// ffmpegHeaders: one CRLF-joined blob, User-Agent apart.
func ffmpegHeaders(headers map[string]string) string {
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var lines []string
	for _, k := range keys {
		if headers[k] != "" && strings.ToLower(k) != "user-agent" {
			lines = append(lines, k+": "+headers[k])
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\r\n") + "\r\n"
}

// Job is one ffmpeg download.
type Job struct {
	ID, Name, Path string
	Variant        map[string]any
	Status         string
	Progress       float64
	Completed      int64
	Duration       *float64
	OutTime        float64
	Speed, Error   string
	Proxy          string
	StartedAt      float64
	FinishedAt     *float64
	proc           *exec.Cmd
	exited         bool
}

func now() float64 { return float64(time.Now().UnixNano()) / 1e9 }

func (j *Job) eta() any {
	if j.Status != "running" || j.Duration == nil || *j.Duration == 0 || j.OutTime <= 0 {
		return nil
	}
	rate := 0.0
	if strings.HasSuffix(j.Speed, "x") {
		if f, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimRight(j.Speed, "x")), 64); err == nil {
			rate = f
		}
	}
	if rate <= 0 {
		return nil
	}
	e := pyx.RoundInt((*j.Duration - j.OutTime) / rate)
	if e < 0 {
		e = 0
	}
	return e
}

func (j *Job) asDict() map[string]any {
	var dur, fin any
	if j.Duration != nil {
		dur = *j.Duration
	}
	if j.FinishedAt != nil {
		fin = *j.FinishedAt
	}
	return map[string]any{
		"id": j.ID, "gid": "media:" + j.ID, "name": j.Name, "status": j.Status,
		"progress": pyx.Round(j.Progress, 2), "completed": j.Completed, "total": int64(0),
		"path": j.Path, "duration": dur, "outTime": pyx.Round(j.OutTime, 2), "speed": j.Speed,
		"eta": j.eta(), "error": j.Error, "quality": pyx.StrOr(j.Variant["quality"], ""),
		"kind": pyx.StrOr(j.Variant["kind"], ""), "startedAt": j.StartedAt, "finishedAt": fin,
	}
}

// Jobs runs and tracks the ffmpeg jobs.
type Jobs struct {
	mu           sync.Mutex
	jobs         map[string]*Job
	order        []string
	onEvent      EventFunc
	KeepFinished int
	sem          chan struct{}
}

// NewJobs with maxParallel concurrent ffmpeg runs.
func NewJobs(onEvent EventFunc, maxParallel, keepFinished int) *Jobs {
	if onEvent == nil {
		onEvent = func(string, string, map[string]any) {}
	}
	if maxParallel < 1 {
		maxParallel = 1
	}
	return &Jobs{jobs: map[string]*Job{}, onEvent: onEvent, KeepFinished: keepFinished, sem: make(chan struct{}, maxParallel)}
}

// FFmpegPath / FFprobePath, "" when not installed.
func FFmpegPath() string  { p, _ := exec.LookPath("ffmpeg"); return p }
func FFprobePath() string { p, _ := exec.LookPath("ffprobe"); return p }

// DurationOf asks ffprobe how long the stream is.
func (s *Jobs) DurationOf(u string, headers map[string]string, proxy string) *float64 {
	ffprobe := FFprobePath()
	if ffprobe == "" {
		return nil
	}
	argv := []string{"-v", "quiet", "-print_format", "json", "-show_format"}
	if blob := ffmpegHeaders(headers); blob != "" {
		argv = append(argv, "-headers", blob)
	}
	if ua := headers["User-Agent"]; ua != "" {
		argv = append(argv, "-user_agent", ua)
	}
	if proxy != "" {
		argv = append(argv, "-http_proxy", proxy)
	}
	argv = append(argv, u)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, ffprobe, argv...).Output()
	if err != nil && len(out) == 0 {
		return nil
	}
	if len(out) == 0 {
		out = []byte("{}")
	}
	var m map[string]any
	if json.Unmarshal(out, &m) != nil {
		return nil
	}
	f := pyx.M(m["format"])
	v, ok := f["duration"]
	if !ok || !pyx.Truthy(v) {
		return nil
	}
	d, ok := pyx.Float(v)
	if !ok {
		if s, isStr := v.(string); isStr {
			if x, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
				return &x
			}
		}
		return nil
	}
	return &d
}

func newID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Start a job.
func (s *Jobs) Start(variant map[string]any, name, directory string, headers map[string]string, proxy string) *Job {
	if headers == nil {
		headers = map[string]string{}
	}
	j := &Job{ID: newID(), Name: name, Path: filepath.Join(config.Expand(directory), name),
		Variant: variant, Status: "queued", Proxy: proxy, StartedAt: now()}
	s.mu.Lock()
	s.jobs[j.ID] = j
	s.order = append(s.order, j.ID)
	s.mu.Unlock()
	go s.run(j, headers)
	s.trim()
	return j
}

func (s *Jobs) argv(j *Job, headers map[string]string) []string {
	argv := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}
	source := func(u string) []string {
		var part []string
		if blob := ffmpegHeaders(headers); blob != "" {
			part = append(part, "-headers", blob)
		}
		if ua := headers["User-Agent"]; ua != "" {
			part = append(part, "-user_agent", ua)
		}
		if j.Proxy != "" {
			part = append(part, "-http_proxy", j.Proxy)
		}
		return append(part, "-i", u)
	}
	argv = append(argv, source(pyx.Str(j.Variant["url"]))...)
	audioURL := pyx.StrOr(j.Variant["audioUrl"], "")
	if pyx.Truthy(j.Variant["needsAudio"]) && audioURL != "" {
		argv = append(argv, source(audioURL)...)
		argv = append(argv, "-map", "0:v:0", "-map", "1:a:0")
	} else {
		argv = append(argv, "-map", "0")
	}
	return append(argv, "-c", "copy", "-bsf:a", "aac_adtstoasc", "-movflags", "+faststart",
		"-progress", "pipe:1", "-nostats", j.Path)
}

func (s *Jobs) finish(j *Job) {
	t := now()
	j.FinishedAt = &t
}

func (s *Jobs) run(j *Job, headers map[string]string) {
	ffmpeg := FFmpegPath()
	if ffmpeg == "" {
		s.mu.Lock()
		j.Status = "error"
		j.Error = "ffmpeg is not installed — it is what fetches and muxes a stream"
		s.finish(j)
		s.mu.Unlock()
		s.onEvent("error", j.Name+": "+j.Error, nil)
		return
	}
	s.sem <- struct{}{}
	defer func() { <-s.sem }()
	s.mu.Lock()
	cancelled := j.Status == "cancelled"
	s.mu.Unlock()
	if cancelled {
		return
	}
	dur := s.DurationOf(pyx.Str(j.Variant["url"]), headers, j.Proxy)
	s.mu.Lock()
	if j.Status == "cancelled" {
		s.mu.Unlock()
		return
	}
	j.Duration = dur
	j.Status = "running"
	s.mu.Unlock()
	_ = os.MkdirAll(filepath.Dir(j.Path), 0o755)
	cmd := exec.Command(ffmpeg, s.argv(j, headers)...)
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		s.mu.Lock()
		j.Status = "error"
		j.Error = err.Error()
		s.finish(j)
		s.mu.Unlock()
		s.onEvent("error", j.Name+": "+err.Error(), nil)
		return
	}
	s.mu.Lock()
	j.proc = cmd
	s.mu.Unlock()
	s.onEvent("info", fmt.Sprintf("Downloading %s (%s)", j.Name, pyx.StrOr(j.Variant["quality"], "")), nil)
	done := make(chan struct{})
	go func() { s.readProgress(j, stdout); close(done) }()
	errOut, _ := io.ReadAll(stderr)
	<-done
	err := cmd.Wait()
	code := 0
	if err != nil {
		code = -1
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				code = -int(ws.Signal())
			}
		}
	}
	s.mu.Lock()
	j.exited = true
	s.finish(j)
	if j.Status == "cancelled" {
		s.mu.Unlock()
		discard(j)
		return
	}
	if code == 0 {
		j.Status = "complete"
		j.Progress = 100
		if st, err := os.Stat(j.Path); err == nil {
			j.Completed = st.Size()
		}
		s.mu.Unlock()
		s.onEvent("info", "Finished "+j.Name, nil)
		return
	}
	j.Status = "error"
	msg := strings.TrimSpace(strings.ToValidUTF8(string(errOut), "�"))
	if r := []rune(msg); len(r) > 400 {
		msg = string(r[len(r)-400:])
	}
	if msg == "" {
		msg = fmt.Sprintf("ffmpeg exited with %d", code)
	}
	j.Error = msg
	s.mu.Unlock()
	s.onEvent("error", j.Name+": "+msg, nil)
	discard(j)
}

func (s *Jobs) readProgress(j *Job, r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		key, value, _ := strings.Cut(line, "=")
		s.mu.Lock()
		switch key {
		case "out_time_ms":
			if n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil {
				j.OutTime = float64(n) / 1e6
				if j.Duration != nil && *j.Duration != 0 {
					j.Progress = min(99.9, 100*j.OutTime / *j.Duration)
				}
			}
		case "total_size":
			if n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil {
				j.Completed = n
			}
		case "speed":
			j.Speed = strings.TrimSpace(value)
		}
		s.mu.Unlock()
	}
}

// discard: a half-muxed container is not playable.
func discard(j *Job) { _ = os.Remove(j.Path) }

// Cancel a job that is still going.
func (s *Jobs) Cancel(id string, deleteFile bool) bool {
	s.mu.Lock()
	j := s.jobs[id]
	if j == nil || Final[j.Status] {
		s.mu.Unlock()
		return false
	}
	j.Status = "cancelled"
	if j.proc != nil && !j.exited && j.proc.Process != nil {
		_ = j.proc.Process.Signal(syscall.SIGTERM)
	}
	s.mu.Unlock()
	if deleteFile {
		discard(j)
	}
	s.onEvent("info", "Cancelled "+j.Name, nil)
	return true
}

// Get a job by id.
func (s *Jobs) Get(id string) *Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.jobs[id]
}

func (s *Jobs) trim() {
	s.mu.Lock()
	defer s.mu.Unlock()
	var finished []*Job
	for _, id := range s.order {
		if j := s.jobs[id]; j != nil && Final[j.Status] {
			finished = append(finished, j)
		}
	}
	sort.SliceStable(finished, func(a, b int) bool { return fin(finished[a]) < fin(finished[b]) })
	drop := len(finished) - s.KeepFinished
	for i := 0; i < drop; i++ {
		delete(s.jobs, finished[i].ID)
	}
	kept := s.order[:0]
	for _, id := range s.order {
		if s.jobs[id] != nil {
			kept = append(kept, id)
		}
	}
	s.order = kept
}

func fin(j *Job) float64 {
	if j.FinishedAt == nil {
		return 0
	}
	return *j.FinishedAt
}

// Shutdown cancels everything still going.
func (s *Jobs) Shutdown() {
	s.mu.Lock()
	var ids []string
	for _, id := range s.order {
		if j := s.jobs[id]; j != nil && !Final[j.Status] {
			ids = append(ids, id)
		}
	}
	s.mu.Unlock()
	for _, id := range ids {
		s.Cancel(id, true)
	}
}

// PublicState for the snapshot.
func (s *Jobs) PublicState() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []*Job
	for _, id := range s.order {
		if j := s.jobs[id]; j != nil {
			list = append(list, j)
		}
	}
	// reverse=True by startedAt, stable: Python keeps insertion order for ties.
	sort.SliceStable(list, func(a, b int) bool { return list[a].StartedAt > list[b].StartedAt })
	jobs := make([]any, 0, len(list))
	active := int64(0)
	for _, j := range list {
		jobs = append(jobs, j.asDict())
		if j.Status == "running" {
			active++
		}
	}
	return map[string]any{"available": FFmpegPath() != "", "jobs": jobs, "active": active}
}

// AsDict is the job as the API shows it.
func (s *Jobs) AsDict(j *Job) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return j.asDict()
}
