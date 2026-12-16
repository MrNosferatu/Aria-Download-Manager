package rules

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/state"
)

// MoveToBack is the action that sends a download behind everything waiting
// in its queue, so the next one gets its slot.
const MoveToBack = "move_to_back"

// StalledRuleName is the rule Settings → BitTorrent turns on
// (torrent.stalled_to_back).
const StalledRuleName = "Stalled torrent to the back of the queue"

// stalledRule is that rule, or nil while it is off.
func stalledRule(v *config.View) *Rule {
	t := v.Torrent
	if t.StalledMinutes <= 0 {
		return nil
	}
	below := float64(t.StalledBelow)
	return &Rule{Name: StalledRuleName, Active: true, Action: MoveToBack,
		When: When{Statuses: []string{state.StatusActive}, ForSeconds: t.StalledMinutes * 60,
			SpeedBelow: &below, TorrentOnly: true}}
}

// queueOf: the queue a download waits in ("" for one that has none here).
func queueOf(dl *state.Row) string {
	switch {
	case strings.HasPrefix(dl.GID, "rm-"):
		return ""
	case strings.HasPrefix(dl.GID, "qb-"):
		return "qbittorrent"
	}
	return "aria2"
}

// othersWaiting: another download of the same kind (a torrent, for a
// torrent) waits in dl's queue to download.
func othersWaiting(dl *state.Row, rows []*state.Row) bool {
	q := queueOf(dl)
	if q == "" {
		return false
	}
	for _, r := range rows {
		if r.GID == dl.GID || !r.Is(state.StatusWaiting) || r.Seeder || r.Progress >= 100 || queueOf(r) != q {
			continue
		}
		if dl.IsTorrent && !queuedTorrent(r) {
			continue
		}
		return true
	}
	return false
}

// queuedTorrent: a waiting download that is a torrent, or will be one. A
// queued .torrent link or magnet has no torrent data in aria2 until it starts.
func queuedTorrent(r *state.Row) bool {
	if r.IsTorrent || r.IsMetadata {
		return true
	}
	uri := strings.ToLower(r.FirstURI)
	if strings.HasPrefix(uri, "magnet:") {
		return true
	}
	if i := strings.IndexAny(uri, "?#"); i >= 0 {
		uri = uri[:i]
	}
	return strings.HasSuffix(uri, ".torrent") || strings.HasSuffix(strings.ToLower(r.Name), ".torrent")
}

// moveToBack sends dl behind the waiting ones. aria2c: a running download is
// paused (its slot goes to the first waiting one), moved last and let wait
// again. qBittorrent: bottom of its queue (QBMove).
func (e *Engine) moveToBack(ctx context.Context, dl judged) (string, error) {
	if dl.Seeder {
		return "", errors.New("it is seeding, not downloading")
	}
	switch queueOf(dl.Row) {
	case "qbittorrent":
		if e.QBMove == nil {
			return "", errors.New("qBittorrent is not available")
		}
		if err := e.QBMove(ctx, dl.GID); err != nil {
			return "", err
		}
		return "moved to the bottom of qBittorrent's queue", nil
	case "":
		return "", errors.New("a phone download has no queue here")
	}
	gid := dl.GID
	st, err := e.rpc.TellStatus(ctx, gid, []string{"status"})
	if err != nil {
		return "", err
	}
	wasActive := pyx.Str(st["status"]) == state.StatusActive
	if wasActive {
		if _, err := e.rpc.Pause(ctx, gid, false); err != nil {
			return "", err
		}
		// A torrent takes a moment to stop (it tells its trackers).
		for i := 0; i < 40; i++ {
			st, err := e.rpc.TellStatus(ctx, gid, []string{"status"})
			if err != nil || pyx.Str(st["status"]) != state.StatusActive {
				break
			}
			e.Sleep(250 * time.Millisecond)
		}
	}
	if _, err := e.rpc.ChangePosition(ctx, gid, 0, "POS_END"); err != nil {
		return "", err
	}
	if wasActive {
		if _, err := e.rpc.Unpause(ctx, gid); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("was %s B/s; now last in the queue", pyx.Str(dl.speed)), nil
}
