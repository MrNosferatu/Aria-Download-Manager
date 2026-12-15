// Package modes holds slow mode and download-only torrents.
package modes

import (
	"context"
	"fmt"
	"sync"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/aria2"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/limits"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
)

// EventFunc logs to the manager's events.
type EventFunc func(level, msg string, extra map[string]any)

// QBLimits is what slow mode needs from qBittorrent.
type QBLimits interface {
	ApplyDownloadLimit(ctx context.Context) error
}

// SlowMode is one switch that caps every download, and gives the speed back.
type SlowMode struct {
	cfg     *config.Config
	rpc     *aria2.Client
	QB      QBLimits
	onEvent EventFunc
}

// NewSlowMode wires it.
func NewSlowMode(cfg *config.Config, rpc *aria2.Client, qb QBLimits, onEvent EventFunc) *SlowMode {
	return &SlowMode{cfg: cfg, rpc: rpc, QB: qb, onEvent: onEvent}
}

// Enabled is slow_mode.enabled.
func (s *SlowMode) Enabled() bool { return limits.SlowEnabled(s.cfg) }

// Limit is the slow limit.
func (s *SlowMode) Limit() string { return limits.SlowLimit(s.cfg) }

// Apply puts the limit that should be in force on aria2 and qBittorrent.
func (s *SlowMode) Apply(ctx context.Context) error {
	if _, err := s.rpc.ChangeGlobalOption(ctx, map[string]any{"max-overall-download-limit": limits.LiveLimit(s.cfg)}); err != nil {
		return err
	}
	if s.QB != nil {
		return s.QB.ApplyDownloadLimit(ctx)
	}
	return nil
}

// Set turns it on or off (on nil: unchanged) and/or changes the limit.
func (s *SlowMode) Set(ctx context.Context, on *bool, newLimit *string) error {
	values := map[string]any{}
	changedLimit := false
	if newLimit != nil {
		l, err := limits.ValidSlowLimit(*newLimit)
		if err != nil {
			return err
		}
		changedLimit = l != s.Limit()
		values["download_limit"] = l
	}
	was := s.Enabled()
	if on != nil {
		values["enabled"] = *on
	}
	s.cfg.SetSaved("slow_mode", values)
	if err := s.cfg.Save(); err != nil {
		return err
	}
	now := s.Enabled()
	if now != was || (now && changedLimit) {
		if err := s.Apply(ctx); err != nil {
			return err
		}
	}
	if now != was {
		if now {
			s.onEvent("info", fmt.Sprintf("Slow mode on: downloads capped at %s/s", s.Limit()), nil)
		} else {
			s.onEvent("info", "Slow mode off: normal speed", nil)
		}
	}
	return nil
}

// PublicState for the snapshot.
func (s *SlowMode) PublicState() map[string]any {
	return map[string]any{"enabled": s.Enabled(), "limit": s.Limit()}
}

// ---- download-only torrents ---------------------------------------------

const (
	// NoSeedTime: aria2 cannot unset seed-time, so "no limit" is ten years.
	NoSeedTime = "5256000"
	// DownloadOnlyKey is the pseudo-option the UIs read and write.
	DownloadOnlyKey = "download-only"
)

// DownloadOnlyOptions turn a torrent into download-only.
func DownloadOnlyOptions() map[string]any {
	return map[string]any{"seed-time": "0", "max-upload-limit": limits.UploadFloor}
}

// IsDownloadOnly: does this option set mean download-only?
func IsDownloadOnly(options map[string]any) bool {
	return pyx.Str(options["seed-time"]) == "0" && pyx.Str(options["max-upload-limit"]) == limits.UploadFloor
}

// DownloadOnly takes from the swarm and gives back as little as possible.
type DownloadOnly struct {
	cfg     *config.Config
	rpc     *aria2.Client
	onEvent EventFunc

	mu       sync.Mutex
	stopping map[string]bool
	// Exempt: torrents kept seeding on purpose (file priorities).
	Exempt func(gid string) bool
}

// NewDownloadOnly wires it.
func NewDownloadOnly(cfg *config.Config, rpc *aria2.Client, onEvent EventFunc) *DownloadOnly {
	return &DownloadOnly{cfg: cfg, rpc: rpc, onEvent: onEvent, stopping: map[string]bool{},
		Exempt: func(string) bool { return false }}
}

// Enabled is torrent.download_only.
func (d *DownloadOnly) Enabled() bool { return d.cfg.Bool("torrent.download_only", false) }

// ConfiguredUploadLimit from Settings.
func (d *DownloadOnly) ConfiguredUploadLimit() string {
	v := pyx.M(d.cfg.Get("aria2.options"))["max-overall-upload-limit"]
	if !pyx.Truthy(v) {
		return "0"
	}
	return pyx.Str(v)
}

// Prepare resolves the pseudo-option in a new download's options: an explicit
// one from the add form wins, else the global setting decides.
func (d *DownloadOnly) Prepare(options map[string]any) map[string]any {
	out := pyx.CopyShallow(options)
	wanted, has := out[DownloadOnlyKey]
	delete(out, DownloadOnlyKey)
	on := d.Enabled()
	if has && wanted != nil {
		on = limits.Truthy(wanted)
	}
	if on {
		for k, v := range DownloadOnlyOptions() {
			if _, ok := out[k]; !ok {
				out[k] = v
			}
		}
	}
	return out
}

// Translate resolves download-only in a per-download option edit.
func (d *DownloadOnly) Translate(options map[string]any) map[string]any {
	out := pyx.CopyShallow(options)
	wanted, has := out[DownloadOnlyKey]
	delete(out, DownloadOnlyKey)
	if !has || wanted == nil {
		return out
	}
	if limits.Truthy(wanted) {
		for k, v := range DownloadOnlyOptions() {
			out[k] = v
		}
		return out
	}
	configured := pyx.M(d.cfg.Get("aria2.options"))
	out["seed-time"] = NoSeedTime
	if pyx.Truthy(configured["seed-time"]) {
		out["seed-time"] = pyx.Str(configured["seed-time"])
	}
	cur := any(limits.UploadFloor)
	if v, ok := out["max-upload-limit"]; ok {
		cur = v
	}
	if pyx.Str(cur) == limits.UploadFloor {
		out["max-upload-limit"] = "0"
		if pyx.Truthy(configured["max-upload-limit"]) {
			out["max-upload-limit"] = pyx.Str(configured["max-upload-limit"])
		}
	}
	return out
}

// Apply makes aria2's overall upload cap match the setting.
func (d *DownloadOnly) Apply(ctx context.Context) error {
	limit := d.ConfiguredUploadLimit()
	if d.Enabled() {
		limit = limits.UploadFloor
	}
	_, err := d.rpc.ChangeGlobalOption(ctx, map[string]any{"max-overall-upload-limit": limit})
	return err
}

// Set turns it on or off.
func (d *DownloadOnly) Set(ctx context.Context, enabled bool) error {
	d.cfg.SetSaved("torrent", map[string]any{"download_only": enabled})
	if err := d.cfg.Save(); err != nil {
		return err
	}
	if err := d.Apply(ctx); err != nil {
		return err
	}
	d.mu.Lock()
	d.stopping = map[string]bool{}
	d.mu.Unlock()
	if enabled {
		d.onEvent("info", "Torrents: download only", nil)
	} else {
		d.onEvent("info", "Torrents: seeding allowed", nil)
	}
	return nil
}

// PublicState for the snapshot.
func (d *DownloadOnly) PublicState() map[string]any {
	return map[string]any{"downloadOnly": d.Enabled()}
}

// Observe stops any torrent that is seeding while the setting is on.
func (d *DownloadOnly) Observe(snapshot map[string]any) {
	enabled := d.Enabled()
	live := map[string]bool{}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, row := range state.Rows(snapshot) {
		gid := pyx.Str(row["gid"])
		live[gid] = true
		if !(enabled && pyx.Truthy(row["seeder"]) && row["status"] == "active") {
			continue
		}
		if d.stopping[gid] || d.Exempt(gid) {
			continue
		}
		d.stopping[gid] = true
		name := pyx.Str(row["name"])
		if _, ok := row["name"]; !ok {
			name = gid
		}
		go d.stopSeeding(gid, name)
	}
	for g := range d.stopping {
		if !live[g] {
			delete(d.stopping, g)
		}
	}
}

func (d *DownloadOnly) stopSeeding(gid, name string) {
	ctx, cancel := context.WithTimeout(context.Background(), d.rpc.Timeout)
	defer cancel()
	if _, err := d.rpc.ChangeOption(ctx, gid, DownloadOnlyOptions()); err != nil {
		d.mu.Lock()
		delete(d.stopping, gid)
		d.mu.Unlock()
		d.onEvent("error", fmt.Sprintf("Could not stop seeding %s: %s", name, err.Error()), map[string]any{"gid": gid})
		return
	}
	d.onEvent("info", fmt.Sprintf("Stopped seeding %s (download only)", name), map[string]any{"gid": gid})
}
