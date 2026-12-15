// Package session is the session pause: halt every transfer without pausing
// the downloads, like qBittorrent's "pause session".
//
// Underneath, every download that was running or queued is paused and held,
// remembered with the status it had. While paused, the snapshot shows held
// downloads as they were (at 0 B/s), new adds go in paused and held, resuming
// one holds it, pausing a held one lets go of it, and the poller re-pauses
// anything that slipped past. The state survives a restart.
package session

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/aria2"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/history"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
)

// Kinds "Pause all" / "Resume all" may be limited to.
var Kinds = []string{"all", "torrent", "direct"}

// QBPrefix marks qBittorrent's gids.
const QBPrefix = "qb-"

// IsQB reports whether a gid is qBittorrent's.
func IsQB(gid string) bool { return strings.HasPrefix(gid, QBPrefix) }

// HashOf a qBittorrent gid.
func HashOf(gid string) string { return strings.ToLower(strings.TrimPrefix(gid, QBPrefix)) }

func live(s any) bool  { return s == "active" || s == "waiting" }
func final(s any) bool { return s == "complete" || s == "error" || s == "removed" }

// KindOf is "torrent" for a torrent or magnet (either engine), else "direct".
func KindOf(row map[string]any) string {
	if e, ok := row["engine"]; ok && e != "aria2" {
		return "torrent"
	}
	if pyx.Truthy(row["isTorrent"]) || pyx.Truthy(row["isMetadata"]) {
		return "torrent"
	}
	if strings.HasPrefix(strings.ToLower(pyx.StrOr(row["firstUri"], "")), "magnet:") {
		return "torrent"
	}
	return "direct"
}

// Matches a row against a kind.
func Matches(row map[string]any, kind string) bool {
	return kind == "" || kind == "all" || KindOf(row) == kind
}

// QB is what the session needs from qBittorrent.
type QB interface {
	ResumeTorrents(ctx context.Context, hashes []string) error
	StopTorrents(ctx context.Context, hashes []string) error
}

// Session is the pause.
type Session struct {
	path    string
	onEvent func(level, msg string, extra map[string]any)

	mu        sync.Mutex
	paused    bool
	since     any
	held      map[string]string
	heldOrder []string
	rpc       *aria2.Client
	qb        QB
}

// New loads the saved state.
func New(path string, onEvent func(level, msg string, extra map[string]any)) *Session {
	if onEvent == nil {
		onEvent = func(string, string, map[string]any) {}
	}
	s := &Session{path: path, onEvent: onEvent, held: map[string]string{}}
	s.load()
	return s
}

// Bind wires the engines it pauses through; they ask it before starting anything.
func (s *Session) Bind(rpc *aria2.Client, qb QB) {
	s.rpc, s.qb = rpc, qb
	rpc.SetSessionGate(s)
}

func (s *Session) load() {
	if s.path == "" {
		return
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var data any
	if history.Decode(raw, &data) != nil {
		return
	}
	m, ok := data.(map[string]any)
	if !ok {
		return
	}
	s.paused = pyx.Truthy(m["paused"])
	if !s.paused {
		return
	}
	s.since = m["since"]
	heldMap := pyx.M(m["held"])
	for _, g := range pyx.SortedKeys(heldMap) {
		if st, ok := heldMap[g].(string); ok && live(st) {
			s.held[g] = st
			s.heldOrder = append(s.heldOrder, g)
		}
	}
}

func (s *Session) saveLocked() {
	if s.path == "" {
		return
	}
	held := map[string]any{}
	for g, st := range s.held {
		held[g] = st
	}
	raw, _ := json.Marshal(map[string]any{"paused": s.paused, "since": s.since, "held": held})
	err := os.MkdirAll(filepath.Dir(s.path), 0o755)
	if err == nil {
		tmp := strings.TrimSuffix(s.path, filepath.Ext(s.path)) + ".tmp"
		if err = os.WriteFile(tmp, raw, 0o644); err == nil {
			err = os.Rename(tmp, s.path)
		}
	}
	if err != nil {
		go s.onEvent("error", "Could not save the session pause: "+err.Error(), nil)
	}
}

func (s *Session) addHeld(gid, status string) {
	if _, ok := s.held[gid]; !ok {
		s.heldOrder = append(s.heldOrder, gid)
	}
	s.held[gid] = status
}

func (s *Session) delHeld(gid string) bool {
	if _, ok := s.held[gid]; !ok {
		return false
	}
	delete(s.held, gid)
	for i, g := range s.heldOrder {
		if g == gid {
			s.heldOrder = append(s.heldOrder[:i:i], s.heldOrder[i+1:]...)
			break
		}
	}
	return true
}

// Paused reports the session state.
func (s *Session) Paused() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.paused }

// Hold remembers a download to start when the session resumes.
func (s *Session) Hold(gid string) { s.HoldAs(gid, "waiting") }

// HoldAs holds with a status.
func (s *Session) HoldAs(gid, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gid == "" {
		return
	}
	if _, ok := s.held[gid]; ok {
		return
	}
	if !live(status) {
		status = "waiting"
	}
	s.addHeld(gid, status)
	s.saveLocked()
}

// Release lets go of a held download (the user paused it); was it held?
func (s *Session) Release(gid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.delHeld(gid) {
		return false
	}
	s.saveLocked()
	return true
}

// Held is the held gids, in the order they were held.
func (s *Session) Held() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string{}, s.heldOrder...)
}

// IsHeld reports whether a gid is held.
func (s *Session) IsHeld(gid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.held[gid]
	return ok
}

func (s *Session) halt(ctx context.Context, gid string) bool {
	if IsQB(gid) {
		return s.qb != nil && s.qb.StopTorrents(ctx, []string{HashOf(gid)}) == nil
	}
	_, err := s.rpc.Call(ctx, "aria2.forcePause", gid)
	return err == nil
}

// Pause halts every running and queued download; how many were held.
func (s *Session) Pause(ctx context.Context, rows []map[string]any) int {
	s.mu.Lock()
	if !s.paused {
		s.paused = true
		s.since = state.Now()
	}
	s.mu.Unlock()
	count := 0
	for _, row := range rows {
		gid := pyx.S(row["gid"])
		if gid == "" || !live(row["status"]) || s.IsHeld(gid) {
			continue
		}
		if s.halt(ctx, gid) {
			s.mu.Lock()
			s.addHeld(gid, pyx.Str(row["status"]))
			s.mu.Unlock()
			count++
		}
	}
	s.mu.Lock()
	s.saveLocked()
	s.mu.Unlock()
	s.onEvent("info", fmt.Sprintf("Transfers halted: %d download(s) held where they are", count), nil)
	return count
}

// Resume starts everything the pause held, in order; how many.
func (s *Session) Resume(ctx context.Context) int {
	s.mu.Lock()
	held := s.heldOrder
	s.held, s.heldOrder = map[string]string{}, nil
	s.paused, s.since = false, nil
	s.saveLocked()
	s.mu.Unlock()
	started := 0
	for _, gid := range held {
		var err error
		if IsQB(gid) {
			if s.qb == nil {
				continue
			}
			err = s.qb.ResumeTorrents(ctx, []string{HashOf(gid)})
		} else {
			_, err = s.rpc.Call(ctx, "aria2.unpause", gid)
		}
		if err == nil {
			started++
		}
	}
	s.onEvent("info", fmt.Sprintf("Transfers resumed: %d download(s) carry on", started), nil)
	return started
}

// Enforce keeps the session halted, then shows held downloads as they were.
// qbSeen: qBittorrent's rows are present this tick (when it is not answering
// its held torrents are kept).
func (s *Session) Enforce(ctx context.Context, rows []map[string]any, qbSeen bool) {
	if !s.Paused() {
		return
	}
	byGID := map[string]map[string]any{}
	var order []string
	for _, row := range rows {
		if g := pyx.S(row["gid"]); g != "" {
			if _, dup := byGID[g]; !dup {
				order = append(order, g)
			}
			byGID[g] = row
		}
	}
	s.mu.Lock()
	changed := false
	for _, gid := range append([]string{}, s.heldOrder...) {
		row := byGID[gid]
		if row == nil {
			if IsQB(gid) && !qbSeen {
				continue
			}
			s.delHeld(gid) // removed meanwhile
			changed = true
		} else if row["status"] == "error" || (final(row["status"]) && !IsQB(gid)) {
			// A stopped seeding torrent reads as complete in qBittorrent: that
			// one is held all the same, to share again on resume.
			s.delHeld(gid)
			changed = true
		}
	}
	s.mu.Unlock()
	for _, gid := range order {
		row := byGID[gid]
		if !live(row["status"]) {
			continue
		}
		// Running although the session is paused: halt it, and start it
		// with the rest.
		if s.halt(ctx, gid) {
			s.mu.Lock()
			if _, ok := s.held[gid]; !ok {
				s.addHeld(gid, pyx.Str(row["status"]))
				changed = true
			}
			s.mu.Unlock()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if changed {
		s.saveLocked()
	}
	for gid, status := range s.held {
		row := byGID[gid]
		if row == nil {
			continue
		}
		row["status"] = status
		row["sessionHeld"] = true
		row["downloadSpeed"] = int64(0)
		row["uploadSpeed"] = int64(0)
		row["speed"] = int64(0)
		row["measuredSpeed"] = int64(0)
		row["eta"] = nil
		row["connections"] = int64(0)
	}
}

// PublicState for the API.
func (s *Session) PublicState() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return map[string]any{"paused": s.paused, "since": s.since, "held": len(s.held)}
}
