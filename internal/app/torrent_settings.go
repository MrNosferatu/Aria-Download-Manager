package app

import (
	"strconv"
	"strings"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/web"
)

// torrentSettings: torrent.piece_order and torrent.stalled_to_back as the
// settings UIs read them.
func torrentSettings(v *config.View) map[string]any {
	return map[string]any{
		config.PieceOrderKey:   v.Torrent.PieceOrder,
		config.StalledKey:      strconv.FormatFloat(v.Torrent.StalledMinutes, 'f', -1, 64),
		config.StalledBelowKey: v.Torrent.StalledBelowText,
	}
}

// setTorrentSettings saves the ones given (nil: left alone); returns them as
// saved.
func (a *App) setTorrentSettings(given map[string]any) (map[string]any, error) {
	set := map[string]any{} // dotted path under torrent: -> value
	applied := map[string]any{}
	if v := given[config.PieceOrderKey]; v != nil {
		order := strings.TrimSpace(pyx.Str(v))
		ok := false
		for _, o := range config.PieceOrders {
			ok = ok || o == order
		}
		if !ok {
			return nil, web.Errorf(400, "%s must be one of %s", config.PieceOrderKey, strings.Join(config.PieceOrders, ", "))
		}
		set["piece_order"], applied[config.PieceOrderKey] = order, order
	}
	if v := given[config.StalledKey]; v != nil {
		minutes, err := strconv.ParseFloat(strings.TrimSpace(pyx.Str(v)), 64)
		if err != nil || minutes < 0 {
			return nil, web.Errorf(400, "%s must be a number of minutes, 0 or more", config.StalledKey)
		}
		set["minutes"], applied[config.StalledKey] = minutes, strconv.FormatFloat(minutes, 'f', -1, 64)
	}
	if v := given[config.StalledBelowKey]; v != nil {
		below := strings.TrimSpace(pyx.Str(v))
		if config.ParseSpeed(below) <= 0 {
			return nil, web.Errorf(400, "%s must be a speed above 0, like 1K", config.StalledBelowKey)
		}
		set["below"], applied[config.StalledBelowKey] = below, below
	}
	if len(set) == 0 {
		return applied, nil
	}
	a.Cfg.Update(func(data, user map[string]any) {
		for _, holder := range []map[string]any{data, user} {
			t := config_section(holder, "torrent")
			for k, v := range set {
				if k == "piece_order" {
					t[k] = v
				} else {
					config_section(t, "stalled_to_back")[k] = v
				}
			}
		}
	})
	if err := a.Cfg.Save(); err != nil {
		return nil, err
	}
	return applied, nil
}
