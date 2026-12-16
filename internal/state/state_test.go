package state

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func check(t *testing.T, name string, ok bool, detail ...any) {
	t.Helper()
	if !ok {
		t.Errorf("FAIL %s %v", name, detail)
	}
}

func TestIdleBackoff(t *testing.T) {
	store := NewStore(10)
	p := NewPoller(nil, store, nil, nil, 1.0, 5.0)
	counts := func(a, w, pa int) *Snapshot {
		return &Snapshot{Counts: &Counts{Active: a, Waiting: w, Paused: pa}}
	}
	check(t, "a live download keeps the fast tick", !p.isIdle(counts(1, 0, 0)))
	check(t, "a queued download keeps the fast tick", !p.isIdle(counts(0, 2, 0)))
	check(t, "nothing live and nobody watching goes idle", p.isIdle(counts(0, 0, 0)))
	ch := store.Subscribe()
	check(t, "a connected UI keeps the fast tick", !p.isIdle(counts(0, 0, 0)))
	store.Unsubscribe(ch)
	check(t, "dropping the last UI allows idling again", p.isIdle(counts(0, 0, 0)))
	p.idle = true
	check(t, "idle uses the slower interval", p.CurrentInterval() == 5.0)
	p.Poke()
	check(t, "any command drops back to the fast tick immediately", !p.idle && p.CurrentInterval() == 1.0)
}

func TestMeasuredSpeed(t *testing.T) {
	p := &Poller{progress: map[string][]sample{}}
	sampleAt := func(done int64, at float64) any {
		row := &Row{GID: "a", Completed: done}
		p.measureSpeed(row, at)
		if row.MeasuredSpeed == nil {
			return nil
		}
		return *row.MeasuredSpeed
	}
	check(t, "no measurement on the first sighting", sampleAt(1_000_000, 100.0) == nil)
	check(t, "no measurement until the window is wide enough", sampleAt(1_500_000, 100.5) == nil)
	check(t, "speed is the byte delta across the window", sampleAt(3_000_000, 102.0) == int64(1_000_000))

	clear(p.progress)
	sampleAt(0, 200)
	sampleAt(0, 201)
	lumpy, _ := sampleAt(600_000, 202).(int64)
	check(t, "a lumpy but healthy download is not measured as stalled", lumpy > 250_000, lumpy)

	clear(p.progress)
	sampleAt(1_000_000, 300)
	sampleAt(1_000_000, 301.5)
	check(t, "a genuinely stalled download measures zero even if aria2 claims speed",
		sampleAt(1_000_000, 303) == int64(0))

	clear(p.progress)
	sampleAt(1_000_000, 400)
	check(t, "a restarted file reports no measurement rather than a negative speed", sampleAt(500_000, 402) == nil)
}

func TestShownSpeed(t *testing.T) {
	check(t, "aria2's figure when the measured one agrees",
		ShownSpeed(FromMap(map[string]any{"downloadSpeed": int64(300000), "measuredSpeed": int64(290000)})) == 300000)
	check(t, "the measured one when aria2's average lags a stall",
		ShownSpeed(FromMap(map[string]any{"downloadSpeed": int64(300000), "measuredSpeed": int64(0)})) == 0)
	check(t, "qBittorrent's own figure, nothing measured against it",
		ShownSpeed(FromMap(map[string]any{"engine": "qbittorrent", "downloadSpeed": int64(293000), "measuredSpeed": int64(0)})) == 293000)
	check(t, "aria2's figure before anything is measured",
		ShownSpeed(FromMap(map[string]any{"downloadSpeed": int64(1000), "measuredSpeed": nil})) == 1000)
}

func dump(v any) string { raw, _ := json.Marshal(v); return string(raw) }

func TestMetadataRows(t *testing.T) {
	meta := Normalize(map[string]any{
		"gid": "m1", "status": "complete", "totalLength": "12361", "completedLength": "12361",
		"infoHash": "abc", "followedBy": []any{"r1"},
		"bittorrent": map[string]any{"info": map[string]any{"name": "[METADATA]Some.Release.mkv"}},
		"files":      []any{map[string]any{"path": "[METADATA]Some.Release.mkv", "uris": []any{}}},
	})
	check(t, "the metadata fetch is recognised", meta.IsMetadata == true)
	check(t, "and shown as the torrent it is fetching", meta.Name == "Some.Release.mkv", meta.Name)
	finished := Normalize(map[string]any{
		"gid": "m2", "status": "complete", "totalLength": "12361", "completedLength": "12361",
		"infoHash": "abc", "followedBy": []any{"r2"},
		"bittorrent": map[string]any{"announceList": []any{[]any{"http://tracker.example/announce"}}},
		"files":      []any{map[string]any{"path": "[METADATA][Group] Some Release (Multi-Subs)", "uris": []any{}}},
	})
	check(t, "a finished fetch with no torrent info is still recognised", finished.IsMetadata == true, dump(finished))
	named := Normalize(map[string]any{
		"gid": "r3", "status": "complete", "totalLength": "10", "completedLength": "10",
		"bittorrent": map[string]any{"info": map[string]any{"name": "[METADATA]weird.but.real"}},
		"files":      []any{map[string]any{"path": "/home/me/Downloads/[METADATA]weird.but.real", "uris": []any{}}},
	})
	check(t, "a real file that happens to carry the prefix is left alone", named.IsMetadata == false, dump(named))
	real := Normalize(map[string]any{
		"gid": "r1", "status": "active", "totalLength": "10", "completedLength": "1",
		"infoHash": "abc", "following": "m1",
		"bittorrent": map[string]any{"info": map[string]any{"name": "Some.Release.mkv"}},
		"files":      []any{map[string]any{"path": "/dl/Some.Release.mkv", "uris": []any{}}},
	})
	check(t, "the torrent itself is not", real.IsMetadata == false)
}

func TestSnapshotJSON(t *testing.T) {
	raw, _ := json.Marshal(NewSnapshot())
	check(t, "the first snapshot is the empty sections",
		string(raw) == `{"aria2":{},"counts":{},"downloads":[],"global":{},"rules":{},"ts":0}`, string(raw))
	s := NewSnapshot()
	s.SetExtra("vpn", map[string]any{"on": true})
	s.Downloads = []*Row{{GID: "g", Engine: EngineAria2, Status: StatusActive, Name: "a&b<c>"}}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	out := buf.String()
	check(t, "extras sit at the top level", strings.Contains(out, `"vpn":{"on":true}`), out)
	check(t, "the stream's encoder decides HTML escaping", strings.Contains(out, `"name":"a&b<c>"`), out)
	c := s.Copy()
	c.SetExtra("vpn", nil)
	check(t, "a copy has its own sections", s.Extra("vpn") != nil)
}
